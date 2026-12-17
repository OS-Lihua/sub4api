//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type codexCapacityUpstream struct {
	service.HTTPUpstream
	calls  []int64
	second string
	sse    bool
	cancel func()
}

func (u *codexCapacityUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	const capacity = `{"type":"error","error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded","message":"Codex is at capacity, please try again later"}}`
	status, contentType, body := http.StatusTooManyRequests, "application/json", capacity
	if u.sse {
		status, contentType, body = http.StatusOK, "text/event-stream", "data: "+capacity+"\n\n"
	}
	if len(u.calls) == 1 && u.cancel != nil {
		u.cancel()
	}
	if len(u.calls) == 2 && u.second == "ordinary429" {
		status, contentType, body = http.StatusTooManyRequests, "application/json", `{"error":{"type":"rate_limit_error","message":"too many requests"}}`
	}
	// Keep a broken retry loop bounded in the negative tests.
	if (u.second == "success" && accountID == 2) || (u.second != "success" && len(u.calls) > 2) {
		status, contentType, body = http.StatusOK, "application/json", `{"id":"resp_ok","status":"completed","model":"gpt-6.2-astra","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`
	}
	h := make(http.Header)
	h.Set("Content-Type", contentType)
	if status != http.StatusOK {
		h.Set("Retry-After", "4")
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func newCodexCapacityContext(t *testing.T, ctx context.Context, stream bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	c, rec := newOpenAIResponsesFailoverTestContext(t, ctx)
	body, err := json.Marshal(gin.H{"model": "gpt-6.2-astra", "stream": stream, "input": "hello"})
	require.NoError(t, err)
	c.Request.Header.Set("User-Agent", "ai-sdk/openai/4.0.15")
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	return c, rec
}

func TestOpenAIResponsesCodexCapacityAcrossRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	up := &codexCapacityUpstream{second: "success"}
	h := newOpenAIResponsesFailoverTestHandler(t, up)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := range 18 {
		c, rec := newCodexCapacityContext(t, ctx, false)
		start := len(up.calls)
		h.Responses(c)
		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, json.Valid(rec.Body.Bytes()))
		if i < 2 {
			require.Equal(t, []int64{1, 2}, up.calls[start:])
		} else {
			require.Equal(t, []int64{2}, up.calls[start:])
		}
	}
}

func TestOpenAIResponsesCodexCapacityBeforeFirstStreamByte(t *testing.T) {
	gin.SetMode(gin.TestMode)
	up := &codexCapacityUpstream{second: "capacity", sse: true}
	h := newOpenAIResponsesFailoverTestHandler(t, up)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, rec := newCodexCapacityContext(t, ctx, true)
	h.Responses(c)
	require.Equal(t, []int64{1, 2}, up.calls)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
}

func TestOpenAIResponsesCodexCapacityFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name, second string
		sse, cancel  bool
		want         int
	}{
		{"HTTP then success", "success", false, false, 200},
		{"SSE then success", "success", true, false, 200},
		{"two overloaded accounts", "capacity", false, false, 503},
		{"no retry on alternate", "ordinary429", false, false, 429},
		{"disconnected", "success", false, true, 499},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			up := &codexCapacityUpstream{second: tt.second, sse: tt.sse}
			if tt.cancel {
				up.cancel = cancel
			}
			h := newOpenAIResponsesFailoverTestHandler(t, up, service.Account{
				ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Schedulable: true, Priority: 2, Credentials: map[string]any{"access_token": "token-3"},
			})
			c, rec := newCodexCapacityContext(t, ctx, false)
			h.Responses(c)
			if tt.cancel {
				require.Equal(t, []int64{1}, up.calls)
				require.Equal(t, tt.want, c.Writer.Status())
				require.Empty(t, rec.Body.String())
				return
			}
			require.Equal(t, []int64{1, 2}, up.calls)
			require.Equal(t, tt.want, rec.Code, rec.Body.String())
			require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
			require.NotContains(t, rec.Body.String(), "event:")
			events := c.MustGet(service.OpsUpstreamErrorsKey).([]*service.OpsUpstreamErrorEvent)
			require.Equal(t, http.StatusTooManyRequests, events[0].UpstreamStatusCode)
			require.Equal(t, int64(1), events[0].AccountID)
			if tt.want == 200 {
				require.Equal(t, "resp_ok", gjson.GetBytes(rec.Body.Bytes(), "id").String())
				require.NotContains(t, rec.Body.String(), "capacity")
				require.Empty(t, rec.Header().Get("Retry-After"))
			} else {
				require.Equal(t, "4", rec.Header().Get("Retry-After"))
				if tt.want == 503 {
					require.Equal(t, "server_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
				}
			}
		})
	}
}
