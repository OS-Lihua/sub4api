package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// Diagnostics reuse a private socket for this round only. A business pool
// lease could carry a user's turn state or a different proxy from the handshake.
func (r *codexDiagnosticRound) closeWS() {
	if r.conn != nil {
		r.conn.abort()
		r.conn = nil
	}
}

func (s *OpenAIGatewayService) fireCodexDiagnosticWS(ctx context.Context, r *codexDiagnosticRound, token, model string, challenge ModelTraceChallenge) (string, int, error) {
	body, headers, err := s.buildCodexProbeTurn(ctx, r.account, model, challenge, r.sessionID, r.windowID)
	if err != nil {
		return "", 0, err
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return "", 0, err
	}
	payload := s.buildOpenAIWSCreatePayload(req, r.account)
	if r.conn == nil {
		target, err := s.buildOpenAIResponsesWSURL(r.account)
		if err != nil {
			return "", 0, err
		}
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, headers, r.account); err != nil {
			return "", 0, ErrCodexProbeIdentity
		}
		applyOpenAICodexTicketHarvestIdentity(headers, model)
		headers.Set("Authorization", "Bearer "+token)
		headers.Set("OpenAI-Beta", openAIWSBetaV2Value)
		applyOpenAICodexBetaFeatures(nil, r.account, headers)
		setOpenAICodexRoutingHint(headers, r.account, model, "")
		projectCodexOutboundHeaders(headers, true)

		dialCtx, cancel := context.WithTimeout(ctx, s.openAIWSDialTimeout())
		conn, status, handshake, err := s.getOpenAIWSPassthroughDialer().Dial(dialCtx, target, headers, r.proxyURL)
		cancel()
		if err != nil {
			if status >= http.StatusBadRequest {
				return "", status, nil
			}
			return "", status, err
		}
		r.conn = newOpenAIWSConn("codex-diagnostic", r.account.ID, conn, handshake)
		r.sessionID, r.windowID = headers.Get("session-id"), headers.Get("x-codex-window-id")
	}
	if err := r.conn.writeJSONWithTimeout(ctx, payload, s.openAIWSWriteTimeout()); err != nil {
		r.closeWS()
		return "", http.StatusSwitchingProtocols, err
	}
	output, status, err := s.readCodexDiagnosticWS(ctx, r.conn)
	if err != nil || status != http.StatusSwitchingProtocols {
		r.closeWS()
	}
	return output, status, err
}

func (s *OpenAIGatewayService) readCodexDiagnosticWS(ctx context.Context, conn *openAIWSConn) (string, int, error) {
	var text strings.Builder
	// Match the HTTP probe's response limit. Only a successful terminal event
	// commits the sample, even when partial text already looks scorable.
	for remaining := 2 << 20; remaining > 0; {
		frame, err := conn.readMessageWithContextTimeout(ctx, s.openAIWSReadTimeout())
		if err != nil {
			return "", http.StatusSwitchingProtocols, err
		}
		remaining -= len(frame)
		if remaining < 0 || !gjson.ValidBytes(frame) {
			break
		}
		event := gjson.ParseBytes(frame)
		switch kind := event.Get("type").String(); kind {
		case "response.output_text.delta":
			text.WriteString(event.Get("delta").String())
		case "response.completed", "response.done":
			if status := event.Get("response.status").String(); status != "" && status != "completed" {
				return "", http.StatusSwitchingProtocols, errCodexNativeDiagnosticIncomplete
			}
			if text.Len() == 0 {
				text.WriteString(extractOpenAIResponsesCompletedText(event.Get("response").Value()))
			}
			return text.String(), http.StatusSwitchingProtocols, nil
		case "error":
			return "", openAIWSErrorHTTPStatus(frame), nil
		default:
			if isOpenAIWSTerminalEvent(kind) {
				return "", http.StatusSwitchingProtocols, errCodexNativeDiagnosticIncomplete
			}
		}
	}
	return "", http.StatusSwitchingProtocols, errCodexNativeDiagnosticIncomplete
}
