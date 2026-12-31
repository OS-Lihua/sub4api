package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSettingHandlerCodexVideoRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.Gateway.CodexVideoReadBridgeEnabled = true
	cfg.Gateway.CodexVideoReadMaxConcurrency = 18
	cfg.Gateway.CodexVideoReadMaxWorkingBytes = 256 << 20
	repo := &settingHandlerRepoStub{}
	svc := service.NewSettingService(repo, cfg)
	h := NewSettingHandler(svc, nil, nil, nil, nil, nil, nil)
	request := func(body string, status int) gjson.Result {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		method, handle := http.MethodPut, h.UpdateSettings
		if body == "" {
			method, handle = http.MethodGet, h.GetSettings
		}
		c.Request = httptest.NewRequest(method, "/api/v1/admin/settings", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handle(c)
		require.Equal(t, status, w.Code, "%s", w.Body.String())
		return gjson.GetBytes(w.Body.Bytes(), "data")
	}
	const defaults = `{"enabled":true,"max_concurrency":18,"max_working_bytes":268435456}`
	const inherit = `{"mode":"inherit","max_concurrency":null,"max_working_bytes":null}`
	initial := request("", http.StatusOK)
	require.JSONEq(t, defaults, initial.Get("codex_video_read_defaults").Raw)
	require.JSONEq(t, inherit, initial.Get("codex_video_read").Raw)

	audioOff := request(`{"codex_video_read":{"audio_enabled":false}}`, http.StatusOK)
	require.Equal(t, gjson.False, audioOff.Get("codex_video_read.audio_enabled").Type)
	partial := request(`{"codex_video_read":{"mode":"enabled"}}`, http.StatusOK)
	require.Equal(t, "false", partial.Get("codex_video_read.audio_enabled").Raw)
	require.Equal(t, "true", request(`{"codex_video_read":{"audio_enabled":true}}`, http.StatusOK).Get("codex_video_read.audio_enabled").Raw)
	require.JSONEq(t, inherit, request(`{"codex_video_read":{"mode":"inherit","audio_enabled":null}}`, http.StatusOK).Get("codex_video_read").Raw)

	request(`{"codex_video_read":{"max_concurrency":7,"max_working_bytes":104857600}}`, http.StatusOK)
	stopped := request(`{"codex_video_read":{"mode":"disabled"}}`, http.StatusOK)
	require.JSONEq(t, `{"mode":"disabled","max_concurrency":7,"max_working_bytes":104857600}`, stopped.Get("codex_video_read").Raw)
	reset := request(`{"codex_video_read":{"max_working_bytes":null}}`, http.StatusOK)
	require.JSONEq(t, `{"mode":"disabled","max_concurrency":7,"max_working_bytes":null}`, reset.Get("codex_video_read").Raw)

	for _, raw := range []string{
		`{"mode":"enabled","max_concurrency":64,"max_working_bytes":4294967296}`,
		`{"mode":"disabled","max_concurrency":null,"max_working_bytes":134217728}`,
		inherit,
	} {
		saved := request(`{"codex_video_read":`+raw+`}`, http.StatusOK)
		require.JSONEq(t, raw, repo.values[service.SettingKeyCodexVideoRead])
		require.JSONEq(t, raw, saved.Get("codex_video_read").Raw)
		require.JSONEq(t, defaults, saved.Get("codex_video_read_defaults").Raw)
		require.JSONEq(t, raw, request("{}", http.StatusOK).Get("codex_video_read").Raw)
		require.NotContains(t, repo.lastUpdates, service.SettingKeyCodexVideoRead)
		require.JSONEq(t, raw, request("", http.StatusOK).Get("codex_video_read").Raw)
	}

	for _, raw := range []string{
		`{"mode":"unknown"}`,
		`{"audio_enabled":"true"}`,
		`{"mode":"enabled","max_concurrency":0}`,
		`{"mode":"disabled","max_concurrency":1.5}`,
		`{"mode":"inherit","max_working_bytes":-1}`,
		`{"mode":"enabled","max_working_bytes":9223372036854775808}`,
	} {
		repo.lastUpdates = nil
		request(`{"codex_video_read":`+raw+`}`, http.StatusBadRequest)
		require.Nil(t, repo.lastUpdates)
		require.JSONEq(t, inherit, repo.values[service.SettingKeyCodexVideoRead])
	}
}
