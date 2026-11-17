package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSSessionAffinity_BusyPreferencePreservesOtherContexts(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 3
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 3
	// Keep spare capacity deterministic: do not prewarm beyond active demand.
	cfg.Gateway.OpenAIWS.PoolTargetUtilization = 1
	pool := newOpenAIWSConnPool(cfg)
	pool.setClientDialerForTest(&openAIWSFakeDialer{})
	t.Cleanup(pool.Close)
	req := openAIWSAcquireRequest{
		Account: &Account{ID: 9, Concurrency: 3}, WSURL: "wss://example.test/responses",
		PreserveSessionAffinity: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	busy, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	defer busy.Release()
	bindAffinityTestTurn(t, &pool.sessionAffinities, busy, affinityTestContext(1), affinityFirstPayload, "resp_busy")
	other, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	bindAffinityTestTurn(t, &pool.sessionAffinities, other, affinityTestContext(2), affinityFirstPayload, "resp_other")
	other.Release()

	req.PreferredConnID = busy.ConnID()
	next, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	defer next.Release()
	require.NotEqual(t, busy.ConnID(), next.ConnID())
	require.NotEqual(t, other.ConnID(), next.ConnID(), "use spare capacity before replacing another session's context")
}

func TestOpenAIWSSessionAffinity_BusyConnection(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		for _, test := range []struct {
			name     string
			payload  string
			upstream string
			delta    bool
		}{
			{name: "full_history", payload: affinityNextPayload, upstream: affinityOutput},
			{
				name:     "full_history_with_tool_output",
				payload:  `{"type":"response.create","model":"gpt-5.1","instructions":"system","input":[{"role":"user","content":"first"},{"type":"function_call","call_id":"call_echo","name":"echo","arguments":"{}"},{"type":"function_call_output","call_id":"call_echo","output":"done"}]}`,
				upstream: `{"type":"function_call","id":"fc_echo","status":"completed","call_id":"call_echo","name":"echo","arguments":"{}"}`,
			},
			{
				name:     "explicit_delta",
				payload:  `{"type":"response.create","model":"gpt-5.1","instructions":"system","previous_response_id":"resp_affinity_1","input":[{"type":"function_call_output","call_id":"call_echo","output":"done"}]}`,
				upstream: `{"type":"function_call","id":"fc_echo","status":"completed","call_id":"call_echo","name":"echo","arguments":"{}"}`,
				delta:    true,
			},
		} {
			t.Run(transport+"/"+test.name, func(t *testing.T) {
				svc, account, requests := newAffinityWireService(t, false, test.upstream)
				svc.cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
				svc.cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 2
				svc.cfg.Gateway.OpenAIWS.RetryTotalBudgetMS = 1
				_, err := svc.Forward(context.Background(), affinityTestContext(1), account, []byte(affinityFirstPayload))
				require.NoError(t, err)
				<-requests

				pool := svc.getOpenAIWSConnPool()
				identity := openAIWSSessionIdentityForRequest(affinityTestContext(1), []byte(affinityFirstPayload))
				binding := pool.sessionAffinities.lookup(identity, "")
				require.NotNil(t, binding)
				require.True(t, binding.conn.tryAcquire())
				defer binding.conn.release()

				// The original socket stays occupied throughout this request. There
				// is capacity to dial a second socket for a self-contained history.
				if transport == "http" {
					ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
					defer cancel()
					result, forwardErr := svc.Forward(ctx, affinityTestContext(1), account, []byte(test.payload))
					err = forwardErr
					if !test.delta {
						require.NoError(t, err)
						require.Equal(t, "response.completed", result.UpstreamTerminalEvent)
					}
				} else {
					serverErrors := make(chan error, 1)
					ingress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						conn, acceptErr := coderws.Accept(w, r, nil)
						if acceptErr != nil {
							serverErrors <- acceptErr
							return
						}
						defer conn.CloseNow()
						ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
						defer cancel()
						c := affinityTestContext(1)
						c.Request = r
						_, first, proxyErr := conn.Read(ctx)
						if proxyErr == nil {
							proxyErr = svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, account, "test-key", first, nil)
						}
						serverErrors <- proxyErr
					}))
					defer ingress.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					conn, _, dialErr := coderws.Dial(ctx, "ws"+strings.TrimPrefix(ingress.URL, "http"), nil)
					require.NoError(t, dialErr)
					defer conn.CloseNow()
					require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(test.payload)))
					_, event, readErr := conn.Read(ctx)
					if !test.delta {
						require.NoError(t, readErr)
						require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
						require.NoError(t, conn.Close(coderws.StatusNormalClosure, "done"))
					} else {
						require.Error(t, readErr)
					}
					err = <-serverErrors
				}

				if test.delta {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Empty(t, requests, "a delta must not be sent to a different socket")
				} else {
					require.NoError(t, err)
					select {
					case wire := <-requests:
						require.Empty(t, gjson.GetBytes(wire, "previous_response_id").String())
						require.JSONEq(t, gjson.Get(test.payload, "input").Raw, gjson.GetBytes(wire, "input").Raw)
					case <-time.After(time.Second):
						t.Fatal("full history did not reach the upstream")
					}
				}
				require.False(t, binding.conn.isClosed(), "the occupied socket belongs to another request")
				require.True(t, binding.conn.isLeased())
			})
		}
	}
}
