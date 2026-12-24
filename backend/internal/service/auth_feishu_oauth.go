package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	dbent "github.com/MACOS-DO/sub4api/ent"
	infraerrors "github.com/MACOS-DO/sub4api/internal/pkg/errors"
)

const FeishuOIDCIssuer = "https://passport.feishu.cn"

// OIDCSubjectEmail is the stable internal address used by the OIDC callback.
func OIDCSubjectEmail(issuer, subject string) string {
	key := strings.ToLower(strings.TrimSpace(issuer)) + "\x1f" + strings.TrimSpace(subject)
	sum := sha256.Sum256([]byte(key))
	return "oidc-" + hex.EncodeToString(sum[:16]) + OIDCConnectSyntheticEmailDomain
}

// TryRegisterFeishuSubject provisions the authenticated subject and its signup subscriptions
// together. An existing internal address alone never proves ownership of an account.
// A nil user and nil error leave registration to the interactive flow.
func (s *AuthService) TryRegisterFeishuSubject(ctx context.Context, subject, username string, claims map[string]any, promoCode string) (*User, error) {
	if s == nil || s.settingService == nil || s.entClient == nil || s.userRepo == nil {
		return nil, ErrServiceUnavailable
	}
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return nil, infraerrors.BadRequest("OAUTH_SUBJECT_MISSING", "oauth subject is missing")
	}
	// Read all interactive requirements together. A failed settings read must
	// never be interpreted as permission to continue without verification.
	policy, err := s.settingService.settingRepo.GetMultiple(ctx, []string{
		SettingKeyRegistrationEnabled, SettingKeyEmailVerifyEnabled, SettingKeyInvitationCodeEnabled,
		SettingKeyForceEmailOnThirdPartySignup, SettingKeyRegistrationEmailSuffixWhitelist,
	})
	if err != nil {
		return nil, ErrServiceUnavailable
	}
	if policy[SettingKeyRegistrationEnabled] != "true" {
		return nil, ErrRegDisabled
	}
	if policy[SettingKeyEmailVerifyEnabled] == "true" || policy[SettingKeyInvitationCodeEnabled] == "true" ||
		policy[SettingKeyForceEmailOnThirdPartySignup] == "true" ||
		len(ParseRegistrationEmailSuffixWhitelist(policy[SettingKeyRegistrationEmailSuffixWhitelist])) > 0 {
		return nil, nil
	}
	plan, err := s.loadSignupGrantPlan(ctx, "oidc")
	if err != nil {
		return nil, ErrServiceUnavailable
	}
	user, err := s.newEmailOAuthUser(ctx, OIDCSubjectEmail(FeishuOIDCIssuer, subject), username, "oidc", plan)
	if err != nil {
		return nil, err
	}

	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	if err := s.userRepo.Create(txCtx, user); err != nil {
		if !errors.Is(err, ErrEmailExists) && !dbent.IsConstraintError(err) {
			return nil, err
		}
		// A concurrent callback may have committed the same identity while we waited.
		_ = tx.Rollback()
		owner, lookupErr := s.findEmailOAuthIdentityOwner(ctx, "oidc", FeishuOIDCIssuer, subject)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if owner == nil {
			return nil, ErrEmailExists
		}
		if !owner.IsActive() {
			return nil, ErrUserNotActive
		}
		return owner, nil
	}
	if err := tx.AuthIdentity.Create().SetUserID(user.ID).
		SetProviderType("oidc").SetProviderKey(FeishuOIDCIssuer).SetProviderSubject(subject).
		SetIssuer(FeishuOIDCIssuer).SetMetadata(claims).Exec(txCtx); err != nil {
		return nil, err
	}
	for _, item := range plan.Subscriptions {
		if s.defaultSubAssigner == nil {
			return nil, ErrServiceUnavailable
		}
		if _, _, err := s.defaultSubAssigner.AssignOrExtendSubscription(txCtx, &AssignSubscriptionInput{
			UserID: user.ID, GroupID: item.GroupID, ValidityDays: item.ValidityDays,
			Notes: "auto assigned by signup defaults",
		}); err != nil {
			return nil, fmt.Errorf("assign Feishu signup subscription: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	_ = s.snapshotPlatformQuotaDefaults(ctx, user.ID, &plan)
	s.bindOAuthAffiliate(ctx, user.ID, "")
	return s.applyOAuthSignupPromoCode(ctx, user, promoCode), nil
}
