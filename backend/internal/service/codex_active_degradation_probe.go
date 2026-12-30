package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

const (
	// CodexDegradationProbeModeLightweight 发送单次极简号原生 HTTP 请求，通过
	// x-codex-safety-buffering-enabled 响应头 + response.top_p 双信号判定降智；
	// 熔断恢复阶段（开启恢复双测时）在同一轮直接校验推理题（答案 21）。
	CodexDegradationProbeModeLightweight = "lightweight"

	// CodexDegradationProbeModeAudio 对齐 vm2api openai-degraded：附带 0.1s 16kHz
	// 静音 PCM WAV 音频块，同时检测 400 音频拒收、音频 token 丢弃与 HTTP 双信号。
	CodexDegradationProbeModeAudio = "audio"

	// CodexDegradationProbeModeDubias 使用传统 3 次数字采样 + 本机 Dubias 指纹评分。
	CodexDegradationProbeModeDubias = "dubias"

	codexLightweightProbeAttemptTimeout = 45 * time.Second
	codexLightweightProbePrompt         = "Reply OK"
	codexSilentAudioDroppedTokens       = 8
	codexSilentAudioHeardTokens         = 23
)

// codexDegradationCandyPrompt 移植自 vm2api openai-degraded/question.rs（MIT），
// 用于熔断账号恢复前的独立推理能力双确认，标准答案为 21。
const codexDegradationCandyPrompt = `不使用任何外部工具回答以下问题：

在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）

        苹果味  桃子味  西瓜味
圆形       7      9      8
五角星形   7      6      4

只回复最终答案的阿拉伯数字，不要解释。`

// CodexAutoDegradationProbeOptions 描述一次主动探测的模式列表（支持复选组合）与是否为熔断恢复探测。
type CodexAutoDegradationProbeOptions struct {
	Mode                   string
	Modes                  []string
	NeedsRecovery          bool
	RecoveryVerifyQuestion bool
}

var buildCodexSilentWAVDataURL = sync.OnceValue(func() string {
	const dataBytes = uint32(3200) // 0.1s of 16kHz 16-bit mono PCM silence
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 36+dataBytes)
	copy(buf[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], 16000)
	binary.LittleEndian.PutUint32(buf[28:32], 32000)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataBytes)
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(buf)
})

func parseCodexDegradationProbeModeStrict(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case CodexDegradationProbeModeLightweight:
		return CodexDegradationProbeModeLightweight
	case CodexDegradationProbeModeAudio:
		return CodexDegradationProbeModeAudio
	case CodexDegradationProbeModeDubias:
		return CodexDegradationProbeModeDubias
	default:
		return ""
	}
}

func normalizeCodexDegradationProbeMode(mode string) string {
	if strings.TrimSpace(mode) == "" {
		return CodexDegradationProbeModeLightweight
	}
	return parseCodexDegradationProbeModeStrict(mode)
}

var canonicalCodexDegradationProbeModeOrder = []string{
	CodexDegradationProbeModeLightweight,
	CodexDegradationProbeModeAudio,
	CodexDegradationProbeModeDubias,
}

// resolveEffectiveCodexProbeModes 规整复选探针模式列表（按先轻后重标准顺序去重排列）。
func resolveEffectiveCodexProbeModes(modes []string, fallbackMode string) []string {
	selected := make(map[string]bool, 3)
	for _, m := range modes {
		if parsed := parseCodexDegradationProbeModeStrict(m); parsed != "" {
			selected[parsed] = true
		}
	}
	if len(selected) == 0 {
		if parsed := normalizeCodexDegradationProbeMode(fallbackMode); parsed != "" {
			selected[parsed] = true
		} else {
			selected[CodexDegradationProbeModeLightweight] = true
		}
	}
	ordered := make([]string, 0, len(selected))
	for _, candidate := range canonicalCodexDegradationProbeModeOrder {
		if selected[candidate] {
			ordered = append(ordered, candidate)
		}
	}
	return ordered
}

// codexCandyAnswerMatches 校验回复末行是否为独立的最终答案 21（对齐 vm2api question.rs）。
func codexCandyAnswerMatches(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	lines := strings.Split(trimmed, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	prefix, suffix, ok := strings.Cut(last, "21")
	if !ok {
		return false
	}
	cleanPrefix := strings.Trim(prefix, " *`:：")
	switch cleanPrefix {
	case "", "答案", "答案是", "答案为", "最终答案", "最终答案是", "最终答案为", "最少取出", "最少需要取出":
	default:
		return false
	}
	cleanSuffix := strings.Trim(suffix, " *`。.")
	switch cleanSuffix {
	case "", "个", "颗", "个糖果", "颗糖果":
		return true
	default:
		return false
	}
}

func isCodexAudioRejectedMessage(message string) bool {
	clean := strings.TrimSpace(message)
	clean = strings.TrimRight(clean, ".!?")
	for _, known := range []string{
		"audio input is not supported by this model",
		"this model does not support audio input",
		"no available slot supports audio input for this model",
	} {
		if strings.EqualFold(clean, known) {
			return true
		}
	}
	return false
}

func isCodexModelUnsupportedError(status int, errCode, errMessage string) bool {
	if isCodexAudioRejectedMessage(errMessage) {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(errCode))
	msg := strings.ToLower(strings.TrimSpace(errMessage))
	switch code {
	case "model_not_found", "unsupported_model", "invalid_model":
		return true
	}
	if status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusNotFound {
		return false
	}
	for _, marker := range []string{
		"model_not_found",
		"does not exist",
		"model is not supported",
		"not supported when using codex",
		"do not have access to model",
		"does not have access to model",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

type codexLightweightHTTPAttemptResult struct {
	httpStatus      int
	headers         http.Header
	outputText      string
	responseModel   string
	observedTopP    *float64
	inputTokens     *int64
	errCode         string
	errMessage      string
	completed       bool
	streamFailed    bool
}

// RunCodexLightweightDegradationProbe 支持单选及多选组合（lightweight / audio / dubias 任意复选）：
//   - 同时勾选 lightweight + audio：合并为 1 发带 0.1s 静音 WAV 的 HTTP 请求，同时校验音频拒收/丢弃与 HTTP 头 + top_p 双信号；
//   - 同时勾选 dubias：按“先轻后重”分级执行——先跑轻量/音频探针，若已明确检出降智或遇请求级错误则立即短路（省去 3 次长采样消耗），
//     第一关通过后再执行 Dubias 三次采样指纹复核；对 Dubias 共享指纹类（如 gpt-6.1-sol 健康时的 shared_fingerprint_class）
//     或尚未收录进指纹库的新前沿模型（model_not_supported），由第一关明确的 normal 双信号补齐恢复判定。
func (s *OpenAIGatewayService) RunCodexLightweightDegradationProbe(
	ctx context.Context,
	accountID int64,
	model string,
	opts CodexAutoDegradationProbeOptions,
	timeout time.Duration,
) CodexDiagnosticVerdict {
	return s.runCodexDegradationProbePipeline(ctx, accountID, model, opts, timeout, nil)
}

func (s *OpenAIGatewayService) runCodexDegradationProbePipeline(
	ctx context.Context,
	accountID int64,
	model string,
	opts CodexAutoDegradationProbeOptions,
	timeout time.Duration,
	dubiasOverride func(context.Context, int64, string, time.Duration) CodexDiagnosticVerdict,
) CodexDiagnosticVerdict {
	modes := resolveEffectiveCodexProbeModes(opts.Modes, opts.Mode)
	hasLightweight := false
	hasAudio := false
	hasDubias := false
	for _, m := range modes {
		switch m {
		case CodexDegradationProbeModeLightweight:
			hasLightweight = true
		case CodexDegradationProbeModeAudio:
			hasAudio = true
		case CodexDegradationProbeModeDubias:
			hasDubias = true
		}
	}

	runDubias := func() CodexDiagnosticVerdict {
		if dubiasOverride != nil {
			return dubiasOverride(ctx, accountID, model, timeout)
		}
		return RunCodexDubiasDiagnostic(ctx, s, nil, accountID, model, timeout)
	}

	if !hasLightweight && !hasAudio {
		return runDubias()
	}

	httpStageMode := CodexDegradationProbeModeLightweight
	if hasAudio {
		httpStageMode = CodexDegradationProbeModeAudio
	}
	fastVerdict := s.runCodexSingleHTTPDegradationProbe(ctx, accountID, model, httpStageMode, hasLightweight && hasAudio, opts, timeout)
	if !hasDubias {
		return fastVerdict
	}

	// 第一关已明确检出降智、模型不支持或请求失败（429/5xx/超时/凭据错误）→ 直接短路返回，不浪费 3 次 Dubias 采样。
	if fastVerdict.Status == codexAutoDegradationStatusDegraded ||
		fastVerdict.Status == codexAutoDegradationStatusFailed ||
		fastVerdict.Reason == "model_not_supported" ||
		ctx.Err() != nil {
		return fastVerdict
	}

	dubiasVerdict := runDubias()
	combinedDetector := fastVerdict.Detector + "+dubias"

	switch dubiasVerdict.Status {
	case codexAutoDegradationStatusDegraded:
		dubiasVerdict.Detector = combinedDetector
		dubiasVerdict.UsedOutputs += fastVerdict.UsedOutputs
		return dubiasVerdict

	case codexAutoDegradationStatusNormal:
		dubiasVerdict.Detector = combinedDetector
		dubiasVerdict.UsedOutputs += fastVerdict.UsedOutputs
		if fastVerdict.Decision != "" && dubiasVerdict.Decision != "" {
			dubiasVerdict.Decision = fastVerdict.Decision + "+" + dubiasVerdict.Decision
		} else if fastVerdict.Decision != "" {
			dubiasVerdict.Decision = fastVerdict.Decision
		}
		if dubiasVerdict.UpstreamModel == "" {
			dubiasVerdict.UpstreamModel = fastVerdict.UpstreamModel
		}
		return dubiasVerdict

	case codexAutoDegradationStatusUncertain:
		// Dubias 对共享指纹类（如 gpt-6.1-sol 健康态返回 shared_fingerprint_class）或指纹库尚未收录的新模型返回 model_not_supported：
		// 若第一关双信号（及恢复推理题）已明确验证 normal，则采信第一关的明确健康结论以保障熔断可自动恢复。
		if fastVerdict.Status == codexAutoDegradationStatusNormal &&
			(dubiasVerdict.Reason == "shared_fingerprint_class" || dubiasVerdict.Reason == "model_not_supported") {
			out := fastVerdict
			out.Detector = combinedDetector
			out.FingerprintVersion = dubiasVerdict.FingerprintVersion
			out.UsedOutputs += dubiasVerdict.UsedOutputs
			if dubiasVerdict.ParsedCount > 0 {
				out.ParsedCount = dubiasVerdict.ParsedCount
			}
			if out.Decision != "" {
				out.Decision = out.Decision + "+dubias_" + dubiasVerdict.Reason
			}
			return out
		}
		dubiasVerdict.Detector = combinedDetector
		dubiasVerdict.UsedOutputs += fastVerdict.UsedOutputs
		return dubiasVerdict

	default:
		dubiasVerdict.Detector = combinedDetector
		dubiasVerdict.UsedOutputs += fastVerdict.UsedOutputs
		return dubiasVerdict
	}
}

func (s *OpenAIGatewayService) runCodexSingleHTTPDegradationProbe(
	ctx context.Context,
	accountID int64,
	model string,
	mode string,
	mergedLightweightAndAudio bool,
	opts CodexAutoDegradationProbeOptions,
	timeout time.Duration,
) CodexDiagnosticVerdict {
	detector := "codex_dual_signal"
	if mergedLightweightAndAudio {
		detector = "codex_dual_signal+audio"
	} else if mode == CodexDegradationProbeModeAudio {
		detector = "codex_audio_dual_signal"
	}
	verdict := CodexDiagnosticVerdict{
		Status:   codexAutoDegradationStatusFailed,
		Detector: detector,
	}
	if s == nil || s.accountRepo == nil {
		verdict.Reason = "unavailable"
		return verdict
	}
	if s.httpUpstream == nil {
		verdict.Reason = "upstream_unavailable"
		return verdict
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil || !account.IsOpenAIOAuthLike() || account.IsShadow() {
		verdict.Reason = "identity_resolution_failed"
		return verdict
	}
	upstreamModel := strings.TrimSpace(model)
	if !account.IsOpenAIPassthroughEnabled() {
		if mapped := strings.TrimSpace(account.GetMappedModel(upstreamModel)); mapped != "" {
			upstreamModel = mapped
		}
	}
	verdict.UpstreamModel = upstreamModel

	proxyURL, err := s.diagnosticProxy(ctx, account, upstreamModel)
	if err != nil {
		verdict.Reason = "proxy_unavailable"
		return verdict
	}

	ctx = WithCodexTicketDiagnostic(ctx, accountID)
	probeCtx, err := s.PrepareCodexProbeContext(ctx)
	if err != nil {
		verdict.Reason = "template_unavailable"
		if errors.Is(err, ErrCodexProbeTemplateInvalid) {
			verdict.Reason = "template_invalid"
		}
		return verdict
	}
	token, _, tokenErr := s.GetAccessToken(probeCtx, account)
	if tokenErr != nil || strings.TrimSpace(token) == "" {
		verdict.Reason = "credentials"
		return verdict
	}

	attemptTimeout := timeout
	if attemptTimeout <= 0 || attemptTimeout > codexLightweightProbeAttemptTimeout {
		attemptTimeout = codexLightweightProbeAttemptTimeout
	}

	modelClass := ClassifyCodexPassiveModel(upstreamModel)
	askCandy := (opts.NeedsRecovery && opts.RecoveryVerifyQuestion) || modelClass == CodexPassiveModelNotApplicable
	prompt := codexLightweightProbePrompt
	if askCandy {
		prompt = codexDegradationCandyPrompt
	}
	attachAudio := mode == CodexDegradationProbeModeAudio

	attempt, attemptErr := s.fireCodexLightweightHTTPProbe(probeCtx, account, token, upstreamModel, proxyURL, prompt, attachAudio, attemptTimeout)
	if retryableDiagnosticTransportError(attempt.httpStatus, attemptErr) {
		if sleepErr := sleepWithContext(probeCtx, 200*time.Millisecond); sleepErr == nil {
			attempt, attemptErr = s.fireCodexLightweightHTTPProbe(probeCtx, account, token, upstreamModel, proxyURL, prompt, attachAudio, attemptTimeout)
		}
	}
	verdict.HTTPStatus = attempt.httpStatus

	if attemptErr != nil {
		switch {
		case errors.Is(attemptErr, ErrCodexProbeTemplateInvalid):
			verdict.Reason = "template_invalid"
		case errors.Is(attemptErr, ErrCodexProbeIdentity):
			verdict.Reason = "identity_resolution_failed"
		case errors.Is(attemptErr, context.Canceled):
			verdict.Reason = "cancelled"
		case errors.Is(attemptErr, context.DeadlineExceeded):
			verdict.Reason = "timeout"
		default:
			verdict.Reason = "request"
		}
		return verdict
	}

	if attempt.httpStatus != http.StatusOK {
		if attachAudio && attempt.httpStatus == http.StatusBadRequest && isCodexAudioRejectedMessage(attempt.errMessage) {
			verdict.Status = codexAutoDegradationStatusDegraded
			verdict.PredictedModel = "luna"
			verdict.Decision = "audio_input_rejected"
			verdict.Reason = "audio_input_rejected"
			verdict.UsedOutputs = 1
			return verdict
		}
		if isCodexModelUnsupportedError(attempt.httpStatus, attempt.errCode, attempt.errMessage) {
			verdict.Status = codexAutoDegradationStatusUncertain
			verdict.Reason = "model_not_supported"
			return verdict
		}
		verdict.Reason = fmt.Sprintf("http_%d", attempt.httpStatus)
		return verdict
	}

	if !attempt.completed || attempt.streamFailed {
		if attachAudio && isCodexAudioRejectedMessage(attempt.errMessage) {
			verdict.Status = codexAutoDegradationStatusDegraded
			verdict.PredictedModel = "luna"
			verdict.Decision = "audio_input_rejected"
			verdict.Reason = "audio_input_rejected"
			verdict.UsedOutputs = 1
			return verdict
		}
		verdict.Reason = "response_incomplete"
		return verdict
	}

	verdict.UsedOutputs = 1

	var dualObs *CodexPassiveDegradationObservation
	if modelClass != CodexPassiveModelNotApplicable {
		dualObs = EvaluateCodexPassiveDegradation(
			upstreamModel,
			attempt.responseModel,
			attempt.headers,
			CodexPassiveTransportHTTP,
			attempt.observedTopP,
			false,
		)
		if dualObs != nil && dualObs.Degraded {
			verdict.Status = codexAutoDegradationStatusDegraded
			verdict.PredictedModel = "luna"
			verdict.Decision = dualObs.Reason
			verdict.Reason = dualObs.Reason
			return verdict
		}
	}

	// 静音音频探针在 gpt-6.3-astra + "Reply OK" 下的输入 token 指纹辅助校验（对齐 vm2api audio.rs）。
	if attachAudio && !askCandy && strings.EqualFold(upstreamModel, "gpt-6.3-astra") && attempt.inputTokens != nil {
		if *attempt.inputTokens == codexSilentAudioDroppedTokens {
			verdict.Status = codexAutoDegradationStatusDegraded
			verdict.PredictedModel = "luna"
			verdict.Decision = "audio_dropped_tokens"
			verdict.Reason = "audio_dropped_tokens"
			return verdict
		}
		if dualObs == nil && *attempt.inputTokens == codexSilentAudioHeardTokens {
			verdict.Status = codexAutoDegradationStatusNormal
			verdict.PredictedModel = upstreamModel
			verdict.Decision = "audio_tokens_verified"
			return verdict
		}
	}

	if askCandy {
		if strings.TrimSpace(attempt.outputText) == "" {
			verdict.Status = codexAutoDegradationStatusFailed
			verdict.Reason = "response_incomplete"
			return verdict
		}
		if !codexCandyAnswerMatches(attempt.outputText) {
			verdict.Status = codexAutoDegradationStatusDegraded
			verdict.PredictedModel = "luna"
			verdict.Decision = "recovery_question_wrong"
			verdict.Reason = "recovery_question_wrong"
			return verdict
		}
		if modelClass == CodexPassiveModelNotApplicable {
			verdict.Status = codexAutoDegradationStatusNormal
			verdict.PredictedModel = upstreamModel
			verdict.Decision = "question_passed"
			return verdict
		}
		if dualObs != nil && !dualObs.Degraded {
			verdict.Status = codexAutoDegradationStatusNormal
			verdict.PredictedModel = upstreamModel
			verdict.Decision = dualObs.Reason + "+question_passed"
			return verdict
		}
		verdict.Status = codexAutoDegradationStatusUncertain
		verdict.Reason = "inconclusive_signals"
		return verdict
	}

	if dualObs != nil && !dualObs.Degraded {
		verdict.Status = codexAutoDegradationStatusNormal
		verdict.PredictedModel = upstreamModel
		verdict.Decision = dualObs.Reason
		return verdict
	}

	verdict.Status = codexAutoDegradationStatusUncertain
	verdict.Reason = "inconclusive_signals"
	return verdict
}

func (s *OpenAIGatewayService) fireCodexLightweightHTTPProbe(
	ctx context.Context,
	account *Account,
	token string,
	model string,
	proxyURL string,
	prompt string,
	attachAudio bool,
	attemptTimeout time.Duration,
) (codexLightweightHTTPAttemptResult, error) {
	var out codexLightweightHTTPAttemptResult
	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()

	rawBody, replayHeaders, err := s.buildCodexProbeRequest(attemptCtx, account, model, ModelTraceChallenge{Prompt: prompt})
	if err != nil {
		return out, err
	}
	body, err := enrichCodexLightweightProbeBody(rawBody, attachAudio)
	if err != nil {
		return out, err
	}

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, chatgptCodexURL, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAIHarvest))
	req.Close = true
	req.Host = "chatgpt.com"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	for name, values := range replayHeaders {
		req.Header[name] = values
	}
	if err := resolveAndSetOpenAIChatGPTAccountHeaders(attemptCtx, s.accountRepo, req.Header, account); err != nil {
		return out, err
	}
	applyOpenAICodexTicketHarvestIdentity(req.Header, model)

	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return out, err
	}
	if resp == nil {
		return out, errors.New("nil upstream response")
	}
	defer func() {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	out.httpStatus = resp.StatusCode
	out.headers = resp.Header.Clone()
	if resp.Body == nil {
		return out, nil
	}

	if resp.StatusCode != http.StatusOK {
		rawErr, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if readErr == nil && len(rawErr) > 0 {
			out.errCode = strings.TrimSpace(gjson.GetBytes(rawErr, "error.code").String())
			out.errMessage = strings.TrimSpace(gjson.GetBytes(rawErr, "error.message").String())
			if out.errMessage == "" {
				out.errMessage = strings.TrimSpace(gjson.GetBytes(rawErr, "detail").String())
			}
		}
		return out, nil
	}

	observer := &upstreamResponseModelObserver{}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 2<<20))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var deltas strings.Builder
	var completedText string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}
		payloadBytes := []byte(payload)
		eventType := gjson.GetBytes(payloadBytes, "type").String()
		observer.ObserveOpenAI(payloadBytes, eventType)

		switch eventType {
		case "response.output_text.delta":
			deltas.WriteString(gjson.GetBytes(payloadBytes, "delta").String())
		case "response.failed", "response.incomplete", "error":
			out.streamFailed = true
			if msg := strings.TrimSpace(gjson.GetBytes(payloadBytes, "error.message").String()); msg != "" {
				out.errMessage = msg
			} else if msg := strings.TrimSpace(gjson.GetBytes(payloadBytes, "response.error.message").String()); msg != "" {
				out.errMessage = msg
			}
		case "response.completed":
			out.completed = true
			if tok := gjson.GetBytes(payloadBytes, "response.usage.input_tokens"); tok.Exists() {
				v := tok.Int()
				out.inputTokens = &v
			}
			gjson.GetBytes(payloadBytes, "response.output").ForEach(func(_, message gjson.Result) bool {
				message.Get("content").ForEach(func(_, part gjson.Result) bool {
					if part.Get("type").String() == "output_text" {
						completedText += part.Get("text").String()
					}
					return true
				})
				return true
			})
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	if observer != nil {
		out.responseModel = observer.Model()
		if tp, ok := observer.TopP(); ok {
			out.observedTopP = &tp
		}
	}
	if deltas.Len() > 0 {
		out.outputText = deltas.String()
	} else {
		out.outputText = completedText
	}
	return out, nil
}

func enrichCodexLightweightProbeBody(rawBody []byte, attachAudio bool) ([]byte, error) {
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil {
		return nil, err
	}
	delete(body, "top_p")
	body["reasoning"] = map[string]any{"effort": "low"}

	if attachAudio {
		if inputSlice, ok := body["input"].([]any); ok && len(inputSlice) > 0 {
			if lastMsg, ok := inputSlice[len(inputSlice)-1].(map[string]any); ok {
				contentSlice, _ := lastMsg["content"].([]any)
				contentSlice = append(contentSlice, map[string]any{
					"type":      "input_audio",
					"audio_url": buildCodexSilentWAVDataURL(),
				})
				lastMsg["content"] = contentSlice
			}
		}
	}
	return json.Marshal(body)
}
