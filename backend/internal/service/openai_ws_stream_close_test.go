package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type wsPeerCloseConn struct {
	*openAIWSCaptureConn
	code websocket.StatusCode
}

func (c *wsPeerCloseConn) ReadMessage(ctx context.Context) ([]byte, error) {
	msg, err := c.openAIWSCaptureConn.ReadMessage(ctx)
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read: %w", websocket.CloseError{Code: c.code, Reason: "private provider detail"})
	}
	return msg, err
}

func TestOpenAIWSPeerCloseDuringResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const created = `{"type":"response.created","response":{"id":"resp_partial","status":"in_progress"}}`
	const delta = `{"type":"response.output_text.delta","delta":"partial text"}`
	const tool = `{"type":"response.output_item.added","item":{"type":"function_call","name":"write_file"}}`
	const limited = `{"type":"response.incomplete","response":{"id":"resp_partial","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":27,"output_tokens":5}}}`
	const codex = "codex-tui/0.180.0 (Ubuntu 24.4.0; x86_64)"
	const body = `{"model":"gpt-6.3-astra","stream":true,"input":"hello"}`
	const continuation = `{"model":"gpt-6.3-astra","stream":true,"input":"hello","previous_response_id":"resp_old"}`
	for _, tc := range []struct {
		name, ua, body string
		code           websocket.StatusCode
		events         []string
		terminal       string
		metered        bool
	}{
		{"before output", codex, body, 1012, nil, "response.completed", false},
		{"upstream terminal before close", codex, body, 1012, []string{delta, limited}, "response.incomplete", true},
		{"partial text", codex, body, 1012, []string{`{"type":"response.output_item.added","item":{"type":"message","content":[]}}`, delta}, "response.failed", false},
		{"partial text after rate limits", codex, body, 1012, []string{`{"type":"codex.rate_limits"}`, delta}, "response.failed", false},
		{"reasoning", codex, body, 1012, []string{`{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`}, "response.failed", false},
		{"completed message", codex, body, 1012, []string{delta, `{"type":"response.output_item.done","item":{"type":"message","status":"completed"}}`}, "response.incomplete", false},
		{"completed snapshot", codex, body, 1012, []string{`{"type":"response.output_item.added","item":{"type":"message","status":"completed"}}`, delta}, "response.incomplete", false},
		{"tool in progress snapshot", codex, body, 1012, []string{`{"type":"response.in_progress","response":{"output":[{"type":"function_call"}]}}`, delta}, "response.incomplete", false},
		{"buffered tool only", codex, body, 1012, []string{tool}, "response.incomplete", false},
		{"tool before text", codex, body, 1012, []string{tool, delta}, "response.incomplete", false},
		{"tool after text", codex, body, 1012, []string{delta, `{"type":"response.output_item.done","item":{"type":"custom_tool_call","name":"apply_patch","call_id":"a"}}`}, "response.incomplete", false},
		{"tool arguments", codex, body, 1012, []string{`{"type":"response.function_call_arguments.delta","delta":"abc"}`}, "response.incomplete", false},
		{"unknown output", codex, body, 1012, []string{delta, `{"type":"response.new_action"}`}, "response.incomplete", false},
		{"explicit continuation", codex, continuation, 1012, []string{delta}, "response.incomplete", false},
		{"forced Codex compatibility", "forced-client/1", body, 1012, []string{delta}, "response.incomplete", false},
		{"Codex SDK", "codex_sdk_ts/0.180.0", body, 1012, []string{delta}, "response.incomplete", false},
		{"Codex exec", "codex_exec/0.180.0", body, 1012, []string{delta}, "response.failed", false},
		{"Codex CLI", "codex_cli_rs/0.180.0", body, 1012, []string{delta}, "response.failed", false},
		{"other client", "custom-client/1", body, 1012, []string{delta}, "response.incomplete", false},
		{"already metered", codex, body, 1012, []string{`{"type":"response.in_progress","response":{"usage":{"input_tokens":27,"output_tokens":5}}}`, delta}, "response.incomplete", true},
		{"metered before first delta", codex, body, 1012, []string{`{"type":"response.in_progress","response":{"usage":{"input_tokens":27,"output_tokens":5}}}`}, "response.incomplete", true},
		{"going away", codex, body, 1001, []string{delta}, "response.incomplete", false},
		{"normal close before completion", codex, body, 1000, []string{delta}, "response.incomplete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", tc.ua)
			c.Request.Header.Set("session-id", "session-close")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			setOpsUpstreamError(c, http.StatusTooManyRequests, "previous attempt", "unrelated detail")
			cfg := newOpenAIWSV2TestConfig()
			cfg.Gateway.ForceCodexCLI = tc.ua == "forced-client/1"
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			first := &wsPeerCloseConn{&openAIWSCaptureConn{events: [][]byte{[]byte(created)}}, tc.code}
			for _, e := range tc.events {
				first.events = append(first.events, []byte(e))
			}
			second := &openAIWSCaptureConn{events: [][]byte{[]byte(`{"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":2}}}`)}}
			dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{first, second}, handshake: make(http.Header)}
			dialer.handshake.Set(openAIWSTurnStateHeader, "test-turn-state")
			pool := newOpenAIWSConnPool(cfg)
			t.Cleanup(pool.Close)
			pool.setClientDialerForTest(dialer)
			svc := &OpenAIGatewayService{
				cfg:              cfg,
				cache:            &stubGatewayCache{},
				openaiWSPool:     pool,
				openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
				toolCorrector:    NewCodexToolCorrector(),
			}
			acct := &Account{
				ID:          73,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Concurrency: 1,
				Credentials: map[string]any{"access_token": "test-token", "chatgpt_account_id": "fixture"},
				Extra:       map[string]any{"openai_oauth_responses_websockets_v2_enabled": true},
			}
			res, err := svc.Forward(c.Request.Context(), c, acct, []byte(tc.body))
			wire := rec.Body.String()
			require.Equal(t, http.StatusOK, rec.Code)
			require.NotContains(t, wire, "private provider detail")
			require.NotContains(t, wire, "oa_ws_")
			if len(tc.events) == 1 && tc.events[0] == tool {
				require.NotContains(t, wire, "write_file")
				require.Empty(t, rec.Result().Header.Get(openAIWSTurnStateHeader))
			}
			require.Len(t, first.writes, 1)
			var terminals []gjson.Result
			for _, line := range strings.Split(wire, "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				frame := gjson.Parse(strings.TrimPrefix(line, "data: "))
				if isOpenAIWSTerminalEvent(frame.Get("type").String()) {
					terminals = append(terminals, frame)
				}
			}
			require.Len(t, terminals, 1, wire)
			frame := terminals[0]
			require.Equal(t, tc.terminal, frame.Get("type").String(), wire)
			if tc.terminal == "response.completed" {
				require.NoError(t, err)
				require.Equal(t, 2, dialer.DialCount())
				require.NotNil(t, res)
				require.Equal(t, "resp_ok", res.RequestID)
				require.NotContains(t, wire, "resp_partial")
				require.Empty(t, GetOpsStreamErrors(c))
				return
			}
			require.Equal(t, 1, dialer.DialCount())
			require.Empty(t, second.writes)
			if tc.events[len(tc.events)-1] == limited {
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Equal(t, 5, res.Usage.OutputTokens)
				require.Equal(t, "max_output_tokens", frame.Get("response.incomplete_details.reason").String())
				require.Empty(t, GetOpsStreamErrors(c))
				return
			}
			require.True(t, IsResponseCommitted(c))
			require.Equal(t, "resp_partial", frame.Get("response.id").String())
			if tc.terminal == "response.failed" {
				require.Equal(t, "failed", frame.Get("response.status").String())
				require.Equal(t, "server_error", frame.Get("response.error.code").String())
			} else {
				require.Equal(t, "server_error", frame.Get("response.incomplete_details.reason").String())
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			if tc.metered {
				require.NotNil(t, res)
				require.Equal(t, 27, res.Usage.InputTokens)
				require.Equal(t, 5, res.Usage.OutputTokens)
				require.False(t, res.SucceededForScheduling())
			} else {
				require.Nil(t, res, "unmetered transport failures must not create success rows")
			}
			store := svc.getOpenAIWSStateStore()
			_, bound := store.GetResponseConn("resp_partial")
			require.False(t, bound)
			scope, _ := resolveOpenAIWSExecutionScope(c, []byte(tc.body), 0)
			require.NotEmpty(t, scope)
			_, bound = store.GetSessionConn(0, scope)
			require.False(t, bound)
			_, bound = store.GetSessionTurnState(0, scope)
			require.False(t, bound)
			ops := GetOpsStreamErrors(c)
			require.Len(t, ops, 1)
			require.True(t, ops[0].CountTowardsSLA)
			require.Equal(t, http.StatusBadGateway, ops[0].IntendedStatus)
			require.Equal(t, "upstream_ws_closed", ops[0].Code)
			require.Contains(t, ops[0].Message, fmt.Sprint(int(tc.code)))
			require.Zero(t, ops[0].UpstreamStatus)
			require.Equal(t, ops[0].Message, ops[0].UpstreamMessage)

			require.Len(t, ops[0].UpstreamErrors, 1)
			attempt := ops[0].UpstreamErrors[0]
			require.Equal(t, ops[0].UpstreamDetail, attempt.Detail)
			require.Contains(t, attempt.Detail, "client_event="+tc.terminal)
			require.Contains(t, attempt.Detail, "conn_id=oa_ws_")
			require.Equal(t, "resp_partial", attempt.UpstreamRequestID)
			require.Contains(t, attempt.Detail, fmt.Sprintf("%d", tc.code))
			require.NotContains(t, attempt.Detail, "private provider detail")
		})
	}
}
