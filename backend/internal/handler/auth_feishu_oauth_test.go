package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	dbent "github.com/MACOS-DO/sub4api/ent"
	"github.com/MACOS-DO/sub4api/ent/authidentity"
	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFeishuSubjectSignup(t *testing.T) {
	const subject = "ou_lab_member"
	cfg := config.OIDCConnectConfig{
		Enabled: true, FeishuAutoSignup: true, IssuerURL: service.FeishuOIDCIssuer,
		AuthorizeURL:   "https://passport.feishu.cn/suite/passport/oauth/authorize",
		TokenURL:       "https://passport.feishu.cn/suite/passport/oauth/token",
		UserInfoURL:    "https://passport.feishu.cn/suite/passport/oauth/userinfo",
		UserInfoIDPath: "open_id", UserInfoUsernamePath: "name",
		FrontendRedirectURL: "/auth/oidc/callback",
	}
	const profile = `{"open_id":"ou_lab_member","name":"实验室同学","avatar_url":"https://example.org/a.jpg"}`
	setup := func(t *testing.T, opts oauthPendingFlowTestHandlerOptions) (*AuthHandler, *dbent.Client) {
		t.Helper()
		h, client := newOAuthPendingFlowTestHandlerWithDependencies(t, opts)
		t.Cleanup(func() { _ = client.Close() })
		return h, client
	}
	finish := func(t *testing.T, h *AuthHandler, settings config.OIDCConnectConfig, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/auth/oauth/oidc/callback", nil)
		h.finishOIDCOAuthCallback(c, settings, nil, oidcParseUserInfo(body, settings), settings.FrontendRedirectURL, "/dashboard", "browser", oauthIntentLogin)
		require.Equal(t, http.StatusFound, w.Code)
		return w
	}
	callback := func(t *testing.T, h *AuthHandler) *httptest.ResponseRecorder {
		t.Helper()
		return finish(t, h, cfg, profile)
	}
	t.Run("callback and exchange twice issue one signup grant", func(t *testing.T) {
		assigner := &oauthPendingFlowDefaultSubAssignerStub{}
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{
			defaultSubAssigner: assigner, settingValues: map[string]string{
				service.SettingKeyAuthSourceDefaultOIDCGrantOnSignup: "true",
				service.SettingKeyAuthSourceDefaultOIDCSubscriptions: `[{"group_id":40,"validity_days":36500}]`,
			},
		})
		for range 2 {
			w := callback(t, h)
			require.Equal(t, cfg.FrontendRedirectURL, w.Header().Get("Location"))
			cookie := findCookie(w.Result().Cookies(), oauthPendingSessionCookieName)
			require.NotNil(t, cookie)
			exchange := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(exchange)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/oauth/pending/exchange", nil)
			req.AddCookie(cookie)
			req.AddCookie(encodedCookie(oauthPendingBrowserCookieName, "browser"))
			c.Request = req
			h.ExchangePendingOAuthCompletion(c)
			require.Equal(t, http.StatusOK, exchange.Code, exchange.Body.String())
			var payload struct {
				Data map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(exchange.Body.Bytes(), &payload))
			require.NotEmpty(t, payload.Data["access_token"])
			require.NotEmpty(t, payload.Data["refresh_token"])
			require.Empty(t, payload.Data["step"])
			require.NotEqual(t, true, payload.Data["adoption_required"])
		}
		ctx := context.Background()
		user, err := client.User.Query().Only(ctx)
		require.NoError(t, err)
		require.Equal(t, service.OIDCSubjectEmail(service.FeishuOIDCIssuer, subject), user.Email)
		require.Equal(t, "实验室同学", user.Username)
		require.Equal(t, "oidc", user.SignupSource)
		identity, err := client.AuthIdentity.Query().Where(authidentity.ProviderTypeEQ("oidc")).Only(ctx)
		require.NoError(t, err)
		require.Equal(t, user.ID, identity.UserID)
		require.Equal(t, subject, identity.ProviderSubject)
		require.Len(t, assigner.calls, 1)
		require.Equal(t, user.ID, assigner.calls[0].UserID)
		require.Equal(t, int64(40), assigner.calls[0].GroupID)
		require.Equal(t, 36500, assigner.calls[0].ValidityDays)
	})
	t.Run("never link local accounts by profile email", func(t *testing.T) {
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{})
		ctx := context.Background()
		old, err := client.User.Create().SetEmail("member@example.org").SetPasswordHash("existing").SetRole(service.RoleUser).SetStatus(service.StatusActive).Save(ctx)
		require.NoError(t, err)
		w := finish(t, h, cfg, `{"open_id":"ou_lab_member","name":"Member","email":"member@example.org"}`)
		require.Equal(t, cfg.FrontendRedirectURL, w.Header().Get("Location"))
		require.Equal(t, old.ID, client.User.Query().OnlyX(ctx).ID)
		require.Zero(t, client.AuthIdentity.Query().CountX(ctx))
		pending := client.PendingAuthSession.Query().OnlyX(ctx)
		require.NotNil(t, pending.TargetUserID)
		require.Equal(t, old.ID, *pending.TargetUserID)
		completion := pending.LocalFlowState[oauthCompletionResponseKey].(map[string]any)
		require.Equal(t, oauthPendingChoiceStep, completion["step"])
	})
	for _, tc := range []struct {
		name   string
		mutate func(*config.OIDCConnectConfig)
	}{
		{"opt in required", func(c *config.OIDCConnectConfig) { c.FeishuAutoSignup = false }},
		{"different provider", func(c *config.OIDCConnectConfig) { c.IssuerURL = "https://issuer.example.org" }},
		{"different userinfo endpoint", func(c *config.OIDCConnectConfig) { c.UserInfoURL = "https://issuer.example.org/userinfo" }},
		{"different token endpoint", func(c *config.OIDCConnectConfig) { c.TokenURL = "https://issuer.example.org/token" }},
		{"different authorize endpoint", func(c *config.OIDCConnectConfig) { c.AuthorizeURL = "https://issuer.example.org/authorize" }},
		{"upstream verification required", func(c *config.OIDCConnectConfig) { c.RequireEmailVerified = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, client := setup(t, oauthPendingFlowTestHandlerOptions{})
			settings := cfg
			tc.mutate(&settings)
			finish(t, h, settings, profile)
			require.Zero(t, client.User.Query().CountX(context.Background()))
			require.Zero(t, client.AuthIdentity.Query().CountX(context.Background()))
		})
	}
	t.Run("missing open_id must not use fallback subject", func(t *testing.T) {
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{})
		finish(t, h, cfg, `{"sub":"ou_lab_member","name":"Member"}`)
		require.Zero(t, client.User.Query().CountX(context.Background()))
	})
	t.Run("non-string open_id is not an identity", func(t *testing.T) {
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{})
		finish(t, h, cfg, `{"open_id":123,"name":"Test"}`)
		require.Zero(t, client.User.Query().CountX(context.Background()))
	})
	t.Run("reserved address cannot claim an existing user", func(t *testing.T) {
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{})
		ctx := context.Background()
		_, err := client.User.Create().SetEmail(service.OIDCSubjectEmail(service.FeishuOIDCIssuer, subject)).
			SetPasswordHash("existing").SetRole(service.RoleAdmin).SetStatus(service.StatusActive).Save(ctx)
		require.NoError(t, err)
		w := callback(t, h)
		require.Contains(t, w.Header().Get("Location"), "signup_failed")
		require.Zero(t, client.AuthIdentity.Query().CountX(ctx))
		require.Zero(t, client.PendingAuthSession.Query().CountX(ctx))
	})
	t.Run("grant failure rolls back account and identity", func(t *testing.T) {
		h, client := setup(t, oauthPendingFlowTestHandlerOptions{settingValues: map[string]string{
			service.SettingKeyAuthSourceDefaultOIDCGrantOnSignup: "true",
			service.SettingKeyAuthSourceDefaultOIDCSubscriptions: `[{"group_id":40,"validity_days":36500}]`,
		}})
		w := callback(t, h)
		require.Contains(t, w.Header().Get("Location"), "signup_failed")
		require.Zero(t, client.User.Query().CountX(context.Background()))
		require.Zero(t, client.AuthIdentity.Query().CountX(context.Background()))
	})
	for _, tc := range []struct {
		name string
		opts oauthPendingFlowTestHandlerOptions
	}{
		{"registration closed", oauthPendingFlowTestHandlerOptions{settingValues: map[string]string{service.SettingKeyRegistrationEnabled: "false"}}},
		{"local email verification", oauthPendingFlowTestHandlerOptions{emailVerifyEnabled: true}},
		{"force email", oauthPendingFlowTestHandlerOptions{settingValues: map[string]string{service.SettingKeyForceEmailOnThirdPartySignup: "true"}}},
		{"email suffix policy", oauthPendingFlowTestHandlerOptions{settingValues: map[string]string{service.SettingKeyRegistrationEmailSuffixWhitelist: `["@example.com"]`}}},
		{"invitation required", oauthPendingFlowTestHandlerOptions{invitationEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, client := setup(t, tc.opts)
			callback(t, h)
			require.Zero(t, client.User.Query().CountX(context.Background()))
			require.Zero(t, client.AuthIdentity.Query().CountX(context.Background()))
		})
	}
}
