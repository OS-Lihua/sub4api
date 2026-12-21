package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type codexTicketDiagnosticTargetKey struct{}

var errCodexNativeDiagnosticIncomplete = errors.New("Codex diagnostic response did not complete successfully")

func WithCodexTicketDiagnostic(ctx context.Context, accountID int64) context.Context {
	return context.WithValue(ctx, codexTicketDiagnosticTargetKey{}, accountID)
}

func isCodexTicketDiagnostic(ctx context.Context) bool {
	accountID, _ := ctx.Value(codexTicketDiagnosticTargetKey{}).(int64)
	return accountID > 0
}

// CodexNativeDiagnostic 是一次"号原生"降智探测的结果：请求由目标账号自身的
// 上游凭据发出，不经过公开网关，也不消耗任何用户的 API Key。
type CodexNativeDiagnostic struct {
	Output     string
	HTTPStatus int
	// Reason 非空表示本次探测没有拿到可评分的输出。
	Reason string
}

type codexDiagnosticRoundKey struct{}

// A round is private to one sequential run, including retries. Never cache
// account credentials or the selected proxy across diagnostic runs.
type codexDiagnosticRound struct {
	account             *Account
	proxyURL            string
	useWS               bool
	conn                *openAIWSConn
	sessionID, windowID string
}

func (s *OpenAIGatewayService) diagnosticProxy(ctx context.Context, account *Account, model string) (string, error) {
	if account.ProxyID != nil {
		if account.Proxy == nil || account.Proxy.ID != *account.ProxyID {
			return "", ErrCodexTicketNoProxy
		}
		return account.Proxy.URL(), nil
	}
	proxyURL, _, err := s.chooseCodexTicketProxy(ctx, account.ID, model)
	if errors.Is(err, ErrCodexTicketNoProxy) {
		return "", nil // No binding or configured fallback pool. Keep direct access.
	}
	return proxyURL, err
}

// RunCodexNativeDiagnostic 用账号自己的凭据执行一次数字挑战请求。
// challenge 必须由调用方先生成，保证请求正文与最终判定用同一次抽签。
func (s *OpenAIGatewayService) RunCodexNativeDiagnostic(ctx context.Context, accountID int64, model string, challenge ModelTraceChallenge, timeout time.Duration) CodexNativeDiagnostic {
	var result CodexNativeDiagnostic
	if s == nil || s.accountRepo == nil {
		result.Reason = "unavailable"
		return result
	}
	round, _ := ctx.Value(codexDiagnosticRoundKey{}).(*codexDiagnosticRound)
	if round == nil {
		round = &codexDiagnosticRound{}
		defer round.closeWS()
	}
	if round.account == nil {
		account, err := s.accountRepo.GetByID(ctx, accountID)
		if err != nil || account == nil || !account.IsOpenAIOAuthLike() {
			result.Reason = "identity_resolution_failed"
			return result
		}
		proxyURL, err := s.diagnosticProxy(ctx, account, model)
		if err != nil {
			result.Reason = "proxy_unavailable"
			return result
		}
		round.account, round.proxyURL = account, proxyURL
		round.useWS = s.getOpenAIWSProtocolResolver().Resolve(account).Transport == OpenAIUpstreamTransportResponsesWebsocketV2
	}
	account := round.account
	ctx = WithCodexTicketDiagnostic(ctx, accountID)
	probeCtx, err := s.PrepareCodexProbeContext(ctx)
	if err != nil {
		result.Reason = "template_unavailable"
		if errors.Is(err, ErrCodexProbeTemplateInvalid) {
			result.Reason = "template_invalid"
		}
		return result
	}
	if !round.useWS && s.httpUpstream == nil {
		result.Reason = "upstream_unavailable"
		return result
	}
	token, _, tokenErr := s.GetAccessToken(probeCtx, account)
	if tokenErr != nil || strings.TrimSpace(token) == "" {
		result.Reason = "credentials"
		return result
	}
	if timeout <= 0 {
		timeout = CodexDiagnosticRoundTimeout
	}
	probeCtx, cancel := context.WithTimeout(probeCtx, timeout)
	defer cancel()
	send := func() (string, int, error) {
		if err := probeCtx.Err(); err != nil {
			return "", 0, err
		}
		if round.useWS {
			return s.fireCodexDiagnosticWS(probeCtx, round, token, model, challenge)
		}
		output, _, _, status, err := s.fireOpenAICodexTicketProbe(probeCtx, account, token, model, round.proxyURL, challenge, timeout)
		return output, status, err
	}
	output, status, probeErr := send()
	// Replay the same challenge once, within the original deadline. Never
	// count partial output from the disconnected attempt as another sample.
	if retryableDiagnosticTransportError(status, probeErr) {
		if probeErr = sleepWithContext(probeCtx, 200*time.Millisecond); probeErr == nil {
			output, status, probeErr = send()
		}
	}
	result.HTTPStatus = status
	if probeErr != nil {
		result.Reason = "request"
		if errors.Is(probeErr, ErrCodexProbeTemplateInvalid) {
			result.Reason = "template_invalid"
		}
		if errors.Is(probeErr, ErrCodexProbeIdentity) {
			result.Reason = "identity_resolution_failed"
		}
		if errors.Is(probeErr, context.Canceled) {
			result.Reason = "cancelled"
		}
		if errors.Is(probeErr, context.DeadlineExceeded) {
			result.Reason = "timeout"
		}
		if errors.Is(probeErr, errCodexNativeDiagnosticIncomplete) {
			result.Reason = "response_incomplete"
		}
		return result
	}
	// Report the successful upstream upgrade, not a synthetic HTTP 200.
	successStatus := http.StatusOK
	if round.useWS {
		successStatus = http.StatusSwitchingProtocols
	}
	if status != successStatus {
		result.Reason = "http_status"
		return result
	}
	if strings.TrimSpace(output) == "" {
		result.Reason = "response_incomplete"
		return result
	}
	result.Output = output
	return result
}

func retryableDiagnosticTransportError(status int, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || classifyUpstreamTransportError(err).Persistent {
		return false
	}
	if status != 0 && status != http.StatusOK && status != http.StatusSwitchingProtocols {
		return false
	}
	var networkErr net.Error
	return errors.Is(err, errOpenAIWSConnClosed) || isOpenAIWSClientDisconnectError(err) ||
		websocket.CloseStatus(err) == websocket.StatusServiceRestart ||
		(errors.As(err, &networkErr) && networkErr.Timeout())
}

// CodexDiagnosticVerdict 是一次降智判定。
// Status: normal(正常) / degraded(疑似降智) / uncertain(不确定) / failed(请求失败)。
type CodexDiagnosticVerdict struct {
	Status             string   `json:"status"`
	Reason             string   `json:"reason,omitempty"`
	PredictedModel     string   `json:"predicted_model,omitempty"`
	UpstreamModel      string   `json:"upstream_model,omitempty"`
	Probability        *float64 `json:"probability,omitempty"`
	ParsedCount        int      `json:"parsed_number_count,omitempty"`
	HTTPStatus         int      `json:"http_status,omitempty"`
	Detector           string   `json:"detector,omitempty"`
	FingerprintVersion string   `json:"fingerprint_version,omitempty"`
	Decision           string   `json:"decision,omitempty"`
	UsedOutputs        int      `json:"used_outputs,omitempty"`
}
