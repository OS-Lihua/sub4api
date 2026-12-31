package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/tidwall/gjson"
)

const (
	// CodexPassiveDegradationExtraKey 是 accounts.extra 中保存被动双信号降智观测状态的 key。
	CodexPassiveDegradationExtraKey = "codex_passive_degradation"

	// CodexPassiveDegradationReasonSource 是被动降智检测写入 temp_unschedulable_reason 的来源标记。
	CodexPassiveDegradationReasonSource = "passive_degradation_check"

	codexPassiveTopPEpsilon               = 0.001
	codexPassiveHealthyPersistMinInterval = 30 * time.Second
	codexPassiveMinSignalTTL              = 5 * time.Minute
)

// CodexPassiveModelClass 表示被动降智检测对不同 Codex 模型族的敏感度分类。
type CodexPassiveModelClass string

const (
	// CodexPassiveModelAstra 对应 gpt-6.3-astra / gpt-6.2-astra 等原生 top_p=1.0 的前沿模型：
	// 同时支持信号 1（HTTP 安全缓冲头）与信号 2（响应 top_p=0.98 降级指纹）。
	CodexPassiveModelAstra CodexPassiveModelClass = "astra"
	// CodexPassiveModelSol 对应 gpt-6.1-sol / gpt-6.2-sol / gpt-6-sol 以及同属原生 top_p=0.98 的 gpt-6-astra：
	// 以信号 1（HTTP 安全缓冲头）为主；绝不将原生 top_p=0.98 单独判为降智，
	// 但若 top_p=1.0 则保守否决 safety_buffering_absent（因为 luna 回退只返回 0.98）。
	CodexPassiveModelSol CodexPassiveModelClass = "sol"
	// CodexPassiveModelNotApplicable 对应直连 luna、生图、mini/nano/spark 等，永不被动判定。
	CodexPassiveModelNotApplicable CodexPassiveModelClass = "not_applicable"
)

// CodexPassiveTransport 表示该轮请求到达上游的传输层类型。
type CodexPassiveTransport string

const (
	CodexPassiveTransportHTTP CodexPassiveTransport = "http"
	CodexPassiveTransportWS   CodexPassiveTransport = "ws"
)

// CodexPassiveHeaderSignals 是从上游原始 HTTP 响应头提取的降智相关信号。
type CodexPassiveHeaderSignals struct {
	Transport                  CodexPassiveTransport
	HasUpstreamHTTPHeaders     bool
	SafetyBufferingEnabled     *bool
	SafetyBufferingFasterModel string
}

// CodexPassiveDegradationObservation 是单次 Codex 2xx 轮次的被动降智观测结果。
type CodexPassiveDegradationObservation struct {
	Degraded                   bool     `json:"degraded"`
	Model                      string   `json:"model"`
	ResponseModel              string   `json:"response_model,omitempty"`
	ModelClass                 string   `json:"model_class"`
	Transport                  string   `json:"transport"`
	SafetyBufferingEnabled     *bool    `json:"safety_buffering_enabled"`
	SafetyBufferingFasterModel string   `json:"safety_buffering_faster_model,omitempty"`
	ObservedTopP               *float64 `json:"observed_top_p,omitempty"`
	RequestSpecifiedTopP       bool     `json:"request_specified_top_p"`
	Reason                     string   `json:"reason"`
	Detail                     string   `json:"detail"`
}

// CodexPassiveDegradationState 保存在 accounts.extra["codex_passive_degradation"] 中。
type CodexPassiveDegradationState struct {
	Status                     string     `json:"status"` // "normal" | "degraded"
	ConsecutiveDegraded        int        `json:"consecutive_degraded"`
	Threshold                  int        `json:"threshold"`
	ObservedAt                 time.Time  `json:"observed_at"`
	ExpiresAt                  *time.Time `json:"expires_at,omitempty"`
	BlockedUntil               *time.Time `json:"blocked_until,omitempty"`
	Model                      string     `json:"model,omitempty"`
	ResponseModel              string     `json:"response_model,omitempty"`
	ModelClass                 string     `json:"model_class,omitempty"`
	Transport                  string     `json:"transport,omitempty"`
	Reason                     string     `json:"reason,omitempty"`
	Detail                     string     `json:"detail,omitempty"`
	SafetyBufferingEnabled     *bool      `json:"safety_buffering_enabled"`
	SafetyBufferingFasterModel string     `json:"safety_buffering_faster_model,omitempty"`
	ObservedTopP               *float64   `json:"observed_top_p,omitempty"`
}

type codexPassiveDegradationReasonPayload struct {
	Source              string   `json:"source"`
	Status              string   `json:"status"`
	CircuitOpen         bool     `json:"circuit_open,omitempty"`
	RecheckAtUnix       int64    `json:"recheck_at_unix,omitempty"`
	Model               string   `json:"model"`
	Reason              string   `json:"reason"`
	Detail              string   `json:"detail"`
	Transport           string   `json:"transport"`
	ConsecutiveDegraded int      `json:"consecutive_degraded"`
	Threshold           int      `json:"threshold"`
	ObservedTopP        *float64 `json:"observed_top_p,omitempty"`
	SafetyBuffering     *bool    `json:"safety_buffering_enabled"`
	UntilUnix           int64    `json:"until_unix"`
	ErrorMessage        string   `json:"error_message"`
}

func hasCodexModelToken(norm, token string) bool {
	for _, seg := range strings.FieldsFunc(norm, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '/'
	}) {
		if seg == token {
			return true
		}
	}
	return false
}

func isNativeTopP098AstraBaseModel(base string) bool {
	norm := strings.ReplaceAll(base, "_", "-")
	return norm == "gpt-6-astra" || strings.HasPrefix(norm, "gpt-6-astra-")
}

// ClassifyCodexPassiveModel 将上游模型 ID 分类为被动降智检测敏感度类别。
func ClassifyCodexPassiveModel(model string) CodexPassiveModelClass {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if trimmed == "" {
		return CodexPassiveModelNotApplicable
	}
	noProvider := trimmed
	if slash := strings.LastIndexByte(trimmed, '/'); slash >= 0 {
		noProvider = strings.TrimSpace(trimmed[slash+1:])
	}
	base := noProvider
	if idx := strings.IndexByte(noProvider, ':'); idx >= 0 {
		base = noProvider[:idx]
	}
	base = strings.TrimSuffix(base, "-fast")

	for _, excluded := range []string{
		"luna", "image", "dall", "mini", "nano", "spark",
		"audio", "realtime", "transcribe", "tts", "whisper", "embedding",
	} {
		if hasCodexModelToken(base, excluded) {
			return CodexPassiveModelNotApplicable
		}
	}
	// gpt-6-astra 与 gpt-6.1-sol 同属原生 top_p=0.98 模型（Dubias 共享指纹类 gpt-6-astra/6.1-sol），
	// 不能在无 HTTP 安全缓冲头的 WebSocket 轮次上仅凭 top_p=0.98 判为 luna 降级。
	if isNativeTopP098AstraBaseModel(base) {
		return CodexPassiveModelSol
	}
	if hasCodexModelToken(base, "astra") {
		return CodexPassiveModelAstra
	}
	if hasCodexModelToken(base, "sol") {
		return CodexPassiveModelSol
	}
	return CodexPassiveModelNotApplicable
}

func parseCodexHeaderBool(raw string) *bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		v := true
		return &v
	case "false", "0", "no":
		v := false
		return &v
	default:
		return nil
	}
}

// ExtractCodexPassiveHeaderSignals 从上游响应头提取安全缓冲头与上游 HTTP 头特征。
func ExtractCodexPassiveHeaderSignals(headers http.Header, transport CodexPassiveTransport) CodexPassiveHeaderSignals {
	sig := CodexPassiveHeaderSignals{Transport: transport}
	if headers == nil {
		return sig
	}
	if raw := strings.TrimSpace(headers.Get("x-codex-safety-buffering-enabled")); raw != "" {
		sig.SafetyBufferingEnabled = parseCodexHeaderBool(raw)
	}
	sig.SafetyBufferingFasterModel = strings.TrimSpace(headers.Get("x-codex-safety-buffering-faster-model"))

	if transport == CodexPassiveTransportHTTP {
		if sig.SafetyBufferingEnabled != nil || sig.SafetyBufferingFasterModel != "" {
			sig.HasUpstreamHTTPHeaders = true
		} else {
			for k := range headers {
				lower := strings.ToLower(k)
				switch lower {
				case "x-request-id", "request-id", "cf-ray",
					"openai-processing-ms", "openai-organization",
					"x-oai-request-id", "x-envoy-upstream-service-time",
					"x-codex-plan-type", "x-codex-turn-state":
					sig.HasUpstreamHTTPHeaders = true
				default:
					if strings.HasPrefix(lower, "x-codex-primary-") ||
						strings.HasPrefix(lower, "x-codex-secondary-") ||
						strings.HasPrefix(lower, "x-codex-credits-") {
						sig.HasUpstreamHTTPHeaders = true
					}
				}
				if sig.HasUpstreamHTTPHeaders {
					break
				}
			}
		}
	}
	return sig
}

// RequestBodySpecifiedTopP 检查客户端请求体是否显式指定了非 null 的 top_p。
func RequestBodySpecifiedTopP(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	v := gjson.GetBytes(body, "top_p")
	return v.Exists() && v.Type != gjson.Null
}

// RequestMapSpecifiedTopP 检查 map 形态的请求体是否显式指定了非 nil 的 top_p。
func RequestMapSpecifiedTopP(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	v, ok := reqBody["top_p"]
	return ok && v != nil
}

// EvaluateCodexPassiveDegradation 结合上游响应头与观测到的 top_p 执行双信号零误报判定。
// 返回 nil 表示本轮不适用或证据不充分（保守跳过）。
func EvaluateCodexPassiveDegradation(
	upstreamModel string,
	responseModel string,
	headers http.Header,
	transport CodexPassiveTransport,
	observedTopP *float64,
	requestSpecifiedTopP bool,
) *CodexPassiveDegradationObservation {
	modelClass := ClassifyCodexPassiveModel(upstreamModel)
	if modelClass == CodexPassiveModelNotApplicable {
		return nil
	}

	sig := ExtractCodexPassiveHeaderSignals(headers, transport)

	topPIsDegraded := observedTopP != nil && !requestSpecifiedTopP && math.Abs(*observedTopP-0.98) < codexPassiveTopPEpsilon
	topPIsNormal := observedTopP != nil && !requestSpecifiedTopP && math.Abs(*observedTopP-1.0) < codexPassiveTopPEpsilon

	var decided bool
	var degraded bool
	var reason string
	var detail string

	switch modelClass {
	case CodexPassiveModelSol:
		if sig.Transport == CodexPassiveTransportHTTP {
			switch {
			case sig.SafetyBufferingEnabled != nil && *sig.SafetyBufferingEnabled:
				decided, degraded, reason = true, false, "safety_buffering_enabled"
				detail = "HTTP 响应包含 x-codex-safety-buffering-enabled: true"
				if sig.SafetyBufferingFasterModel != "" {
					detail += fmt.Sprintf(" (faster-model=%s)", sig.SafetyBufferingFasterModel)
				}
			case sig.SafetyBufferingEnabled != nil && !*sig.SafetyBufferingEnabled:
				decided, degraded, reason = true, true, "safety_buffering_false"
				detail = "HTTP 响应返回 x-codex-safety-buffering-enabled: false"
			case sig.HasUpstreamHTTPHeaders:
				if !topPIsNormal {
					decided, degraded, reason = true, true, "safety_buffering_absent"
					if hasCodexModelToken(strings.ToLower(upstreamModel), "astra") {
						detail = "HTTP 响应缺少 x-codex-safety-buffering-enabled 头 (gpt-6-astra 疑似降级)"
					} else {
						detail = "HTTP 响应缺少 x-codex-safety-buffering-enabled 头 (sol 疑似降级)"
					}
				}
			}
		}

	case CodexPassiveModelAstra:
		switch sig.Transport {
		case CodexPassiveTransportWS:
			switch {
			case topPIsDegraded:
				decided, degraded, reason = true, true, "top_p_098"
				detail = fmt.Sprintf("WS 响应返回 top_p=%.2f (未显式传 top_p，符合 luna 降级指纹)", *observedTopP)
			case topPIsNormal:
				decided, degraded, reason = true, false, "top_p_1_0"
				detail = fmt.Sprintf("WS 响应返回 top_p=%.2f (正常 astra 指纹)", *observedTopP)
			}
		case CodexPassiveTransportHTTP:
			switch {
			case sig.SafetyBufferingEnabled != nil && *sig.SafetyBufferingEnabled:
				decided, degraded, reason = true, false, "safety_buffering_enabled"
				detail = "HTTP 响应包含 x-codex-safety-buffering-enabled: true"
				if sig.SafetyBufferingFasterModel != "" {
					detail += fmt.Sprintf(" (faster-model=%s)", sig.SafetyBufferingFasterModel)
				}
				if observedTopP != nil {
					detail += fmt.Sprintf(", top_p=%.2f", *observedTopP)
				}
			case sig.SafetyBufferingEnabled != nil && !*sig.SafetyBufferingEnabled:
				decided, degraded, reason = true, true, "safety_buffering_false"
				detail = "HTTP 响应返回 x-codex-safety-buffering-enabled: false"
				if observedTopP != nil {
					detail += fmt.Sprintf(", top_p=%.2f", *observedTopP)
				}
			default:
				switch {
				case topPIsDegraded:
					decided, degraded = true, true
					if sig.HasUpstreamHTTPHeaders {
						reason = "safety_buffering_absent_and_top_p_098"
						detail = fmt.Sprintf("HTTP 响应缺少 x-codex-safety-buffering-enabled 且 top_p=%.2f (命中 luna 降级双信号)", *observedTopP)
					} else {
						reason = "top_p_098"
						detail = fmt.Sprintf("上游响应返回 top_p=%.2f (未显式传 top_p，符合 luna 降级指纹)", *observedTopP)
					}
				case sig.HasUpstreamHTTPHeaders:
					if !topPIsNormal {
						decided, degraded, reason = true, true, "safety_buffering_absent"
						detail = "HTTP 响应缺少 x-codex-safety-buffering-enabled 头"
					}
				case topPIsNormal:
					decided, degraded, reason = true, false, "top_p_1_0"
					detail = fmt.Sprintf("上游响应返回 top_p=%.2f (正常 astra 指纹)", *observedTopP)
				}
			}
		}
	}

	if !decided {
		return nil
	}
	var topPCopy *float64
	if observedTopP != nil {
		v := *observedTopP
		topPCopy = &v
	}
	return &CodexPassiveDegradationObservation{
		Degraded:                   degraded,
		Model:                      strings.TrimSpace(upstreamModel),
		ResponseModel:              strings.TrimSpace(responseModel),
		ModelClass:                 string(modelClass),
		Transport:                  string(sig.Transport),
		SafetyBufferingEnabled:     sig.SafetyBufferingEnabled,
		SafetyBufferingFasterModel: sig.SafetyBufferingFasterModel,
		ObservedTopP:               topPCopy,
		RequestSpecifiedTopP:       requestSpecifiedTopP,
		Reason:                     reason,
		Detail:                     detail,
	}
}

func decodeCodexPassiveDegradationState(extra map[string]any) *CodexPassiveDegradationState {
	if extra == nil {
		return nil
	}
	raw, ok := extra[CodexPassiveDegradationExtraKey]
	if !ok || raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case *CodexPassiveDegradationState:
		if typed == nil {
			return nil
		}
		cp := *typed
		return &cp
	case CodexPassiveDegradationState:
		cp := typed
		return &cp
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var state CodexPassiveDegradationState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil
	}
	return &state
}

func buildCodexPassiveDegradationReason(
	obs *CodexPassiveDegradationObservation,
	consecutive, threshold int,
	until time.Time,
	recheckAt time.Time,
	circuitOpen bool,
) string {
	message := fmt.Sprintf("passive degradation (%s, %d/%d): %s", obs.Model, consecutive, threshold, obs.Reason)
	var recheckUnix int64
	if !recheckAt.IsZero() {
		recheckUnix = recheckAt.UTC().Unix()
	}
	payload := codexPassiveDegradationReasonPayload{
		Source:              CodexPassiveDegradationReasonSource,
		Status:              codexAutoDegradationStatusDegraded,
		CircuitOpen:         circuitOpen,
		RecheckAtUnix:       recheckUnix,
		Model:               obs.Model,
		Reason:              obs.Reason,
		Detail:              obs.Detail,
		Transport:           obs.Transport,
		ConsecutiveDegraded: consecutive,
		Threshold:           threshold,
		ObservedTopP:        obs.ObservedTopP,
		SafetyBuffering:     obs.SafetyBufferingEnabled,
		UntilUnix:           until.UTC().Unix(),
		ErrorMessage:        message,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return BuildTempUnschedReasonPayload(CodexPassiveDegradationReasonSource, message)
	}
	return string(raw)
}

// IsCodexPassiveDegradationReason 判断 temp_unschedulable_reason 是否由被动降智检测写入。
func IsCodexPassiveDegradationReason(rawReason string) bool {
	payload, ok := parseTempUnschedReasonPayload(rawReason)
	return ok && payload.Source == CodexPassiveDegradationReasonSource
}

func codexPassiveSignalTTL(blockDuration time.Duration) time.Duration {
	if blockDuration < codexPassiveMinSignalTTL {
		return codexPassiveMinSignalTTL
	}
	return blockDuration
}

func isCodexPassiveSignalExpired(st *CodexPassiveDegradationState, now time.Time, fallbackTTL time.Duration) bool {
	if st == nil || st.Status != codexAutoDegradationStatusDegraded {
		return false
	}
	if st.ExpiresAt != nil && !st.ExpiresAt.IsZero() {
		return !now.Before(*st.ExpiresAt)
	}
	if !st.ObservedAt.IsZero() {
		return !now.Before(st.ObservedAt.Add(codexPassiveSignalTTL(fallbackTTL)))
	}
	return false
}

// HasRecoverableCodexDegradationExtra 判断账号 extra 中是否存在尚未清理的降智信号或降智状态。
func HasRecoverableCodexDegradationExtra(account *Account) bool {
	if account == nil || len(account.Extra) == 0 {
		return false
	}
	if passive := decodeCodexPassiveDegradationState(account.Extra); passive != nil {
		if passive.Status == codexAutoDegradationStatusDegraded || passive.ConsecutiveDegraded > 0 || passive.BlockedUntil != nil {
			return true
		}
	}
	if autoSt := decodeCodexAutoDegradationCheckState(account.Extra); autoSt != nil {
		if autoSt.Status == codexAutoDegradationStatusDegraded || autoSt.CircuitOpen || autoSt.BlockedUntil != nil {
			return true
		}
	}
	return false
}

// ClearAccountCodexDegradationExtra 在测试连接成功或管理员手动恢复账号状态时，
// 同步清零 accounts.extra 中的被动降智连续计数与主动熔断标记。
func ClearAccountCodexDegradationExtra(ctx context.Context, repo AccountRepository, account *Account, now time.Time) error {
	if repo == nil || account == nil || account.ID <= 0 || len(account.Extra) == 0 {
		return nil
	}
	nowUTC := now.UTC()
	patch := make(map[string]any, 2)

	if passive := decodeCodexPassiveDegradationState(account.Extra); passive != nil &&
		(passive.Status == codexAutoDegradationStatusDegraded || passive.ConsecutiveDegraded > 0 || passive.BlockedUntil != nil) {
		passive.Status = codexAutoDegradationStatusNormal
		passive.ConsecutiveDegraded = 0
		passive.ExpiresAt = nil
		passive.BlockedUntil = nil
		passive.ObservedAt = nowUTC
		passive.Reason = "manual_recovered"
		passive.Detail = ""
		patch[CodexPassiveDegradationExtraKey] = passive
	}
	if autoSt := decodeCodexAutoDegradationCheckState(account.Extra); autoSt != nil &&
		(autoSt.Status == codexAutoDegradationStatusDegraded || autoSt.CircuitOpen || autoSt.BlockedUntil != nil) {
		autoSt.Status = codexAutoDegradationStatusNormal
		autoSt.CircuitOpen = false
		autoSt.BlockedUntil = nil
		autoSt.RecoveredAt = &nowUTC
		autoSt.Reason = "manual_recovered"
		patch[CodexAutoDegradationCheckExtraKey] = autoSt
	}
	if len(patch) == 0 {
		return nil
	}
	if err := repo.UpdateExtra(ctx, account.ID, patch); err != nil {
		return err
	}
	for k, v := range patch {
		account.Extra[k] = v
	}
	return nil
}

type codexPassiveAccountEntry struct {
	state             CodexPassiveDegradationState
	lastPersistedAt   time.Time
	blockedAt         time.Time
	sawPersistedBlock bool
}

type codexPassiveDegradationTracker struct {
	mu      sync.Mutex
	entries map[int64]*codexPassiveAccountEntry
	now     func() time.Time
}

func newCodexPassiveDegradationTracker() *codexPassiveDegradationTracker {
	return &codexPassiveDegradationTracker{
		entries: make(map[int64]*codexPassiveAccountEntry),
		now:     time.Now,
	}
}

type codexPassiveTransition struct {
	state           CodexPassiveDegradationState
	shouldPersist   bool
	shouldBlock     bool
	circuitOpen     bool
	recheckAt       time.Time
	blockUntil      time.Time
	blockReason     string
	shouldUnblock   bool
}

func (t *codexPassiveDegradationTracker) resetAccount(accountID int64) {
	if t == nil || accountID <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, accountID)
}

func (t *codexPassiveDegradationTracker) record(
	account *Account,
	obs *CodexPassiveDegradationObservation,
	settings CodexAutoDegradationCheckSettings,
) codexPassiveTransition {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now().UTC()
	if t.now != nil {
		now = t.now().UTC()
	}

	threshold := settings.PassiveThreshold
	if threshold < codexAutoDegradationCheckMinPassiveThreshold {
		threshold = codexAutoDegradationCheckDefaultPassiveThreshold
	}
	blockMinutes := settings.BlockMinutes
	if blockMinutes < 1 {
		blockMinutes = codexAutoDegradationCheckDefaultBlockMinutes
	}
	blockDuration := time.Duration(blockMinutes) * time.Minute
	signalTTL := codexPassiveSignalTTL(blockDuration)

	hasActivePersistedOwnBlock := account.TempUnschedulableUntil != nil &&
		now.Before(*account.TempUnschedulableUntil) &&
		IsCodexDegradationBlockReason(account.TempUnschedulableReason)
	persistedPassive := decodeCodexPassiveDegradationState(account.Extra)
	entry, exists := t.entries[account.ID]
	if !exists {
		entry = &codexPassiveAccountEntry{}
		if persistedPassive != nil {
			entry.state = *persistedPassive
		}
		// 若 DB 中的历史封锁或旧降智预警已自然到期，或已被管理员/探针解除，不得复活旧连续计数。
		if !hasActivePersistedOwnBlock && (entry.state.BlockedUntil != nil || isCodexPassiveSignalExpired(&entry.state, now, signalTTL)) {
			entry.state.Status = codexAutoDegradationStatusNormal
			entry.state.ConsecutiveDegraded = 0
			entry.state.ExpiresAt = nil
			entry.state.BlockedUntil = nil
		}
		entry.sawPersistedBlock = hasActivePersistedOwnBlock
		t.entries[account.ID] = entry
	} else {
		if hasActivePersistedOwnBlock {
			entry.sawPersistedBlock = true
		} else if entry.state.BlockedUntil != nil {
			blockWindowExpired := !now.Before(*entry.state.BlockedUntil)
			persistedResetAfterBlock := !entry.blockedAt.IsZero() &&
				persistedPassive != nil &&
				persistedPassive.BlockedUntil == nil &&
				persistedPassive.Status == codexAutoDegradationStatusNormal &&
				!persistedPassive.ObservedAt.Before(entry.blockedAt)
			updatedAfterBlock := !entry.blockedAt.IsZero() &&
				!account.UpdatedAt.IsZero() &&
				account.UpdatedAt.After(entry.blockedAt.Add(5*time.Second))
			if blockWindowExpired || entry.sawPersistedBlock || persistedResetAfterBlock || updatedAfterBlock {
				// 封锁窗口已自然到期，或封锁生效后被主动探针恢复 / 管理员手动解除：
				// 同步清零内存中的历史连续计数与封锁时间戳，从 0 开始新一轮阈值计数。
				entry.state.Status = codexAutoDegradationStatusNormal
				entry.state.ConsecutiveDegraded = 0
				entry.state.ExpiresAt = nil
				entry.state.BlockedUntil = nil
				entry.blockedAt = time.Time{}
				entry.sawPersistedBlock = false
			}
		} else if isCodexPassiveSignalExpired(&entry.state, now, signalTTL) {
			// 未封锁的降智预警若长时间无新降智信号，自动过期归零，防止跨小时/跨天慢速累加。
			entry.state.Status = codexAutoDegradationStatusNormal
			entry.state.ConsecutiveDegraded = 0
			entry.state.ExpiresAt = nil
		}
	}

	prevStatus := entry.state.Status
	prevConsecutive := entry.state.ConsecutiveDegraded
	prevBlockedUntil := entry.state.BlockedUntil

	var tr codexPassiveTransition
	entry.state.Threshold = threshold
	entry.state.ObservedAt = now
	entry.state.Model = obs.Model
	entry.state.ResponseModel = obs.ResponseModel
	entry.state.ModelClass = obs.ModelClass
	entry.state.Transport = obs.Transport
	entry.state.Reason = obs.Reason
	entry.state.Detail = obs.Detail
	entry.state.SafetyBufferingEnabled = obs.SafetyBufferingEnabled
	entry.state.SafetyBufferingFasterModel = obs.SafetyBufferingFasterModel
	entry.state.ObservedTopP = obs.ObservedTopP

	canBlock := settings.PassiveBlockEnabled
	circuitLatchActive := settings.PassiveBlockEnabled && settings.AutoRecoverEnabled

	if obs.Degraded {
		entry.state.Status = codexAutoDegradationStatusDegraded
		entry.state.ConsecutiveDegraded++
		exp := now.Add(signalTTL)
		entry.state.ExpiresAt = &exp
		tr.shouldPersist = true
		if canBlock && entry.state.ConsecutiveDegraded >= threshold {
			if !hasActivePersistedOwnBlock && (entry.state.BlockedUntil == nil || !now.Before(*entry.state.BlockedUntil)) {
				recheckAt := now.Add(blockDuration)
				until := recheckAt
				if circuitLatchActive {
					until = recheckAt.Add(codexDegradationCircuitLeaseGrace(blockDuration))
				}
				if until.After(exp) {
					untilCopy := until
					entry.state.ExpiresAt = &untilCopy
				}
				entry.state.BlockedUntil = &until
				entry.blockedAt = now
				entry.sawPersistedBlock = hasActivePersistedOwnBlock
				tr.shouldBlock = true
				tr.circuitOpen = circuitLatchActive
				tr.recheckAt = recheckAt
				tr.blockUntil = until
				tr.blockReason = buildCodexPassiveDegradationReason(obs, entry.state.ConsecutiveDegraded, threshold, until, recheckAt, circuitLatchActive)
			}
		}
	} else {
		entry.state.Status = codexAutoDegradationStatusNormal
		entry.state.ConsecutiveDegraded = 0
		entry.state.ExpiresAt = nil
		entry.state.BlockedUntil = nil
		entry.blockedAt = time.Time{}
		entry.sawPersistedBlock = false
		stateChanged := prevStatus != codexAutoDegradationStatusNormal || prevConsecutive > 0 || prevBlockedUntil != nil
		if stateChanged || entry.lastPersistedAt.IsZero() || now.Sub(entry.lastPersistedAt) >= codexPassiveHealthyPersistMinInterval {
			tr.shouldPersist = true
		}
		// 对齐 vm2api：当启用了熔断自动复检（circuitLatchActive）且账号已处于熔断停调期时，
		// 在途残余被动请求返回 normal 仅打断连续计数，交由主动恢复探针双测确认后再解封重启；
		// 未启用主动自动复检时则保留被动直接解封兜底。
		if account.TempUnschedulableUntil != nil && IsCodexPassiveDegradationReason(account.TempUnschedulableReason) {
			hasActiveHold := now.Before(*account.TempUnschedulableUntil)
			if !circuitLatchActive || !hasActiveHold {
				tr.shouldUnblock = true
			}
		}
	}

	if tr.shouldPersist {
		entry.lastPersistedAt = now
	}
	tr.state = entry.state
	return tr
}

func (s *OpenAIGatewayService) getCodexPassiveDegradationTracker() *codexPassiveDegradationTracker {
	s.codexPassiveDegradationOnce.Do(func() {
		if s.codexPassiveDegradation == nil {
			s.codexPassiveDegradation = newCodexPassiveDegradationTracker()
		}
	})
	return s.codexPassiveDegradation
}

// ResetCodexPassiveDegradationAccount 清零指定账号的进程内被动降智计数（供主动恢复或手动恢复同步调用）。
func (s *OpenAIGatewayService) ResetCodexPassiveDegradationAccount(accountID int64) {
	if s == nil || accountID <= 0 || s.codexPassiveDegradation == nil {
		return
	}
	s.codexPassiveDegradation.resetAccount(accountID)
}

// observeCodexPassiveDegradation 在 Codex 2xx 轮次完成后执行零额外请求的被动双信号降智检测。
// 仅对非影子 OpenAI OAuth / Setup-Token 账号生效；落库与封锁均为异步非阻塞执行。
func (s *OpenAIGatewayService) observeCodexPassiveDegradation(
	ctx context.Context,
	account *Account,
	upstreamModel string,
	observer *upstreamResponseModelObserver,
	headers http.Header,
	transport CodexPassiveTransport,
	requestSpecifiedTopP bool,
) {
	if s == nil || account == nil || account.ID <= 0 || !account.IsOpenAIOAuthLike() || account.IsShadow() {
		return
	}
	if isCodexTicketDiagnostic(ctx) {
		return
	}
	if ClassifyCodexPassiveModel(upstreamModel) == CodexPassiveModelNotApplicable {
		return
	}

	settings := *DefaultCodexAutoDegradationCheckSettings()
	if s.settingService != nil {
		settings = s.settingService.GetCodexAutoDegradationCheckSettingsCached(ctx)
	}
	if !settings.PassiveEnabled {
		return
	}

	var topPPtr *float64
	responseModel := ""
	if observer != nil {
		responseModel = observer.Model()
		if tp, ok := observer.TopP(); ok {
			topPPtr = &tp
		}
	}

	obs := EvaluateCodexPassiveDegradation(
		upstreamModel,
		responseModel,
		headers,
		transport,
		topPPtr,
		requestSpecifiedTopP,
	)
	if obs == nil {
		s.maybeCleanupStalePassiveDegradation(account, settings)
		return
	}

	tr := s.getCodexPassiveDegradationTracker().record(account, obs, settings)
	if obs.Degraded {
		logger.LegacyPrintf(
			"service.codex_passive_degradation",
			"degraded_signal: account_id=%d model=%s transport=%s reason=%s streak=%d/%d block=%v",
			account.ID, obs.Model, obs.Transport, obs.Reason, tr.state.ConsecutiveDegraded, tr.state.Threshold, tr.shouldBlock,
		)
	}
	if tr.shouldBlock {
		// 立即设置本进程内存级停调，防止异步落库与调度快照同步完成前继续把新请求分到该账号。
		s.BlockAccountScheduling(account, tr.blockUntil, CodexPassiveDegradationReasonSource)
	}
	if !tr.shouldPersist && !tr.shouldBlock && !tr.shouldUnblock {
		return
	}
	if s.accountRepo == nil {
		return
	}

	accountID := account.ID
	stateCopy := tr.state
	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if tr.shouldBlock {
			if err := s.accountRepo.SetTempUnschedulable(updateCtx, accountID, tr.blockUntil, tr.blockReason); err != nil {
				logger.LegacyPrintf("service.codex_passive_degradation", "set_temp_unschedulable_failed: account_id=%d err=%v", accountID, err)
			}
		} else if tr.shouldUnblock && s.rateLimitService != nil {
			if err := s.rateLimitService.ClearTempUnschedulable(updateCtx, accountID); err != nil {
				logger.LegacyPrintf("service.codex_passive_degradation", "clear_temp_unschedulable_failed: account_id=%d err=%v", accountID, err)
			}
		}
		if tr.shouldPersist || tr.shouldBlock {
			extraPatch := map[string]any{
				CodexPassiveDegradationExtraKey: stateCopy,
			}
			if tr.shouldBlock {
				blockUntilCopy := tr.blockUntil
				recoveryModels := append([]string(nil), settings.Models...)
				if len(recoveryModels) == 0 && obs.Model != "" {
					recoveryModels = []string{obs.Model}
				}
				extraPatch[CodexAutoDegradationCheckExtraKey] = CodexAutoDegradationCheckState{
					Status:        codexAutoDegradationStatusDegraded,
					CheckedAt:     stateCopy.ObservedAt,
					NextCheckAt:   tr.recheckAt,
					BlockedUntil:  &blockUntilCopy,
					CircuitOpen:   tr.circuitOpen,
					TriggerSource: CodexPassiveDegradationReasonSource,
					Models:        recoveryModels,
					Reason:        "passive_degradation_check: " + obs.Reason,
				}
			}
			if err := s.accountRepo.UpdateExtra(updateCtx, accountID, extraPatch); err != nil {
				logger.LegacyPrintf("service.codex_passive_degradation", "update_extra_failed: account_id=%d err=%v", accountID, err)
			}
		}
	}()
}

// maybeCleanupStalePassiveDegradation 在当前轮次保守跳过（如 WS 下的 gpt-6-astra / *-sol）时，
// 检查账号是否残留了已过期的历史降智预警或旧版 WS top_p=0.98 误记状态，若是则异步自愈清零。
func (s *OpenAIGatewayService) maybeCleanupStalePassiveDegradation(
	account *Account,
	settings CodexAutoDegradationCheckSettings,
) {
	if s == nil || s.accountRepo == nil || account == nil || account.ID <= 0 {
		return
	}
	persisted := decodeCodexPassiveDegradationState(account.Extra)
	if persisted == nil || persisted.Status != codexAutoDegradationStatusDegraded {
		return
	}
	tracker := s.getCodexPassiveDegradationTracker()
	now := time.Now().UTC()
	if tracker.now != nil {
		now = tracker.now().UTC()
	}
	if account.TempUnschedulableUntil != nil &&
		now.Before(*account.TempUnschedulableUntil) &&
		IsCodexDegradationBlockReason(account.TempUnschedulableReason) {
		return
	}
	blockMinutes := settings.BlockMinutes
	if blockMinutes < 1 {
		blockMinutes = codexAutoDegradationCheckDefaultBlockMinutes
	}
	signalTTL := codexPassiveSignalTTL(time.Duration(blockMinutes) * time.Minute)
	legacyWSFalsePositive := strings.EqualFold(persisted.Transport, string(CodexPassiveTransportWS)) &&
		ClassifyCodexPassiveModel(persisted.Model) == CodexPassiveModelSol
	if !legacyWSFalsePositive && !isCodexPassiveSignalExpired(persisted, now, signalTTL) {
		return
	}

	threshold := settings.PassiveThreshold
	if threshold < codexAutoDegradationCheckMinPassiveThreshold {
		threshold = codexAutoDegradationCheckDefaultPassiveThreshold
	}
	cleared := CodexPassiveDegradationState{
		Status:              codexAutoDegradationStatusNormal,
		ConsecutiveDegraded: 0,
		Threshold:           threshold,
		ObservedAt:          now,
		Reason:              "signal_expired",
	}

	tracker.mu.Lock()
	entry := tracker.entries[account.ID]
	if entry != nil && !entry.lastPersistedAt.IsZero() && now.Sub(entry.lastPersistedAt) < codexPassiveHealthyPersistMinInterval {
		tracker.mu.Unlock()
		return
	}
	if entry == nil {
		entry = &codexPassiveAccountEntry{}
		tracker.entries[account.ID] = entry
	}
	entry.state = cleared
	entry.lastPersistedAt = now
	entry.blockedAt = time.Time{}
	entry.sawPersistedBlock = false
	tracker.mu.Unlock()

	accountID := account.ID
	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.accountRepo.UpdateExtra(updateCtx, accountID, map[string]any{
			CodexPassiveDegradationExtraKey: cleared,
		}); err != nil {
			logger.LegacyPrintf("service.codex_passive_degradation", "cleanup_stale_extra_failed: account_id=%d err=%v", accountID, err)
		}
	}()
}
