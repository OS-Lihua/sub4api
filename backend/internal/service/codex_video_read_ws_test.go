package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/openaivideo"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	videoWSCall  = `{"type":"response.completed","response":{"id":"resp_one","status":"completed","model":"gpt-5.4","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"secret"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"video_read","arguments":"{\"start\":0,\"end\":1,\"fps\":1}"}],"usage":{"input_tokens":30,"output_tokens":5,"total_tokens":35}}}`
	videoWSFinal = `{"type":"response.completed","response":{"id":"resp_final","status":"completed","model":"gpt-5.4","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"verified"}]}],"usage":{"input_tokens":51,"output_tokens":8,"total_tokens":59}}}`
	videoWSFile  = "file-00112233445566778899ccdd"
)

type videoWSFixture struct {
	svc            *OpenAIGatewayService
	account        *Account
	dialer         *openAIWSCaptureDialer
	httpTurns      [][]byte
	httpEvents     []string
	uploads, views int
}

func newVideoWSFixture(t *testing.T, events ...string) *videoWSFixture {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.CodexVideoReadBridgeEnabled = true
	ws := &cfg.Gateway.OpenAIWS
	ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2, ws.ModeRouterV2Enabled = true, true, true, true
	ws.MaxConnsPerAccount, ws.MaxIdlePerAccount = 1, 1
	pool := newOpenAIWSConnPool(cfg)
	t.Cleanup(pool.Close)
	conn := &openAIWSCaptureConn{}
	for _, event := range events {
		conn.events = append(conn.events, []byte(event))
	}
	f := &videoWSFixture{
		account: newOAuthVideoAccount(92, map[string]any{"openai_oauth_responses_websockets_v2_mode": "ctx_pool"}),
		dialer:  &openAIWSCaptureDialer{conn: conn, handshake: http.Header{"X-Request-Id": {"handshake-id"}}},
	}
	f.account.Concurrency = 1
	pool.setClientDialerForTest(f.dialer)
	up := &scriptedVideoUpstream{handler: func(req *http.Request, body []byte, _ int) (*http.Response, error) {
		reply := func(status int, data string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
		}
		switch req.URL.String() {
		case "https://chatgpt.com/backend-api/files":
			f.uploads++
			return reply(200, `{"status":"success","file_id":"file_remote_ws","upload_url":"https://upload.blob.core.windows.net/videos/clip.mp4?sig=token"}`)
		case "https://upload.blob.core.windows.net/videos/clip.mp4?sig=token":
			require.Equal(t, http.MethodPut, req.Method)
			return reply(201, "")
		case "https://chatgpt.com/backend-api/files/file_remote_ws/uploaded":
			return reply(200, `{"status":"success","download_url":"https://files.oaiusercontent.com/clip.mp4"}`)
		case "https://chatgpt.com/backend-api/ps/mcp":
			if req.Method == http.MethodDelete {
				return reply(204, "")
			}
			switch gjson.GetBytes(body, "method").String() {
			case "initialize":
				res, _ := reply(200, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)
				res.Header.Set("Mcp-Session-Id", "video-mcp")
				return res, nil
			case "notifications/initialized":
				return reply(202, "")
			case "tools/call":
				f.views++
				media := `{"type":"image","mimeType":"image/png","data":"` + testVideoFrameBase64 + `"}`
				if gjson.GetBytes(body, `params.arguments.modalities.#(=="audio")`).Exists() {
					media += `,{"type":"audio","mimeType":"audio/wav","data":"UklGRg=="}`
				}
				return reply(200, `{"jsonrpc":"2.0","id":1,"result":{"content":[`+media+`]}}`)
			}
		case chatgptCodexURL:
			f.httpTurns = append(f.httpTurns, body)
			if len(f.httpEvents) == 0 {
				return nil, errors.New("unexpected HTTP inference")
			}
			event := f.httpEvents[0]
			f.httpEvents = f.httpEvents[1:]
			res, _ := reply(200, "data: "+event+"\n\n")
			res.Header.Set("Content-Type", "text/event-stream")
			res.Header.Set("X-Request-Id", "http-id")
			return res, nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	}}
	f.svc = &OpenAIGatewayService{cfg: cfg, httpUpstream: up, openaiWSPool: pool}
	return f
}

func (f *videoWSFixture) run(t *testing.T, ctx context.Context) (*OpenAIForwardResult, *httptest.ResponseRecorder, error) {
	t.Helper()
	body := testHostedVideoRequestJSON("gpt-5.4", videoWSFile)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	store := openaivideo.NewStore()
	memory, err := store.AcquireWorkingLease()
	require.NoError(t, err)
	defer func() { memory.ReleaseAll(); require.Zero(t, store.WorkingUsed()) }()
	ctx = openaivideo.WithWorkingLease(openaivideo.WithFile(ctx, videoWSFile, testVideoMP4Bytes()), memory)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set(openAIWSTurnStateHeader, "foreign-state")
	c.Request.Header.Set(responsesLiteHeaderKey, "true")
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	result, err := f.svc.Forward(ctx, c, f.account, body)
	return result, rec, err
}

func TestCodexVideoReadWSIncrementalAndReuse(t *testing.T) {
	second := strings.NewReplacer("resp_one", "resp_two", "call_1", "call_2", "fc_1", "fc_2").Replace(videoWSCall)
	final := strings.Replace(videoWSFinal, `"id":"resp_final"`, `"id":"resp_final","previous_response_id":"resp_two"`, 1)
	f := newVideoWSFixture(t, videoWSCall, second, final, videoWSCall, videoWSFinal)
	result, rec, err := f.run(t, context.Background())
	require.NoError(t, err, rec.Body.String())
	require.True(t, result.OpenAIWSMode)
	require.False(t, result.Stream)
	require.Equal(t, "resp_final", result.RequestID)
	require.Equal(t, "resp_final", result.ResponseID)
	require.Len(t, result.TurnUsages, 3)
	require.EqualValues(t, 111, result.Usage.InputTokens)
	require.EqualValues(t, 18, result.Usage.OutputTokens)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.True(t, json.Valid(rec.Body.Bytes()))
	require.Contains(t, rec.Body.String(), "verified")
	require.NotContains(t, rec.Body.String(), "secret")
	require.NotContains(t, rec.Body.String(), "resp_two")
	require.Equal(t, 1, f.uploads)
	require.Equal(t, 2, f.views)
	require.Empty(t, f.httpTurns)
	require.Equal(t, 1, f.dialer.DialCount())
	require.Equal(t, "Bearer tok", f.dialer.lastHeaders.Get("Authorization"))
	require.Equal(t, "acct_video", f.dialer.lastHeaders.Get("ChatGPT-Account-ID"))
	require.Empty(t, f.dialer.lastHeaders.Get(openAIWSTurnStateHeader))
	require.Empty(t, f.dialer.lastHeaders.Get(responsesLiteHeaderKey))
	writes := f.dialer.conn.writes
	require.Len(t, writes, 3)
	require.NotContains(t, writes[0], "previous_response_id")
	for i, write := range writes {
		require.Equal(t, "response.create", write["type"])
		require.Equal(t, false, write["store"])
		require.Equal(t, true, write["stream"])
		raw, _ := json.Marshal(write["input"])
		require.NotContains(t, string(raw), videoWSFile)
		if i == 0 {
			require.Contains(t, string(raw), "inspect")
			continue
		}
		require.Equal(t, []string{"resp_one", "resp_two"}[i-1], write["previous_response_id"])
		require.Equal(t, "function_call_output", gjson.GetBytes(raw, "0.type").String())
		require.Equal(t, []string{"call_1", "call_2"}[i-1], gjson.GetBytes(raw, "0.call_id").String())
		require.Equal(t, 1, bytes.Count(raw, []byte(testVideoFrameBase64)))
		require.NotContains(t, string(raw), "secret")
		require.NotContains(t, string(raw), "inspect")
	}
	_, _, err = f.run(t, context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, f.dialer.DialCount())
	require.Len(t, f.dialer.conn.writes, 5)
	require.NotContains(t, f.dialer.conn.writes[3], "previous_response_id")
}

func TestCodexVideoReadWSFallback(t *testing.T) {
	for _, tc := range []struct{ name, event string }{
		{"missing previous", `{"type":"error","error":{"code":"previous_response_not_found"}}`},
		{"too large", `{"type":"error","error":{"code":"websocket_message_too_large"}}`},
		{"expired", `{"type":"error","error":{"code":"websocket_connection_limit_reached"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVideoWSFixture(t, videoWSCall, tc.event)
			f.httpEvents = []string{videoWSFinal}
			res, rec, err := f.run(t, context.Background())
			require.NoError(t, err, rec.Body.String())
			require.False(t, res.OpenAIWSMode)
			require.Equal(t, "http-id", res.RequestID)
			require.Len(t, res.TurnUsages, 2)
			require.EqualValues(t, 81, res.Usage.InputTokens)
			require.Equal(t, 1, f.uploads)
			require.Equal(t, 1, f.views)
			require.Len(t, f.httpTurns, 1)
			require.NotContains(t, string(f.httpTurns[0]), "previous_response_id")
			require.Contains(t, string(f.httpTurns[0]), testVideoFrameBase64)
			require.Contains(t, string(f.httpTurns[0]), "secret")
			require.Contains(t, string(f.httpTurns[0]), "inspect")
			require.True(t, f.dialer.conn.closed)
		})
	}
}

func TestCodexVideoReadWSAudioContinuationAndHTTPReplay(t *testing.T) {
	second := strings.NewReplacer("resp_one", "resp_two", "call_1", "call_2", "fc_1", "fc_2").Replace(videoWSCall)
	f := newVideoWSFixture(t, videoWSCall, second, `{"type":"error","error":{"code":"websocket_message_too_large"}}`)
	f.account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{"gpt-5.4": {InputModalities: []string{"text", "image", "audio"}}},
	})
	f.httpEvents = []string{videoWSFinal}
	res, rec, err := f.run(t, t.Context())
	require.NoError(t, err, rec.Body.String())
	require.False(t, res.OpenAIWSMode)
	require.Equal(t, 1, f.uploads)
	require.Equal(t, 2, f.views)
	require.Len(t, f.dialer.conn.writes, 3)
	for _, write := range f.dialer.conn.writes[1:] {
		raw, err := json.Marshal(write["input"])
		require.NoError(t, err)
		require.Equal(t, 1, bytes.Count(raw, []byte("data:audio/wav;base64,UklGRg==")))
		require.Equal(t, "input_audio", gjson.GetBytes(raw, "1.content.1.type").String())
	}
	require.Len(t, f.httpTurns, 1)
	require.Equal(t, 2, bytes.Count(f.httpTurns[0], []byte("data:audio/wav;base64,UklGRg==")))
	require.NotContains(t, rec.Body.String(), "base64")
	reads := gjson.GetBytes(rec.Body.Bytes(), `output.#(type=="video_read_call")#`).Array()
	require.Len(t, reads, 2)
	for _, read := range reads {
		require.JSONEq(t, `["frames","audio"]`, read.Get("modalities").Raw)
	}
}

func TestCodexVideoReadWSModeSelection(t *testing.T) {
	for _, mode := range []string{"off", "http_bridge", "passthrough", "global_disabled", "force_http", "legacy_pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newVideoWSFixture(t, videoWSCall, videoWSFinal)
			ws := &f.svc.cfg.Gateway.OpenAIWS
			switch mode {
			case "global_disabled":
				ws.Enabled = false
			case "force_http":
				ws.ForceHTTP = true
			case "legacy_pool":
				ws.ModeRouterV2Enabled = false
				f.account.Extra = map[string]any{"openai_oauth_responses_websockets_v2_enabled": true}
			default:
				f.account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
			}
			f.httpEvents = []string{videoWSCall, videoWSFinal}
			res, rec, err := f.run(t, context.Background())
			require.NoError(t, err, rec.Body.String())
			require.Equal(t, mode == "legacy_pool", res.OpenAIWSMode)
			if mode == "legacy_pool" {
				require.Empty(t, f.httpTurns)
				return
			}
			require.Zero(t, f.dialer.DialCount())
			require.Len(t, f.httpTurns, 2)
		})
	}
}

func TestCodexVideoReadWSNoReplayAfterAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		tokens int
	}{
		{"EOF after write", nil, 30},
		{"partial then rejection", []string{`{"type":"response.created","response":{"id":"resp_two"}}`, `{"type":"error","error":{"code":"message_too_big"}}`}, 30},
		{"billable failure", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found"},"usage":{"input_tokens":7,"output_tokens":1}}}`}, 37},
		{"malformed event", []string{`{"type":"response.completed"`}, 30},
		{"rate limited", []string{`{"type":"error","error":{"code":"rate_limit_exceeded","message":"limited"}}`}, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVideoWSFixture(t, append([]string{videoWSCall}, tc.events...)...)
			res, _, err := f.run(t, context.Background())
			require.Error(t, err)
			require.NotNil(t, res)
			require.EqualValues(t, tc.tokens, res.Usage.InputTokens)
			require.Empty(t, f.httpTurns)
			require.Equal(t, 1, f.uploads)
			require.True(t, f.dialer.conn.closed)
		})
	}
}

func TestCodexVideoReadWSFrameModeration(t *testing.T) {
	f := newVideoWSFixture(t, videoWSCall)
	ctx := openaivideo.WithFrameModerator(context.Background(), func(_ context.Context, frames []string) error {
		require.Len(t, frames, 1)
		return openaivideo.NewModerationError(403, "denied")
	})
	res, _, err := f.run(t, ctx)
	require.Error(t, err)
	require.NotNil(t, res)
	require.EqualValues(t, 30, res.Usage.InputTokens)
	require.Len(t, f.dialer.conn.writes, 1)
	require.Empty(t, f.httpTurns)
}

type videoLoopbackDialer struct {
	url string
}

func (d videoLoopbackDialer) Dial(ctx context.Context, url string, headers http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	if url != "wss://chatgpt.com/backend-api/codex/responses" || proxy != "" || !HTTPUpstreamRedirectsDisabled(ctx) {
		return nil, 403, nil, errors.New("unexpected dial target")
	}
	return newDefaultOpenAIWSClientDialer().Dial(ctx, d.url, headers, "")
}

// Use the real coder/websocket client, reader loop and close handshake.
// Only the endpoint is redirected; no requests leave the local machine.
func TestCodexVideoReadWSLoopback(t *testing.T) {
	for _, mode := range []string{"success", "upgrade required", "advertised limit", "close 1009", "close after output", "unauthorized", "rate limited", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			f := newVideoWSFixture(t)
			f.httpEvents = []string{videoWSCall, videoWSFinal}
			received := make(chan []byte, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "redirect":
					if r.URL.Path != "/" {
						t.Error("followed unexpected WS redirect")
						w.WriteHeader(403)
						return
					}
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				case "upgrade required":
					w.WriteHeader(http.StatusUpgradeRequired)
					return
				case "unauthorized":
					w.WriteHeader(http.StatusUnauthorized)
					return
				case "rate limited":
					w.WriteHeader(http.StatusTooManyRequests)
					return
				case "advertised limit":
					w.Header().Set("x-codex-websocket-max-message-bytes", "1")
				}
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				for i := 0; i < 2; i++ {
					_, wire, err := conn.Read(ctx)
					if err != nil {
						return
					}
					received <- wire
					if mode == "close after output" {
						_ = conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_partial"}}`))
						_ = conn.Close(coderws.StatusMessageTooBig, "too large")
						return
					}
					if mode == "close 1009" {
						_ = conn.Close(coderws.StatusMessageTooBig, "too large")
						return
					}
					data := videoWSCall
					if i == 1 {
						// Some Responses servers omit output from the final event.
						item := gjson.Get(videoWSFinal, "response.output.0").Raw
						data = strings.Replace(videoWSFinal, item, "", 1)
						if err := conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`)); err != nil {
							return
						}
					}
					if err := conn.Write(ctx, coderws.MessageText, []byte(data)); err != nil {
						return
					}
				}
			}))
			defer server.Close()
			f.svc.openaiWSPool.setClientDialerForTest(videoLoopbackDialer{url: "ws" + strings.TrimPrefix(server.URL, "http")})
			res, rec, err := f.run(t, context.Background())
			switch mode {
			case "close after output", "unauthorized", "rate limited", "redirect":
				require.Error(t, err)
				require.Empty(t, f.httpTurns)
				return
			case "success":
				require.NoError(t, err, rec.Body.String())
				require.True(t, res.OpenAIWSMode)
				require.Empty(t, f.httpTurns)
				require.Len(t, received, 2)
				require.False(t, gjson.GetBytes(<-received, "previous_response_id").Exists())
				require.Equal(t, "resp_one", gjson.GetBytes(<-received, "previous_response_id").String())
			default:
				require.NoError(t, err, rec.Body.String())
				require.False(t, res.OpenAIWSMode)
				require.Len(t, f.httpTurns, 2)
				if mode == "close 1009" {
					require.Len(t, received, 1)
				} else {
					require.Empty(t, received)
				}
			}
			require.Equal(t, 1, f.uploads)
			require.Equal(t, 1, f.views)
			require.Contains(t, rec.Body.String(), "verified")
			require.EqualValues(t, 81, res.Usage.InputTokens)
		})
	}
}

func TestCodexVideoReadWSCredentialRotation(t *testing.T) {
	f := newVideoWSFixture(t, videoWSCall, videoWSFinal)
	res, _, err := f.run(t, context.Background())
	require.NoError(t, err)
	require.True(t, res.OpenAIWSMode)
	old := f.dialer.conn
	f.dialer.conn = &openAIWSCaptureConn{events: [][]byte{[]byte(videoWSCall), []byte(videoWSFinal)}}
	f.account.Credentials["access_token"] = "new-token"
	res, _, err = f.run(t, context.Background())
	require.NoError(t, err)
	require.True(t, res.OpenAIWSMode)
	require.Equal(t, 2, f.dialer.DialCount())
	require.Equal(t, "Bearer new-token", f.dialer.lastHeaders.Get("Authorization"))
	require.Len(t, old.writes, 2)
	require.Len(t, f.dialer.conn.writes, 2)
	require.NotContains(t, f.dialer.conn.writes[0], "previous_response_id")
}

func TestCodexVideoReadWSMissingResponseIDUsesFullInput(t *testing.T) {
	f := newVideoWSFixture(t, strings.Replace(videoWSCall, `"id":"resp_one",`, "", 1), videoWSFinal)
	res, _, err := f.run(t, context.Background())
	require.NoError(t, err)
	require.True(t, res.OpenAIWSMode)
	require.Len(t, f.dialer.conn.writes, 2)
	require.NotContains(t, f.dialer.conn.writes[1], "previous_response_id")
	input, _ := json.Marshal(f.dialer.conn.writes[1]["input"])
	require.Contains(t, string(input), "inspect")
	require.Contains(t, string(input), testVideoFrameBase64)
}

func TestCodexVideoReadWSPartialUsageOnReadFailure(t *testing.T) {
	f := newVideoWSFixture(t, videoWSCall, `{"type":"response.in_progress","response":{"id":"resp_second","usage":{"input_tokens":7,"output_tokens":4}}}`)
	res, _, err := f.run(t, context.Background())
	require.Error(t, err)
	require.NotNil(t, res)
	require.Len(t, res.TurnUsages, 2)
	require.EqualValues(t, 37, res.Usage.InputTokens)
	require.EqualValues(t, 9, res.Usage.OutputTokens)
	require.Empty(t, f.httpTurns)
}

// A frame can exceed the limit even when the initial text-only request fit.
// Once this happens, subsequent tool calls must also use full HTTP history.
func TestCodexVideoReadWSFrameExceedsHandshakeLimit(t *testing.T) {
	probe := newVideoWSFixture(t, videoWSCall, videoWSFinal)
	_, _, err := probe.run(t, context.Background())
	require.NoError(t, err)
	first, err := json.Marshal(probe.dialer.conn.writes[0])
	require.NoError(t, err)
	second, err := json.Marshal(probe.dialer.conn.writes[1])
	require.NoError(t, err)
	require.Greater(t, len(second), len(first))
	limit := (len(first) + len(second)) / 2

	f := newVideoWSFixture(t, videoWSCall)
	f.dialer.handshake.Set("x-codex-websocket-max-message-bytes", strconv.Itoa(limit))
	f.httpEvents = []string{strings.NewReplacer("resp_one", "resp_two", "call_1", "call_2", "fc_1", "fc_2").Replace(videoWSCall), videoWSFinal}
	res, rec, err := f.run(t, context.Background())
	require.NoError(t, err, rec.Body.String())
	require.Equal(t, 1, f.uploads)
	require.Equal(t, 2, f.views)
	require.Len(t, f.dialer.conn.writes, 1)
	require.Len(t, f.httpTurns, 2)
	for i, body := range f.httpTurns {
		require.NotContains(t, string(body), "previous_response_id")
		require.Contains(t, string(body), "inspect")
		require.Equal(t, i+1, bytes.Count(body, []byte(testVideoFrameBase64)))
	}
	require.Len(t, res.TurnUsages, 3)
	require.EqualValues(t, 111, res.Usage.InputTokens)
}
