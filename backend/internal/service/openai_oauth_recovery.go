package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
)

const (
	OpenAIOAuthRejectedReason        GatewayFailureReason = "openai_oauth_rejected"
	openAIOAuthRejectedClientMessage                      = "OpenAI OAuth credentials permanently rejected; sign in again"
)

// OpenAIOAuthConditionalErrorRepository atomically quarantines a permanently
// rejected OpenAI OAuth account only while its credentials remain unchanged.
type OpenAIOAuthConditionalErrorRepository interface {
	SetOpenAIOAuthErrorIfCredentialsUnchanged(ctx context.Context, id int64, expectedCredentials map[string]any, errorMsg string) (bool, error)
}

func (s *OpenAIGatewayService) openAIOAuthCredentialOwner(ctx context.Context, account *Account) (*Account, error) {
	if account != nil && account.IsShadow() {
		if s.accountRepo == nil {
			return nil, errors.New("OpenAI OAuth credential owner is unavailable")
		}
		return resolveCredentialAccount(ctx, s.accountRepo, account)
	}
	return account, nil
}

type openAIRefreshRejection struct {
	credentials [sha256.Size]byte
	err         *openai.RefreshTokenError
}

func openAIRefreshFingerprint(account *Account) [sha256.Size]byte {
	// Do not retain raw tokens in failure state. Include auth identity as well as
	// both tokens so reauthorization, even for the same account, restores access.
	value, _ := json.Marshal([]string{account.Platform, account.Type, account.GetCredential("access_token"), account.GetCredential("refresh_token"), account.GetCredential("client_id"), account.GetCredential("chatgpt_account_id"), account.GetCredential(openAIAuthModeCredentialKey), account.GetCredential(openAIAuthModeLegacyCredentialKey)})
	return sha256.Sum256(value)
}

func (api *OAuthRefreshAPI) openAIRefreshFailure(account *Account) *openai.RefreshTokenError {
	if api == nil || account == nil || !account.IsOpenAIOAuth() {
		return nil
	}
	value, ok := api.openAIFailures.Load(account.ID)
	if !ok {
		return nil
	}
	failure := value.(openAIRefreshRejection)
	if failure.credentials == openAIRefreshFingerprint(account) {
		return failure.err
	}
	return nil
}

func (api *OAuthRefreshAPI) recordOpenAIRefreshFailure(account *Account, err *openai.RefreshTokenError) {
	if api == nil || account == nil || !account.IsOpenAIOAuth() || err == nil || !err.Permanent {
		return
	}
	api.openAIFailures.Store(account.ID, openAIRefreshRejection{credentials: openAIRefreshFingerprint(account), err: err})
}

func canRecoverOpenAIOAuth(account *Account) bool {
	return account != nil && account.IsOpenAIOAuth() && !account.IsOpenAIPersonalAccessToken() &&
		!account.IsOpenAIAgentIdentity() && !strings.HasPrefix(strings.TrimSpace(account.GetOpenAIAccessToken()), "at-") &&
		strings.TrimSpace(account.GetOpenAIRefreshToken()) != ""
}

type openAIUnauthorizedRefreshExecutor struct {
	OAuthRefreshExecutor
	rejectedToken string
	accountID     string
}

func (e *openAIUnauthorizedRefreshExecutor) CanRefresh(account *Account) bool {
	return canRecoverOpenAIOAuth(account) && e.OAuthRefreshExecutor.CanRefresh(account) && account.GetCredential("chatgpt_account_id") == e.accountID
}

func (e *openAIUnauthorizedRefreshExecutor) NeedsRefresh(account *Account, _ time.Duration) bool {
	// A concurrent refresh already repaired this same account. Reuse the durable
	// access token instead of consuming its newly rotated refresh token again.
	return account.GetOpenAIAccessToken() == e.rejectedToken
}

// RefreshAfterUnauthorized performs at most one token-endpoint call, independent
// of expiry. It shares the proactive/background lock and rereads credentials
// before acting. Callers may replay the rejected HTTP request only once.
func (p *OpenAITokenProvider) RefreshAfterUnauthorized(ctx context.Context, account *Account, rejectedAccessToken string) (string, error) {
	if p == nil || p.refreshAPI == nil || p.executor == nil || !canRecoverOpenAIOAuth(account) || strings.TrimSpace(rejectedAccessToken) == "" {
		return "", errors.New("OpenAI OAuth unauthorized recovery is unavailable")
	}
	executor := &openAIUnauthorizedRefreshExecutor{OAuthRefreshExecutor: p.executor, rejectedToken: rejectedAccessToken, accountID: account.GetCredential("chatgpt_account_id")}
	result, err := p.refreshAPI.RefreshIfNeeded(withOAuthRefreshRequestPath(ctx), account, executor, 0)
	if err != nil {
		var rejection *openai.RefreshTokenError
		if errors.As(err, &rejection) {
			if rejection.Permanent && result != nil && result.Account != nil {
				p.quarantineRejectedOpenAIOAuthAccount(result.Account, rejection)
			}
			return "", rejection
		}
		return "", errors.New("OpenAI OAuth unauthorized recovery temporarily failed")
	}
	if result == nil || result.LockHeld || result.Account == nil {
		return "", errors.New("OpenAI OAuth refresh is already in progress")
	}
	token := result.Account.GetOpenAIAccessToken()
	if strings.TrimSpace(token) == "" {
		return "", errors.New("OpenAI OAuth refresh returned no access token")
	}
	if p.tokenCache != nil {
		// Delete the previous access token; the ordinary provider path will cache
		// the durable replacement with its expiry-derived TTL.
		_ = p.tokenCache.DeleteAccessToken(ctx, OpenAITokenCacheKey(result.Account))
	}
	return token, nil
}

// RecordUnauthorizedAfterRefresh suppresses further refresh attempts only for
// the exact credential version used by the rejected replay. When storage
// supports conditional quarantine, that exact rejected version is also marked
// error so scheduling stops selecting it; a concurrently reauthorized account
// is left untouched.
func (p *OpenAITokenProvider) RecordUnauthorizedAfterRefresh(ctx context.Context, account *Account, rejectedAccessToken string) {
	if p == nil || p.refreshAPI == nil || p.accountRepo == nil || !canRecoverOpenAIOAuth(account) {
		return
	}
	mu := p.refreshAPI.getLocalLock(OpenAITokenCacheKey(account))
	if err := mu.Lock(ctx); err != nil {
		return
	}
	defer mu.Unlock()
	latest, err := p.accountRepo.GetByID(ctx, account.ID)
	if err != nil || latest == nil || latest.ID != account.ID || !canRecoverOpenAIOAuth(latest) || latest.GetCredential("chatgpt_account_id") != account.GetCredential("chatgpt_account_id") || latest.GetOpenAIAccessToken() != rejectedAccessToken {
		return
	}
	rejection := &openai.RefreshTokenError{StatusCode: http.StatusUnauthorized, Permanent: true}
	p.refreshAPI.recordOpenAIRefreshFailure(latest, rejection)
	p.quarantineRejectedOpenAIOAuthAccount(latest, rejection)
	if p.tokenCache != nil {
		_ = p.tokenCache.DeleteAccessToken(ctx, OpenAITokenCacheKey(latest))
	}
}

// quarantineRejectedOpenAIOAuthAccount atomically disables an OpenAI OAuth
// account only if the exact credential document that failed validation is still
// active in storage. Repositories without conditional quarantine remain guarded
// by the in-memory rejection map without risking clobbering a reauthorization.
func (p *OpenAITokenProvider) quarantineRejectedOpenAIOAuthAccount(account *Account, rejection *openai.RefreshTokenError) {
	if p == nil || p.accountRepo == nil || account == nil || rejection == nil || !rejection.Permanent {
		return
	}
	if !canRecoverOpenAIOAuth(account) {
		return
	}
	conditionalRepo, ok := p.accountRepo.(OpenAIOAuthConditionalErrorRepository)
	if !ok {
		return
	}
	bgCtx := context.Background()
	applied, err := conditionalRepo.SetOpenAIOAuthErrorIfCredentialsUnchanged(bgCtx, account.ID, account.Credentials, rejection.Error())
	if err != nil {
		slog.Warn("openai_token_provider.set_error_failed",
			"account_id", account.ID,
			"error", err,
		)
		return
	}
	if !applied {
		return
	}
	if p.runtimeBlocker != nil {
		p.runtimeBlocker.BlockAccountScheduling(account, time.Time{}, string(OpenAIOAuthRejectedReason))
	}
	if p.tokenCache != nil {
		if delErr := p.tokenCache.DeleteAccessToken(bgCtx, OpenAITokenCacheKey(account)); delErr != nil {
			slog.Warn("openai_token_provider.cache_delete_failed",
				"account_id", account.ID,
				"error", delErr,
			)
		}
	}
	slog.Warn("openai_token_provider.account_disabled_oauth_rejected",
		"account_id", account.ID,
		"reason", rejection.Error(),
		"status_code", rejection.StatusCode,
		"code", rejection.Code,
	)
}

func (s *OpenAIGatewayService) wrapOpenAIAccessTokenError(c *gin.Context, account *Account, err error) error {
	var rejection *openai.RefreshTokenError
	if err == nil || !errors.As(err, &rejection) || !rejection.Permanent {
		return err
	}
	if account != nil && c != nil {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:   nil,
			ProxyName: opsProxyNameUnknown,
			Platform:  PlatformOpenAI,
			AccountID: account.ID,
			Stage:     string(GatewayFailureStageAccountAuth),
			Scope:     string(GatewayFailureScopeAccount),
			Reason:    string(OpenAIOAuthRejectedReason),
			Kind:      "credential_failover",
			Message:   rejection.Error(),
		})
	}
	return &UpstreamFailoverError{
		Stage:             GatewayFailureStageAccountAuth,
		Scope:             GatewayFailureScopeAccount,
		Reason:            OpenAIOAuthRejectedReason,
		NextAccountAction: NextAccountRetry,
		ClientStatusCode:  http.StatusServiceUnavailable,
		ClientMessage:     openAIOAuthRejectedClientMessage,
	}
}
