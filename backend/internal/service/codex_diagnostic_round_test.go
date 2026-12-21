package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type diagnosticProxyPool struct{ ProxyRepository }

func (*diagnosticProxyPool) ListActive(context.Context) ([]Proxy, error) {
	return []Proxy{
		{ID: 1, Protocol: "http", Host: "first.example", Port: 8080, Status: StatusActive},
		{ID: 2, Protocol: "http", Host: "second.example", Port: 8080, Status: StatusActive},
	}, nil
}

type diagnosticHTTPUpstream struct {
	HTTPUpstream
	proxies []string
	do      func(*http.Request) (*http.Response, error)
}

func (u *diagnosticHTTPUpstream) Do(req *http.Request, proxy string, _ int64, _ int) (*http.Response, error) {
	u.proxies = append(u.proxies, proxy)
	return u.do(req)
}

const diagnosticTestModel = "gpt-6-astra"

func runDiagnosticRound(ctx context.Context, svc *OpenAIGatewayService, account *Account) (CodexDiagnosticVerdict, *dubiasScorerStub) {
	scorer := &dubiasScorerStub{analysis: dubiasScored(diagnosticTestModel)}
	bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{diagnosticTestModel}, accountID: account.ID}
	return RunCodexDubiasDiagnostic(ctx, svc, bank, account.ID, diagnosticTestModel, 3*time.Second), scorer
}

func TestCodexDiagnosticRoundPinsProxy(t *testing.T) {
	for _, mode := range []string{"bound", "pool", "direct", "missing binding"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &diagnosticHTTPUpstream{do: func(*http.Request) (*http.Response, error) {
				return challengeHarvestResponse(t, "42 15 82"), nil
			}}
			svc, account, _ := challengeHarvestService(t, upstream)
			svc.settingService.proxyRepo = &diagnosticProxyPool{}
			bound := &Proxy{ID: 17, Protocol: "socks5", Host: "account.example", Port: 1080, Status: StatusActive}
			switch mode {
			case "bound":
				account.ProxyID, account.Proxy = &bound.ID, bound
			case "direct":
				svc.settingService = nil
			case "missing binding":
				account.ProxyID = &bound.ID
			}
			v, scorer := runDiagnosticRound(context.Background(), svc, account)
			if mode == "missing binding" {
				require.Equal(t, "proxy_unavailable", v.Reason)
				require.Empty(t, upstream.proxies)
				require.Zero(t, scorer.calls)
				return
			}
			require.Equal(t, "normal", v.Status)
			require.Len(t, upstream.proxies, 3)
			proxy := upstream.proxies[0]
			switch mode {
			case "bound":
				require.Equal(t, bound.URL(), proxy)
			case "pool":
				require.Contains(t, []string{"http://first.example:8080", "http://second.example:8080"}, proxy)
			case "direct":
				require.Empty(t, proxy)
			}
			require.Equal(t, []string{proxy, proxy, proxy}, upstream.proxies)
		})
	}
}

type diagnosticWSDialer struct {
	conns   []*openAIWSCaptureConn
	headers http.Header
	url     string
	proxies []string
}

func (d *diagnosticWSDialer) Dial(_ context.Context, url string, headers http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	d.url, d.headers = url, headers.Clone()
	d.proxies = append(d.proxies, proxy)
	if len(d.proxies) > len(d.conns) {
		return nil, 0, nil, errors.New("unexpected extra WS dial")
	}
	return d.conns[len(d.proxies)-1], 0, nil, nil
}

func diagnosticWSService(t *testing.T, conns ...*openAIWSCaptureConn) (*OpenAIGatewayService, *Account, *diagnosticWSDialer) {
	t.Helper()
	svc, account, _ := challengeHarvestService(t, nil)
	account.Concurrency = 1
	account.Extra = map[string]any{
		"openai_oauth_responses_websockets_v2_enabled": true,
		"openai_oauth_responses_websockets_v2_mode":    "ctx_pool",
		openAICodexTicketExtraKey(diagnosticTestModel): verifiedTicket(account, diagnosticTestModel, fakeCodexTicketState(292), "__oailb=business"),
	}
	account.Proxy = &Proxy{ID: 17, Protocol: "socks5", Host: "account.example", Port: 1080, Status: StatusActive}
	account.ProxyID = &account.Proxy.ID
	ws := &svc.cfg.Gateway.OpenAIWS
	ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2 = true, true, true
	dialer := &diagnosticWSDialer{conns: conns}
	svc.openaiWSPassthroughDialer = dialer
	return svc, account, dialer
}

func TestCodexDiagnosticRoundReusesWSV2WithIndependentChallenges(t *testing.T) {
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.created"}`),
		[]byte(`{"type":"response.output_text.delta","delta":"1 "}`),
		[]byte(`{"type":"response.output_text.delta","delta":"2"}`),
		[]byte(`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"1 2"}]}]}}`),
		[]byte(`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"3 4"}]}]}}`),
		[]byte(`{"type":"response.output_text.delta","delta":"5 6"}`),
		[]byte(`{"type":"response.done","response":{"status":"completed"}}`),
	}}
	svc, account, dialer := diagnosticWSService(t, conn)
	v, scorer := runDiagnosticRound(context.Background(), svc, account)
	require.Equal(t, "normal", v.Status, v.Reason)
	require.Equal(t, http.StatusSwitchingProtocols, v.HTTPStatus)
	require.Equal(t, []string{account.Proxy.URL()}, dialer.proxies)
	require.Equal(t, "wss://chatgpt.com/backend-api/codex/responses", dialer.url)
	require.Equal(t, "responses_websockets=2026-02-06", dialer.headers.Get("OpenAI-Beta"))
	require.Equal(t, "Bearer tok", dialer.headers.Get("Authorization"))
	require.Equal(t, "acc-1", dialer.headers.Get("ChatGPT-Account-ID"))
	require.Empty(t, dialer.headers.Get("Cookie"))
	require.Empty(t, dialer.headers.Get(openAICodexTurnStateHeader))
	require.True(t, conn.closed)
	require.Len(t, scorer.outputs, 3)
	require.Len(t, conn.writes, 3)
	turnIDs := map[string]bool{}
	for i, frame := range conn.writes {
		require.Equal(t, "response.create", frame["type"])
		require.Equal(t, diagnosticTestModel, frame["model"])
		require.Equal(t, false, frame["store"])
		require.NotContains(t, frame, "previous_response_id")
		require.Equal(t, []string{"1 2", "3 4", "5 6"}[i], scorer.outputs[i].Text)
		body, err := json.Marshal(frame)
		require.NoError(t, err)
		require.Contains(t, gjson.GetBytes(body, "input.4.content.0.text").String(), strconv.Itoa(scorer.outputs[i].ExpectedCount))
		turnID := gjson.GetBytes(body, "client_metadata.turn_id").String()
		require.NotEmpty(t, turnID)
		require.False(t, turnIDs[turnID])
		turnIDs[turnID] = true
		require.NotEmpty(t, dialer.headers.Get("session-id"))
		require.Equal(t, dialer.headers.Get("session-id"), frame["prompt_cache_key"])
	}
}

func TestCodexDiagnosticRoundReconnectsForOnlyTheInterruptedChallenge(t *testing.T) {
	first := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.output_text.delta","delta":"11"}`),
		[]byte(`{"type":"response.completed"}`),
		[]byte(`{"type":"response.output_text.delta","delta":"discard this partial output"}`),
	}}
	next := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.output_text.delta","delta":"22"}`),
		[]byte(`{"type":"response.completed"}`),
		[]byte(`{"type":"response.output_text.delta","delta":"33"}`),
		[]byte(`{"type":"response.completed"}`),
	}}
	svc, account, dialer := diagnosticWSService(t, first, next)
	_, scorer := runDiagnosticRound(context.Background(), svc, account)
	require.Equal(t, []string{account.Proxy.URL(), account.Proxy.URL()}, dialer.proxies)
	require.True(t, first.closed && next.closed)
	require.Len(t, first.writes, 2)
	require.Len(t, next.writes, 2)
	require.Equal(t, first.writes[1]["input"], next.writes[0]["input"])
	require.NotEqual(t, next.writes[0]["input"], next.writes[1]["input"])
	require.Len(t, scorer.outputs, 3)
	for i, want := range []string{"11", "22", "33"} {
		require.Equal(t, want, scorer.outputs[i].Text)
	}
}

func TestRunCodexNativeDiagnosticLimitsNetworkRetriesOnForcedHTTP(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"interrupted", io.ErrUnexpectedEOF, 2},
		{"proxy rejected credentials", errors.New("proxy authentication required"), 1},
		{"cancelled", context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, account, dialer := diagnosticWSService(t)
			account.Extra["openai_ws_force_http"] = true
			upstream := &diagnosticHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Contains(t, string(body), "same challenge")
				return nil, tc.err
			}}
			svc.httpUpstream = upstream
			v := svc.RunCodexNativeDiagnostic(context.Background(), account.ID, diagnosticTestModel, ModelTraceChallenge{Prompt: "same challenge"}, time.Second)
			require.NotEmpty(t, v.Reason)
			require.Empty(t, v.Output)
			require.Len(t, upstream.proxies, tc.calls)
			for _, proxy := range upstream.proxies {
				require.Equal(t, account.Proxy.URL(), proxy)
			}
			require.Empty(t, dialer.proxies)
		})
	}
}

func TestRunCodexNativeDiagnosticWSRejectsFailedTurnsWithoutReplay(t *testing.T) {
	for _, terminal := range []string{
		`{"type":"response.failed"}`,
		`{"type":"response.incomplete"}`,
		`{"type":"response.done","response":{"status":"failed"}}`,
		`{"type":"response.cancelled"}`,
		`{"type":"error","error":{"code":"rate_limit_exceeded"}}`,
	} {
		conn := &openAIWSCaptureConn{events: [][]byte{
			[]byte(`{"type":"response.output_text.delta","delta":"1 2 3 4"}`),
			[]byte(terminal),
		}}
		svc, account, dialer := diagnosticWSService(t, conn)
		v := svc.RunCodexNativeDiagnostic(context.Background(), account.ID, diagnosticTestModel, ModelTraceChallenge{Prompt: "challenge"}, time.Second)
		require.Empty(t, v.Output)
		require.Len(t, dialer.proxies, 1)
		require.True(t, conn.closed)
		if gjson.Get(terminal, "type").String() == "error" {
			require.Equal(t, "http_status", v.Reason)
			require.Equal(t, http.StatusTooManyRequests, v.HTTPStatus)
		} else {
			require.Equal(t, "response_incomplete", v.Reason)
		}
	}
}

func TestCodexDiagnosticRoundWSDeadlineStopsRemainingChallenges(t *testing.T) {
	conn := &openAIWSCaptureConn{
		readDelays: []time.Duration{time.Second},
		events:     [][]byte{[]byte(`{"type":"response.completed"}`)},
	}
	svc, account, dialer := diagnosticWSService(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	v, scorer := runDiagnosticRound(ctx, svc, account)
	require.Equal(t, "failed", v.Status)
	require.Equal(t, "timeout", v.Reason)
	require.True(t, conn.closed)
	require.Len(t, dialer.proxies, 1)
	require.Len(t, conn.writes, 1)
	require.Zero(t, scorer.calls)
}
