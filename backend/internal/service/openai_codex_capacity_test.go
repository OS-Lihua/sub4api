package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	codexCapacityError  = `{"code":"turn_rate_limit_exceeded","type":"rate_limit_error","message":"Codex is at capacity, please try again later"}`
	codexCapacityEvent  = `{"type":"error","error":` + codexCapacityError + `}`
	codexCapacityFailed = `{"type":"response.failed","response":{"id":"resp_failed","status":"failed","error":` + codexCapacityError + `}}`
)

func TestOpenAICodexCapacityFailoverClassification(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    string
		headers http.Header
		want    bool
	}{
		{"error", codexCapacityEvent, nil, true},
		{"response.failed", codexCapacityFailed, nil, true},
		{"case and whitespace", `{"error":{"code":" TURN_RATE_LIMIT_EXCEEDED ","message":" CODEX is at capacity. Please try again later. "}}`, nil, true},
		{"generic turn limit", `{"error":{"code":"turn_rate_limit_exceeded","message":"Rate limit exceeded"}}`, nil, false},
		{"unrelated 429", `{"error":{"code":"rate_limit_exceeded","message":"Codex is at capacity, please try again later"}}`, nil, false},
		{"echoed input", `{"error":{"code":"turn_rate_limit_exceeded","message":"Invalid input"},"input":` + codexCapacityError + `}`, nil, false},
		{"mixed objects", `{"response":{"error":{"code":"turn_rate_limit_exceeded"}},"error":{"message":"Codex is at capacity"}}`, nil, false},
		{"explicit reset", `{"response":{"error":{"code":"turn_rate_limit_exceeded","message":"Codex is at capacity","resets_in_seconds":1800}}}`, nil, false},
		{"quota", `{"error":{"code":"turn_rate_limit_exceeded","type":"usage_limit_reached","message":"Codex is at capacity"}}`, nil, false},
		{"insufficient quota", `{"error":{"code":"insufficient_quota","message":"Codex is at capacity"}}`, nil, false},
		{"policy", `{"error":{"code":"cyber_policy","message":"Codex is at capacity"}}`, nil, false},
		{"reset time", `{"error":{"code":"turn_rate_limit_exceeded","message":"Codex is at capacity","resets_at":1800000000}}`, nil, false},
		{"actual HTTP quota header", codexCapacityEvent, http.Header{"X-Codex-Primary-Used-Percent": {"100"}}, false},
		{"forbidden", `{"type":"error","status":403,"error":` + codexCapacityError + `}`, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &OpenAIGatewayService{}
			account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
			failure := s.newOpenAIAccountFailoverError(account, http.StatusTooManyRequests, tt.headers, []byte(tt.body), "", false, true)
			require.Equal(t, tt.want, failure.IsOpenAICapacityShed())
			if tt.want {
				require.False(t, failure.RetryableOnSameAccount)
				require.True(t, failure.SameAccountRetryDeadline.IsZero())
				require.True(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.ShouldReportAccountScheduleFailure())
				require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
				require.Equal(t, http.StatusServiceUnavailable, failure.ClientStatusCode)
				require.NotEmpty(t, failure.ClientMessage)
				require.Zero(t, s.openAIOAuth429RetryDeadline(account))
			}
		})
	}
}

func TestOpenAIWSV2CodexCapacity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const ordinary429 = `{"type":"error","error":{"code":"rate_limit_exceeded","type":"rate_limit_error","message":"Rate limit exceeded"}}`
	for _, tt := range []struct {
		name                           string
		prior, event                   string
		stream, continuation, failover bool
	}{
		{"nonstream", "", codexCapacityEvent, false, false, true},
		{"metadata before error", `{"type":"response.created","response":{"id":"resp_old"}}`, codexCapacityEvent, true, false, true},
		{"nested failure", "", codexCapacityFailed, false, false, true},
		{"nested failure with output", "", `{"type":"response.failed","response":{"error":` + codexCapacityError + `,"output":[{"type":"function_call"}]}}`, true, false, false},
		{"after text", `{"type":"response.output_text.delta","delta":"partial"}`, codexCapacityEvent, true, false, false},
		{"buffered tool call", `{"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","name":"write_file"}}`, codexCapacityEvent, false, false, false},
		{"continuation", "", codexCapacityEvent, false, true, false},
		{"ordinary 429", "", ordinary429, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", "ai-sdk/openai/4.0.15")
			cfg := newOpenAIWSV2TestConfig()
			cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
			conn := &openAIWSCaptureConn{}
			if tt.prior != "" {
				conn.events = append(conn.events, []byte(tt.prior))
			}
			conn.events = append(conn.events, []byte(tt.event))
			pool := newOpenAIWSConnPool(cfg)
			t.Cleanup(pool.Close)
			headers := make(http.Header)
			headers.Set(openAIWSTurnStateHeader, "discard-me")
			headers.Set("X-Codex-Primary-Used-Percent", "100")
			pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn, handshake: headers})
			proxyID := int64(7)
			account := &Account{
				ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
				Schedulable: true, Concurrency: 5, ProxyID: &proxyID,
				Proxy:       &Proxy{ID: proxyID, Name: "test-proxy", Protocol: "http", Host: "127.0.0.1", Port: 8080},
				Credentials: map[string]any{"access_token": "dummy"},
				Extra:       map[string]any{"openai_oauth_responses_websockets_v2_enabled": true},
			}
			repo := &openAIWSRateLimitSignalRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{*account}}}
			rl := NewRateLimitService(repo, nil, cfg, nil, nil)
			s := &OpenAIGatewayService{
				cfg: cfg, rateLimitService: rl, accountRepo: repo, httpUpstream: &httpUpstreamRecorder{},
				cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
				toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool,
			}
			rl.SetAccountRuntimeBlocker(s)
			body := gin.H{"model": "gpt-6.2-astra", "stream": tt.stream, "input": "hello"}
			if tt.continuation {
				body["previous_response_id"] = "resp_previous"
			}
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			result, err := s.Forward(c.Request.Context(), c, account, raw)
			var failure *UpstreamFailoverError
			require.Equal(t, tt.failover, errors.As(err, &failure), "err=%v, body=%s", err, rec.Body)
			require.Empty(t, repo.rateLimitCalls)
			require.False(t, s.isOpenAIAccountRuntimeBlocked(account))
			require.False(t, s.isOpenAIAccountModelRuntimeBlocked(account, "gpt-6.2-astra"), "one attempt must not open the breaker")
			if tt.failover {
				require.Nil(t, result)
				require.True(t, failure.IsOpenAICapacityShed())
				require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
				require.False(t, failure.RetryableOnSameAccount)
				require.Zero(t, s.openAIOAuth429RetryDeadline(account))
				require.False(t, c.Writer.Written())
				require.False(t, IsResponseCommitted(c))
				require.Empty(t, rec.Body.String())
				require.Empty(t, rec.Header().Get(openAIWSTurnStateHeader))
				events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
				require.Len(t, events, 1)
				require.Equal(t, "failover", events[0].Kind)
				require.Equal(t, account.ID, events[0].AccountID)
				require.Equal(t, http.StatusTooManyRequests, events[0].UpstreamStatusCode)
				require.Equal(t, account.ProxyID, events[0].ProxyID)
			} else if !tt.stream {
				require.Error(t, err)
				require.Equal(t, http.StatusTooManyRequests, rec.Code)
				require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
				require.True(t, IsResponseCommitted(c))
			} else {
				require.Equal(t, 1, strings.Count(rec.Body.String(), "turn_rate_limit_exceeded"))
				if err != nil {
					require.True(t, IsResponseCommitted(c))
				}
			}
		})
	}
}

func TestOpenAICodexCapacityModelCooldown(t *testing.T) {
	const model = "gpt-6.2-astra"
	account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"model_mapping": map[string]any{"public-alias": model, model: "another-model"}}}
	s := &OpenAIGatewayService{}
	for i := 1; i <= 14; i++ {
		require.False(t, s.handleOpenAIAccountUpstreamError(context.Background(), account, 429, nil, []byte(codexCapacityEvent), model))
		require.Equal(t, i >= 2, s.isOpenAIAccountModelRuntimeBlocked(account, "public-alias"))
	}
	// An in-flight response must not clear a block or extend its first cooldown.
	s.ReportOpenAIAccountScheduleResult(account, model, true, nil)
	state := s.getOpenAIAccountModelTransientState()
	require.True(t, state.isBlocked(account.ID, model, time.Now()))
	require.False(t, state.isBlocked(account.ID, model, time.Now().Add(31*time.Second)))
	require.True(t, s.isOpenAIAccountRequestRuntimeBlocked(account, "public-alias", false))
	require.False(t, s.isOpenAIAccountRequestRuntimeBlocked(account, model, false), "do not map the canonical key twice")
	require.False(t, s.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6.3-astra", false))
	require.False(t, s.isOpenAIAccountRequestRuntimeBlocked(&Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, model, false))
	require.False(t, s.isOpenAIAccountRuntimeBlocked(account))
	require.Zero(t, s.openAIOAuth429RetryDeadline(account))
	require.Zero(t, s.openaiOAuth429WindowCount.Load())
}

func TestOpenAICodexCapacityProbeBackoff(t *testing.T) {
	const model = "gpt-6.2-astra"
	state := newOpenAIAccountModelTransientState(4)
	now := time.Now()
	account := &Account{ID: 6}
	require.Equal(t, 1, state.recordCapacityFailure(account, model, now).FailureStreak)
	now = now.Add(11 * time.Second)
	require.Equal(t, 1, state.recordCapacityFailure(account, model, now).FailureStreak)
	now = now.Add(time.Second)
	rejection := state.recordCapacityFailure(account, model, now)
	require.Equal(t, 30*time.Second, rejection.Cooldown)
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 2 * time.Minute} {
		now = rejection.BlockUntil
		_, ok := state.tryCapacityProbe(6, model, now.Add(-time.Millisecond))
		require.False(t, ok)
		probe, ok := state.tryCapacityProbe(6, model, now)
		require.True(t, ok)
		require.NotNil(t, probe)
		require.True(t, state.isBlocked(6, model, now))
		state.recordSuccess(6, model)
		require.True(t, state.isBlocked(6, model, now))
		_, ok = state.tryCapacityProbe(6, model, now)
		require.False(t, ok)
		rejection = state.recordCapacityFailure(&Account{ID: 6, openAICapacityProbe: probe}, model, now)
		require.Equal(t, want, rejection.Cooldown)
		state.recordResult(6, model, probe, true)
		require.True(t, state.isBlocked(6, model, now))
	}
	probe, ok := state.tryCapacityProbe(6, model, rejection.BlockUntil)
	require.True(t, ok)
	state.recordResult(6, model, probe, true)
	require.Zero(t, state.size())
}

func TestOpenAICodexCapacitySingleConcurrentProbe(t *testing.T) {
	const model = "gpt-6.2-astra"
	now := time.Now()
	state := newOpenAIAccountModelTransientState(4)
	account := &Account{ID: 6}
	state.recordCapacityFailure(account, model, now)
	until := state.recordCapacityFailure(account, model, now).BlockUntil
	var wg sync.WaitGroup
	winners := make(chan *openAICodexCapacityProbe, 64)
	for range cap(winners) {
		wg.Go(func() {
			if probe, ok := state.tryCapacityProbe(6, model, until); ok {
				winners <- probe
			}
		})
	}
	wg.Wait()
	close(winners)
	require.Len(t, winners, 1)
	first := <-winners
	require.NotNil(t, first)
	next, ok := state.tryCapacityProbe(6, model, first.until)
	require.True(t, ok, "an abandoned probe must expire")
	require.NotNil(t, next)
	state.recordResult(6, model, first, true)
	require.True(t, state.isBlocked(6, model, first.until))
	state.recordResult(6, model, next, false)
	require.False(t, state.isBlocked(6, model, first.until))
}

func TestOpenAICodexCapacityProbeScheduler(t *testing.T) {
	const model = "gpt-6.2-astra"
	for _, advanced := range []string{"true", "false"} {
		t.Run("advanced="+advanced, func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			account := Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 4,
				Credentials: map[string]any{"model_mapping": map[string]any{"public-alias": model, "gpt-5.1": "gpt-5.1"}}}
			s := &OpenAIGatewayService{
				accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{account}},
				cache:       &schedulerTestGatewayCache{}, cfg: &config.Config{},
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(advanced),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			group := int64(123)
			choose := func(req string) (*Account, error) {
				selection, _, err := s.SelectAccountWithScheduler(ctx, &group, "", "", req, nil, OpenAIUpstreamTransportAny, false)
				if err != nil {
					return nil, err
				}
				if selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
				return selection.Account, nil
			}
			state := s.getOpenAIAccountModelTransientState()
			now := time.Now().Add(-time.Minute)
			state.recordCapacityFailure(&account, model, now)
			state.recordCapacityFailure(&account, model, now)
			probe, err := choose("public-alias")
			require.NoError(t, err)
			require.NotNil(t, probe.openAICapacityProbe)
			_, err = choose("public-alias")
			require.ErrorIs(t, err, ErrNoAvailableAccounts)
			other, err := choose("gpt-5.1")
			require.NoError(t, err)
			require.Nil(t, other.openAICapacityProbe)
			s.ReportOpenAIAccountScheduleResult(&account, model, true, nil)
			require.True(t, state.isBlocked(account.ID, model, time.Now()))
			s.ReportOpenAIAccountScheduleResult(probe, model, true, nil)
			next, err := choose("public-alias")
			require.NoError(t, err)
			require.Nil(t, next.openAICapacityProbe)
			require.Zero(t, state.size())
		})
	}
}

func TestOpenAICodexCapacityNativeWebSocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		for _, tt := range []struct {
			name         string
			events       []string
			wantFailover bool
		}{
			{"early error", []string{codexCapacityEvent}, true},
			{"early failed", []string{codexCapacityFailed}, true},
			{"after output", []string{`{"type":"response.output_text.delta","delta":"partial"}`, codexCapacityEvent, codexCapacityFailed}, false},
		} {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
					Credentials: map[string]any{"access_token": "dummy"},
					Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": mode}}
				cfg := passthroughLifecycleConfig()
				cfg.Gateway.OpenAIWS.OAuthEnabled = true
				upstream := newStagedPassthroughConn()
				s := newPassthroughLifecycleService(cfg, upstream)
				repo := &openAIWSRateLimitSignalRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{*account}}}
				s.accountRepo = repo
				s.rateLimitService = NewRateLimitService(repo, nil, cfg, nil, nil)
				s.rateLimitService.SetAccountRuntimeBlocker(s)
				if mode == OpenAIWSIngressModeCtxPool {
					conn := &openAIWSCaptureConn{}
					for _, event := range tt.events {
						conn.events = append(conn.events, []byte(event))
					}
					s.openaiWSPool = newOpenAIWSConnPool(cfg)
					defer s.openaiWSPool.Close()
					s.openaiWSPool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
				}
				server, serverErr := startPassthroughLifecycleServer(t, ctx, s, account)
				defer server.Close()
				client := dialPassthroughLifecycleClient(t, server)
				defer client.CloseNow()
				if mode == OpenAIWSIngressModePassthrough {
					requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
					for _, event := range tt.events {
						upstream.Send(event)
					}
				}
				if !tt.wantFailover {
					for range tt.events {
						_, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
						require.NoError(t, err)
					}
					_ = client.CloseNow()
				}
				select {
				case err := <-serverErr:
					var failure *UpstreamFailoverError
					require.Equal(t, tt.wantFailover, errors.As(err, &failure), "err=%v", err)
					if tt.wantFailover {
						require.True(t, failure.IsOpenAICodexTurnCapacity())
						require.False(t, failure.RetryableOnSameAccount)
					}
				case <-ctx.Done():
					t.Fatal("websocket did not terminate")
				}
				require.Empty(t, repo.rateLimitCalls)
				require.Equal(t, 1, s.getOpenAIAccountModelTransientState().size())
				require.False(t, s.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.1"), "an error/failed pair is a single attempt")
			})
		}
	}
}

func TestOpenAICodexCapacityBufferedSSEReplaySafety(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prior   string
		failure string
		retry   bool
	}{
		{"only metadata", `{"type":"response.created","response":{"id":"resp_start"}}`, codexCapacityFailed, true},
		{"text", `{"type":"response.output_text.delta","delta":"partial"}`, codexCapacityEvent, false},
		{"tool", `{"type":"response.output_item.added","item":{"type":"function_call","name":"run"}}`, codexCapacityFailed, false},
		{"terminal output", "", `{"type":"response.failed","response":{"output":[{"type":"function_call"}],"error":` + codexCapacityError + `}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := "data: " + tt.prior + "\n\ndata: " + tt.failure + "\n\n"
			for _, passthrough := range []bool{false, true} {
				s := newNonStreamingFailoverService()
				c, rec := newNonStreamingFailoverContext(t)
				account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				resp := newNonStreamingSSEResponse()
				resp.Header.Set("X-Codex-Primary-Used-Percent", "100")
				var err error
				if passthrough {
					_, err = s.handlePassthroughSSEToJSON(resp, c, account, []byte(body), "gpt-6.2-astra", "gpt-6.2-astra")
				} else {
					_, err = s.handleSSEToJSON(resp, c, account, []byte(body), "gpt-6.2-astra", "gpt-6.2-astra")
				}
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.IsOpenAICodexTurnCapacity())
				require.Equal(t, tt.retry, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
				require.Empty(t, rec.Body.String())
			}
		})
	}
}

func TestOpenAICodexCapacityExplicit503(t *testing.T) {
	for _, tc := range []struct {
		code    string
		blocked bool
	}{
		{"server_is_overloaded", true},
		{"slow_down", true},
		{"server_error", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s := &OpenAIGatewayService{}
			account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
			body := []byte(`{"type":"error","error":{"code":"` + tc.code + `","message":"service unavailable"}}`)
			s.handleOpenAIAccountUpstreamError(context.Background(), account, 503, nil, body, "gpt-6.2-astra")
			require.False(t, s.isOpenAIAccountModelRuntimeBlocked(account, "gpt-6.2-astra"))
			s.handleOpenAIStreamTerminalAccountSideEffects(nil, account, body, "service unavailable", nil, "gpt-6.2-astra")
			require.Equal(t, tc.blocked, s.isOpenAIAccountModelRuntimeBlocked(account, "gpt-6.2-astra"))
			require.False(t, s.isOpenAIAccountRuntimeBlocked(account))
		})
	}
}
