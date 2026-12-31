package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	infraerrors "github.com/MACOS-DO/sub4api/internal/pkg/errors"
)

const (
	videoReadInherit  = "inherit"
	videoReadEnabled  = "enabled"
	videoReadDisabled = "disabled"
)

// CodexVideoReadSettings is an admin override. Null limits follow deployment
// settings independently, even after an administrator changes the mode.
type CodexVideoReadSettings struct {
	Mode string `json:"mode"`
	// Nil lets existing deployments use audio on models that support it.
	AudioEnabled    *bool  `json:"audio_enabled,omitempty"`
	MaxConcurrency  *int   `json:"max_concurrency"`
	MaxWorkingBytes *int64 `json:"max_working_bytes"`
}

// CodexVideoReadDefaults exposes the deployment values behind the overrides.
type CodexVideoReadDefaults struct {
	Enabled         bool  `json:"enabled"`
	MaxConcurrency  int   `json:"max_concurrency"`
	MaxWorkingBytes int64 `json:"max_working_bytes"`
}

func codexVideoReadDefaults(cfg *config.Config) CodexVideoReadDefaults {
	d := CodexVideoReadDefaults{
		MaxConcurrency:  config.DefaultCodexVideoReadMaxConcurrency,
		MaxWorkingBytes: config.DefaultCodexVideoReadMaxWorkingBytes,
	}
	if cfg != nil {
		d.Enabled = cfg.Gateway.CodexVideoReadBridgeEnabled
		if cfg.Gateway.CodexVideoReadMaxConcurrency > 0 {
			d.MaxConcurrency = cfg.Gateway.CodexVideoReadMaxConcurrency
		}
		if cfg.Gateway.CodexVideoReadMaxWorkingBytes > 0 {
			d.MaxWorkingBytes = cfg.Gateway.CodexVideoReadMaxWorkingBytes
		}
	}
	return d
}

func (s *SettingService) CodexVideoReadDefaults() CodexVideoReadDefaults {
	return codexVideoReadDefaults(s.cfg)
}

func (v CodexVideoReadSettings) validate() error {
	switch v.Mode {
	case videoReadInherit, videoReadEnabled, videoReadDisabled:
	default:
		return infraerrors.BadRequest("INVALID_CODEX_VIDEO_READ_MODE", "codex_video_read.mode must be inherit, enabled or disabled")
	}
	if v.MaxConcurrency != nil && *v.MaxConcurrency <= 0 {
		return infraerrors.BadRequest("INVALID_CODEX_VIDEO_READ_CONCURRENCY", "codex_video_read.max_concurrency must be positive or null")
	}
	if v.MaxWorkingBytes != nil && *v.MaxWorkingBytes <= 0 {
		return infraerrors.BadRequest("INVALID_CODEX_VIDEO_READ_MEMORY", "codex_video_read.max_working_bytes must be positive or null")
	}
	return nil
}

func parseCodexVideoReadSettings(raw string) CodexVideoReadSettings {
	value := CodexVideoReadSettings{Mode: videoReadInherit}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &value); err != nil || value.validate() != nil {
			slog.Warn("invalid stored codex_video_read settings, disabling hosted video reads")
			return CodexVideoReadSettings{Mode: videoReadDisabled}
		}
	}
	return value
}

// Only hosted video requests consult this cache. Serialize refreshes with
// invalidation so a slow read cannot republish an old policy after a save.
type codexVideoReadCache struct {
	mu        sync.Mutex
	value     CodexVideoReadSettings
	expiresAt time.Time
}

func (c *codexVideoReadCache) invalidate() {
	c.mu.Lock()
	c.expiresAt = time.Time{}
	c.mu.Unlock()
}

func (s *SettingService) codexVideoReadOverrides(ctx context.Context) CodexVideoReadSettings {
	if s == nil || s.settingRepo == nil {
		return CodexVideoReadSettings{Mode: videoReadInherit}
	}
	c := &s.codexVideoReadCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(c.expiresAt) {
		return c.value
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	raw, err := s.settingRepo.GetValue(dbCtx, SettingKeyCodexVideoRead)
	if err != nil && !errors.Is(err, ErrSettingNotFound) {
		// Never reopen a disabled bridge on a settings read failure.
		if c.expiresAt.IsZero() {
			c.value = CodexVideoReadSettings{Mode: videoReadDisabled}
		}
		c.expiresAt = time.Now().Add(time.Second)
		return c.value
	}
	c.value = parseCodexVideoReadSettings(raw)
	c.expiresAt = time.Now().Add(5 * time.Second)
	return c.value
}
