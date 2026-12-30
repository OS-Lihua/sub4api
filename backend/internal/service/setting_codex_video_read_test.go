//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCodexVideoReadAdminPolicy(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{}
	repo := newStubSettingRepo()
	settings := NewSettingService(repo, cfg)
	svc := &OpenAIGatewayService{cfg: cfg, settingService: settings}
	oauth := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	key := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	apply := func(raw string) {
		t.Helper()
		require.NoError(t, repo.Set(ctx, SettingKeyCodexVideoRead, raw))
		settings.codexVideoReadCache.invalidate()
	}
	require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, nil))
	apply(`{"mode":"enabled"}`)
	require.True(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, nil))
	require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, key, nil))
	oauth.Extra = map[string]any{CodexVideoReadBridgeExtraKey: false}
	require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, nil))
	key.Extra = map[string]any{CodexVideoReadBridgeExtraKey: true}
	require.True(t, svc.IsCodexVideoReadBridgeEnabled(ctx, key, nil))

	groupID := int64(1)
	apiKey := &APIKey{GroupID: &groupID}
	svc.channelService = NewChannelService(&videoBridgeTestChannelRepo{
		channels: []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{groupID},
			FeaturesConfig: map[string]any{CodexVideoReadBridgeExtraKey: false}}},
		platforms: map[int64]string{groupID: PlatformOpenAI},
	}, nil, nil, nil, nil)
	oauth.Extra = nil
	require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, apiKey))
	oauth.Extra = map[string]any{CodexVideoReadBridgeExtraKey: true}
	require.True(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, apiKey))
	for _, raw := range []string{`{"mode":"disabled"}`, `{"mode":"invalid"}`, `{invalid`} {
		apply(raw)
		for _, acc := range []*Account{oauth, key} {
			require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, acc, apiKey))
			require.Equal(t, "video_read_bridge_disabled", openAIVideoReadAccountBridgeVetoReason(ctx, svc, &groupID, acc))
		}
		_, err := svc.AcquireVideoReadLease(ctx)
		require.ErrorIs(t, err, ErrCodexVideoReadDisabled)
	}
	apply(`{"mode":"inherit"}`)
	require.True(t, svc.IsCodexVideoReadBridgeEnabled(ctx, oauth, apiKey))
	require.True(t, svc.IsCodexVideoReadBridgeEnabled(ctx, key, apiKey))
}

type videoReadUnavailableRepo struct{ SettingRepository }

func (videoReadUnavailableRepo) GetValue(context.Context, string) (string, error) {
	return "", errors.New("database unavailable")
}

func TestCodexVideoReadAdminUnavailable(t *testing.T) {
	s := NewSettingService(videoReadUnavailableRepo{}, &config.Config{})
	require.Equal(t, videoReadDisabled, s.codexVideoReadOverrides(t.Context()).Mode)
}

func TestCodexVideoReadConcurrentLimitUpdates(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{}
	repo := newStubSettingRepo()
	settings := NewSettingService(repo, cfg)
	gateway := &OpenAIGatewayService{cfg: cfg, settingService: settings}
	store := gateway.VideoStore()
	defer store.Stop()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 128 {
				lease, err := gateway.AcquireVideoReadLease(ctx)
				if err == nil {
					_ = lease.AddFrameBytes(1 << 20)
					lease.ReleaseAll()
				}
			}
		})
	}
	for range 32 {
		for _, raw := range []string{`{"mode":"enabled","max_concurrency":2,"max_working_bytes":1048576}`, `{"mode":"disabled"}`, `{"mode":"inherit"}`} {
			require.NoError(t, repo.Set(ctx, SettingKeyCodexVideoRead, raw))
			settings.codexVideoReadCache.invalidate()
		}
	}
	wg.Wait()
	require.Zero(t, store.ActiveReads())
	require.Zero(t, store.WorkingUsed())
	lease, err := gateway.AcquireVideoReadLease(ctx)
	require.NoError(t, err)
	defer lease.ReleaseAll()
	require.NoError(t, lease.AddFrameBytes(512<<20))
	require.Error(t, lease.AddFrameBytes(1))
}
