package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func forwardOAuthWSEvents(t *testing.T, stream bool, events ...string) gjson.Result {
	t.Helper()
	cfg := newOpenAIWSV2TestConfig()
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
	conn := &openAIWSCaptureConn{}
	for _, event := range events {
		conn.events = append(conn.events, []byte(event))
	}
	pool := newOpenAIWSConnPool(cfg)
	t.Cleanup(pool.Close)
	pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
	svc := &OpenAIGatewayService{
		cfg:              cfg,
		cache:            &stubGatewayCache{},
		httpUpstream:     &httpUpstreamRecorder{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
		openaiWSPool:     pool,
		toolCorrector:    NewCodexToolCorrector(),
	}
	account := &Account{
		ID:          29,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"access_token": "test-token"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "OpenAI/Python")
	streamOption := ""
	if stream {
		streamOption = `"stream":true,`
	}
	body := `{` + streamOption + `"model":"gpt-6.3-astra","tools":[{"type":"web_search"}],"input":"搜索今天最新的人工智能新闻，附上来源链接"}`
	result, err := svc.Forward(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.True(t, result.OpenAIWSMode)
	require.Equal(t, stream, result.Stream)
	require.Equal(t, http.StatusOK, rec.Code)
	if !stream {
		require.True(t, gjson.ValidBytes(rec.Body.Bytes()))
		return gjson.Parse(rec.Body.String())
	}
	frames := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	require.Len(t, frames, len(events))
	last := len(frames) - 1
	for i, frame := range frames[:last] {
		require.JSONEq(t, events[i], strings.TrimPrefix(frame, "data: "))
	}
	terminal := gjson.Parse(strings.TrimPrefix(frames[last], "data: "))
	require.Equal(t, gjson.Get(events[last], "type").String(), terminal.Get("type").String())
	return terminal.Get("response")
}

func TestOpenAIWSV2TerminalOutputWebSearch(t *testing.T) {
	const reasoning = `{"id":"rs_1","type":"reasoning","encrypted_content":"opaque","summary":[]}`
	const search = `{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"AI news"}}`
	const message = `{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"今日新闻","annotations":[{"type":"url_citation","url":"https://example.org/news","title":"News","start_index":0,"end_index":4}]}]}`
	events := []string{
		`{"type":"response.created","response":{"id":"resp_search","output":[]}}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`,
		`{"type":"response.output_text.delta","output_index":2,"delta":"今日新闻"}`,
		`{"type":"response.output_item.done","output_index":2,"item":` + message + `}`,
		`{"type":"response.output_item.done","output_index":1,"item":` + search + `}`,
		`{"type":"response.completed","response":{"id":"resp_search","status":"completed","output":[],"usage":{"input_tokens":12,"output_tokens":7},"tool_usage":{"web_search":{"num_requests":1}}}}`,
	}
	for _, mode := range []string{"json", "sse"} {
		t.Run(mode, func(t *testing.T) {
			resp := forwardOAuthWSEvents(t, mode == "sse", events...)
			require.JSONEq(t, "["+reasoning+","+search+","+message+"]", resp.Get("output").Raw)
			require.Equal(t, "resp_search", resp.Get("id").String())
			require.Equal(t, int64(1), resp.Get("tool_usage.web_search.num_requests").Int())
			require.JSONEq(t, `{"input_tokens":12,"output_tokens":7}`, resp.Get("usage").Raw)
		})
	}
}

func TestOpenAIWSV2TerminalOutputFallbacks(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","output_index":0,"delta":"hello"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}"}}`
	t.Run("only deltas", func(t *testing.T) {
		resp := forwardOAuthWSEvents(t, false, delta, `{"type":"response.output_text.delta","delta":" world"}`, `{"type":"response.done","response":{"id":"resp_delta","output":[]}}`)
		require.Equal(t, "hello world", resp.Get("output.0.content.0.text").String())
	})
	t.Run("missing output", func(t *testing.T) {
		resp := forwardOAuthWSEvents(t, false, done, `{"type":"response.completed","response":{"id":"resp_call"}}`)
		require.JSONEq(t, gjson.Get(done, "item").Raw, resp.Get("output.0").Raw)
	})
	t.Run("complete output", func(t *testing.T) {
		const terminal = `{"type":"response.completed","response":{"id":"resp_full","output":[{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}","status":"completed"}]}}`
		resp := forwardOAuthWSEvents(t, false, done, terminal)
		require.JSONEq(t, gjson.Get(terminal, "response").Raw, resp.Raw)
	})
	t.Run("truncated output and duplicate events", func(t *testing.T) {
		const extra = `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"done"}]}}`
		resp := forwardOAuthWSEvents(t, false, done, done, extra, `{"type":"response.completed","response":{"id":"resp_short","output":[`+gjson.Get(done, "item").Raw+`]}}`)
		require.Len(t, resp.Get("output").Array(), 2)
		require.Equal(t, "call_1", resp.Get("output.0.call_id").String())
		require.Equal(t, "done", resp.Get("output.1.content.0.text").String())
	})
	for _, terminal := range []string{
		`{"type":"response.failed","response":{"id":"resp_failed","status":"failed","error":{"code":"invalid_prompt","message":"rejected"},"output":[]}}`,
		`{"type":"response.done","response":{"id":"resp_incomplete","status":"incomplete","output":[]}}`,
		`{"type":"response.completed","response":{"id":"resp_error","error":{"message":"rejected"},"output":[]}}`,
	} {
		t.Run(gjson.Get(terminal, "response.id").String(), func(t *testing.T) {
			resp := forwardOAuthWSEvents(t, true, delta, terminal)
			require.JSONEq(t, gjson.Get(terminal, "response").Raw, resp.Raw)
		})
	}
}
