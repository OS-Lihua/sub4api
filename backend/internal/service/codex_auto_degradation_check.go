package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/MACOS-DO/sub4api/internal/pkg/errors"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/google/uuid"
)

const (
	// CodexAutoDegradationCheckExtraKey 是 accounts.extra 中保存本功能
	// 每账号调度状态的 key：{"status","checked_at","next_check_at",
	// "blocked_until","circuit_open","recovered_at","models","probe_mode","reason","probe_results"}。
	CodexAutoDegradationCheckExtraKey = "codex_degradation_check"

	// CodexAutoDegradationCheckReasonSource 是写入 temp_unschedulable_reason
	// 的机器可读标记。只有携带降智检测 source 的封锁才会被本功能自动解除，
	// 503 临时停调规则等其它子系统写入的封锁必须原样存活。
	CodexAutoDegradationCheckReasonSource = "auto_degradation_check"

	codexAutoDegradationCheckDefaultIntervalMinutes  = 10
	codexAutoDegradationCheckDefaultBlockMinutes     = 30
	codexAutoDegradationCheckDefaultPassiveThreshold = 3
	codexAutoDegradationCheckMinPassiveThreshold     = 1
	codexAutoDegradationCheckMaxPassiveThreshold     = 20
	codexAutoDegradationCheckSettingsCacheTTL        = 30 * time.Second
	codexAutoDegradationCheckSettingsErrorTTL        = 5 * time.Second
	// 锁存熔断保护租约余量：确保在复检排队、探测执行或遭遇临时错误重试期间，
	// TempUnschedulableUntil 始终晚于 NextCheckAt，绝不到点裸放行漏进业务流量。
	codexAutoDegradationMinCircuitLeaseGrace  = 5 * time.Minute
	codexAutoDegradationMaxCircuitLeaseGrace  = 15 * time.Minute
	codexAutoDegradationMaxRecoveryRetryDelay = 5 * time.Minute
	// 运行器扫描周期：以分钟粒度发现到期账号，具体间隔由设置决定。
	codexAutoDegradationCheckCycleInterval = time.Minute
	// 每批最多 8 个账号，为每个账号预留一轮模型检测时间，另留调度余量。
	codexAutoDegradationCheckMaxPerRun     = 8
	codexAutoDegradationCheckRunTimeout    = codexAutoDegradationCheckMaxPerRun*CodexDiagnosticRoundTimeout + 4*time.Minute
	codexAutoDegradationCheckLeaderLockKey = "codex:auto_degradation:check:leader"
	// Redis 锁不自动续期。正常结束时立即释放，异常退出时由 TTL 兜底。
	codexAutoDegradationCheckLeaderLockTTL = codexAutoDegradationCheckRunTimeout + time.Minute

	codexAutoDegradationStatusNormal    = "normal"
	codexAutoDegradationStatusDegraded  = "degraded"
	codexAutoDegradationStatusUncertain = "uncertain"
	codexAutoDegradationStatusFailed    = "failed"
)

// CodexAutoDegradationCheckSettings 控制自动降智轮询、自动熔断自愈与实时被动双信号检测。
// 各项能力均支持独立启停：
//   - Enabled：正常/未限流账号定时降智轮询开关（默认关闭，避免意外产生探测流量）；
//   - CircuitBreakerEnabled：检测到降智时自动熔断停调开关（默认开启）；
//   - AutoRecoverEnabled：已被降智熔断账号到期自动用探针复检并在通过后自动重启调度开关（默认关闭，可随轮询或单独开启）；
//   - RecoveryVerifyQuestion：熔断恢复时加测推理题（答案 21）双确认开关（默认开启）；
//   - PassiveEnabled / PassiveBlockEnabled：实时业务请求 HTTP 头 + top_p 被动双信号检测与达阈值熔断开关（零额外流量，默认开启）。
type CodexAutoDegradationCheckSettings struct {
	Enabled                bool     `json:"enabled"`
	IntervalMinutes        int      `json:"interval_minutes"`
	BlockMinutes           int      `json:"block_minutes"`
	Models                 []string `json:"models"`
	ProbeMode              string   `json:"probe_mode"`
	ProbeModes             []string `json:"probe_modes"`
	CircuitBreakerEnabled  bool     `json:"circuit_breaker_enabled"`
	AutoRecoverEnabled     bool     `json:"auto_recover_enabled"`
	RecoveryVerifyQuestion bool     `json:"recovery_verify_question"`
	PassiveEnabled         bool     `json:"passive_enabled"`
	PassiveThreshold       int      `json:"passive_threshold"`
	PassiveBlockEnabled    bool     `json:"passive_block_enabled"`
}

type cachedCodexAutoDegradationCheckSettings struct {
	settings  CodexAutoDegradationCheckSettings
	expiresAt int64
}

// DefaultCodexAutoDegradationCheckSettings 返回缺省配置：
// 主动巡检与主动复检默认关闭（无额外上游请求）、轻量双信号探针、10 分钟一检、
// 熔断复检 30 分钟、默认模型 gpt-6.1-sol；自动熔断与恢复推理双测开启；被动双信号检测开启（连续 3 次）。
func DefaultCodexAutoDegradationCheckSettings() *CodexAutoDegradationCheckSettings {
	return &CodexAutoDegradationCheckSettings{
		Enabled:                false,
		IntervalMinutes:        codexAutoDegradationCheckDefaultIntervalMinutes,
		BlockMinutes:           codexAutoDegradationCheckDefaultBlockMinutes,
		Models:                 []string{"gpt-6.1-sol"},
		ProbeMode:              CodexDegradationProbeModeLightweight,
		ProbeModes:             []string{CodexDegradationProbeModeLightweight},
		CircuitBreakerEnabled:  true,
		AutoRecoverEnabled:     false,
		RecoveryVerifyQuestion: true,
		PassiveEnabled:         true,
		PassiveThreshold:       codexAutoDegradationCheckDefaultPassiveThreshold,
		PassiveBlockEnabled:    true,
	}
}

// UnmarshalCodexAutoDegradationCheckSettings 解析存储的 JSON 配置并兼容旧版结构：
//   - 若旧版 JSON 未包含 auto_recover_enabled 字段，则默认跟随 enabled 状态；
//   - 若旧版 JSON 仅包含单选 probe_mode 而无 probe_modes，则自动回填 probe_modes。
func UnmarshalCodexAutoDegradationCheckSettings(raw string) (*CodexAutoDegradationCheckSettings, error) {
	defaults := DefaultCodexAutoDegradationCheckSettings()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaults, nil
	}
	settings := *defaults
	settings.ProbeModes = nil
	if err := json.Unmarshal([]byte(trimmed), &settings); err != nil {
		return nil, err
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawFields); err == nil {
		if _, hasAutoRecover := rawFields["auto_recover_enabled"]; !hasAutoRecover {
			settings.AutoRecoverEnabled = settings.Enabled
		}
		if _, hasProbeModes := rawFields["probe_modes"]; !hasProbeModes {
			settings.ProbeModes = nil
		}
	}
	normalizeCodexAutoDegradationCheckSettings(&settings)
	return &settings, nil
}

// ValidateCodexAutoDegradationCheckSettings 是保存路径的校验入口：
// interval/block ≥ 1；probe_modes / probe_mode 合法且无重复；models 必须非空、无重复且使用 GPT 模型名。
func ValidateCodexAutoDegradationCheckSettings(settings *CodexAutoDegradationCheckSettings) error {
	if settings == nil {
		return infraerrors.BadRequest("INVALID_CODEX_AUTO_DEGRADATION_CHECK_SETTINGS", "settings cannot be nil")
	}
	if settings.IntervalMinutes < 1 {
		return infraerrors.BadRequest("INVALID_CODEX_AUTO_DEGRADATION_CHECK_INTERVAL", "interval_minutes must be at least 1")
	}
	if settings.BlockMinutes < 1 {
		return infraerrors.BadRequest("INVALID_CODEX_AUTO_DEGRADATION_CHECK_BLOCK", "block_minutes must be at least 1")
	}
	if settings.ProbeModes != nil {
		if len(settings.ProbeModes) == 0 {
			return infraerrors.BadRequest(
				"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PROBE_MODE",
				"probe_modes must not be empty",
			)
		}
		seenModes := make(map[string]struct{}, len(settings.ProbeModes))
		for _, rawMode := range settings.ProbeModes {
			parsed := parseCodexDegradationProbeModeStrict(rawMode)
			if parsed == "" {
				return infraerrors.BadRequest(
					"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PROBE_MODE",
					"probe_modes must only contain lightweight, audio, or dubias",
				)
			}
			if _, dup := seenModes[parsed]; dup {
				return infraerrors.BadRequest(
					"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PROBE_MODE",
					fmt.Sprintf("duplicate probe mode %q", parsed),
				)
			}
			seenModes[parsed] = struct{}{}
		}
		if strings.TrimSpace(settings.ProbeMode) != "" && parseCodexDegradationProbeModeStrict(settings.ProbeMode) == "" {
			return infraerrors.BadRequest(
				"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PROBE_MODE",
				"probe_mode must be lightweight, audio, or dubias",
			)
		}
	} else if normalizeCodexDegradationProbeMode(settings.ProbeMode) == "" {
		return infraerrors.BadRequest(
			"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PROBE_MODE",
			"probe_mode must be lightweight, audio, or dubias",
		)
	}
	if settings.PassiveThreshold < 0 || settings.PassiveThreshold > codexAutoDegradationCheckMaxPassiveThreshold ||
		(settings.PassiveEnabled && settings.PassiveThreshold < codexAutoDegradationCheckMinPassiveThreshold) {
		return infraerrors.BadRequest(
			"INVALID_CODEX_AUTO_DEGRADATION_CHECK_PASSIVE_THRESHOLD",
			fmt.Sprintf("passive_threshold must be between %d and %d", codexAutoDegradationCheckMinPassiveThreshold, codexAutoDegradationCheckMaxPassiveThreshold),
		)
	}
	if len(settings.Models) == 0 {
		return infraerrors.BadRequest("INVALID_CODEX_AUTO_DEGRADATION_CHECK_MODELS", "models must not be empty")
	}
	if len(settings.Models) > 32 {
		return infraerrors.BadRequest("INVALID_CODEX_AUTO_DEGRADATION_CHECK_MODELS", "select up to 32 models")
	}
	seen := make(map[string]struct{}, len(settings.Models))
	for _, model := range settings.Models {
		if !strings.HasPrefix(model, "gpt-") || len(model) <= len("gpt-") || len(model) > 128 || strings.ContainsAny(model, " \t\r\n") {
			return infraerrors.BadRequest(
				"INVALID_CODEX_AUTO_DEGRADATION_CHECK_MODELS",
				fmt.Sprintf("unknown diagnostic model %q", model),
			)
		}
		if _, dup := seen[model]; dup {
			return infraerrors.BadRequest(
				"INVALID_CODEX_AUTO_DEGRADATION_CHECK_MODELS",
				fmt.Sprintf("duplicate diagnostic model %q", model),
			)
		}
		seen[model] = struct{}{}
	}
	return nil
}

// GetCodexAutoDegradationCheckSettings 读取运行器配置；key 缺失时返回默认值，
// 字段缺失/非法时逐项回退默认，保证运行器永远拿到可用配置。
func (s *SettingService) GetCodexAutoDegradationCheckSettings(ctx context.Context) (*CodexAutoDegradationCheckSettings, error) {
	defaults := DefaultCodexAutoDegradationCheckSettings()
	if s == nil || s.settingRepo == nil {
		return defaults, nil
	}
	value, err := s.settingRepo.GetValue(ctx, SettingKeyCodexAutoDegradationCheck)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return defaults, nil
		}
		return nil, fmt.Errorf("get codex auto degradation check settings: %w", err)
	}
	settings, err := UnmarshalCodexAutoDegradationCheckSettings(value)
	if err != nil {
		return nil, fmt.Errorf("parse codex auto degradation check settings: %w", err)
	}
	return settings, nil
}

// GetCodexAutoDegradationCheckSettingsCached 返回自动/被动降智检测配置（30s 进程内缓存）。
// 供请求热路径使用，DB 失败时回退最近已知值或默认值。
func (s *SettingService) GetCodexAutoDegradationCheckSettingsCached(ctx context.Context) CodexAutoDegradationCheckSettings {
	if s == nil {
		return *DefaultCodexAutoDegradationCheckSettings()
	}
	now := time.Now().UnixNano()
	if cached, ok := s.codexAutoDegradationCheckCache.Load().(*cachedCodexAutoDegradationCheckSettings); ok && cached != nil && now < cached.expiresAt {
		return cloneCodexAutoDegradationCheckSettings(cached.settings)
	}
	val, _, _ := s.codexAutoDegradationCheckSF.Do("codex_auto_degradation_check", func() (any, error) {
		if cached, ok := s.codexAutoDegradationCheckCache.Load().(*cachedCodexAutoDegradationCheckSettings); ok && cached != nil && time.Now().UnixNano() < cached.expiresAt {
			return cached.settings, nil
		}
		loadCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if ctx != nil && ctx.Err() == nil {
			loadCtx = ctx
		}
		loaded, err := s.GetCodexAutoDegradationCheckSettings(loadCtx)
		if err != nil || loaded == nil {
			fallback := *DefaultCodexAutoDegradationCheckSettings()
			if prev, ok := s.codexAutoDegradationCheckCache.Load().(*cachedCodexAutoDegradationCheckSettings); ok && prev != nil {
				fallback = prev.settings
			}
			s.storeCodexAutoDegradationCheckCache(fallback, codexAutoDegradationCheckSettingsErrorTTL)
			return fallback, nil
		}
		s.storeCodexAutoDegradationCheckCache(*loaded, codexAutoDegradationCheckSettingsCacheTTL)
		return *loaded, nil
	})
	if res, ok := val.(CodexAutoDegradationCheckSettings); ok {
		return cloneCodexAutoDegradationCheckSettings(res)
	}
	return *DefaultCodexAutoDegradationCheckSettings()
}

func (s *SettingService) storeCodexAutoDegradationCheckCache(settings CodexAutoDegradationCheckSettings, ttl time.Duration) {
	if s == nil {
		return
	}
	s.codexAutoDegradationCheckCache.Store(&cachedCodexAutoDegradationCheckSettings{
		settings:  cloneCodexAutoDegradationCheckSettings(settings),
		expiresAt: time.Now().Add(ttl).UnixNano(),
	})
}

func (s *SettingService) InvalidateCodexAutoDegradationCheckCache() {
	if s == nil {
		return
	}
	s.codexAutoDegradationCheckSF.Forget("codex_auto_degradation_check")
	s.codexAutoDegradationCheckCache.Store((*cachedCodexAutoDegradationCheckSettings)(nil))
}

func cloneCodexAutoDegradationCheckSettings(in CodexAutoDegradationCheckSettings) CodexAutoDegradationCheckSettings {
	out := in
	if in.Models != nil {
		out.Models = append([]string(nil), in.Models...)
	}
	if in.ProbeModes != nil {
		out.ProbeModes = append([]string(nil), in.ProbeModes...)
	}
	return out
}

func normalizeCodexAutoDegradationCheckSettings(settings *CodexAutoDegradationCheckSettings) {
	defaults := DefaultCodexAutoDegradationCheckSettings()
	if settings.IntervalMinutes < 1 {
		settings.IntervalMinutes = defaults.IntervalMinutes
	}
	if settings.BlockMinutes < 1 {
		settings.BlockMinutes = defaults.BlockMinutes
	}
	if len(settings.Models) == 0 {
		settings.Models = defaults.Models
	}
	settings.ProbeModes = resolveEffectiveCodexProbeModes(settings.ProbeModes, settings.ProbeMode)
	settings.ProbeMode = settings.ProbeModes[0]
	if settings.PassiveThreshold < codexAutoDegradationCheckMinPassiveThreshold || settings.PassiveThreshold > codexAutoDegradationCheckMaxPassiveThreshold {
		settings.PassiveThreshold = defaults.PassiveThreshold
	}
}

func codexDegradationCircuitLeaseGrace(blockDuration time.Duration) time.Duration {
	if blockDuration <= codexAutoDegradationMinCircuitLeaseGrace {
		return codexAutoDegradationMinCircuitLeaseGrace
	}
	if blockDuration >= codexAutoDegradationMaxCircuitLeaseGrace {
		return codexAutoDegradationMaxCircuitLeaseGrace
	}
	return blockDuration
}

func codexDegradationRecoveryRetryInterval(interval time.Duration) time.Duration {
	if interval < time.Minute {
		return time.Minute
	}
	if interval > codexAutoDegradationMaxRecoveryRetryDelay {
		return codexAutoDegradationMaxRecoveryRetryDelay
	}
	return interval
}

// CodexAutoDegradationProbeResult 保留请求模型与该次探测的实际判定。
// 未获得预测时省略预测模型和概率，解析失败仍可保留实际已解析数量。
type CodexAutoDegradationProbeResult struct {
	Model              string   `json:"model"`
	Status             string   `json:"status"`
	PredictedModel     string   `json:"predicted_model,omitempty"`
	UpstreamModel      string   `json:"upstream_model,omitempty"`
	Probability        *float64 `json:"probability,omitempty"`
	Detector           string   `json:"detector,omitempty"`
	FingerprintVersion string   `json:"fingerprint_version,omitempty"`
	Decision           string   `json:"decision,omitempty"`
	UsedOutputs        int      `json:"used_outputs,omitempty"`
	ParsedCount        *int     `json:"parsed_count,omitempty"`
	Reason             string   `json:"reason,omitempty"`
}

// CodexAutoDegradationCheckState 是保存在 accounts.extra 中的每账号调度与熔断状态。
type CodexAutoDegradationCheckState struct {
	Status        string                            `json:"status"`
	CheckedAt     time.Time                         `json:"checked_at"`
	NextCheckAt   time.Time                         `json:"next_check_at"`
	BlockedUntil  *time.Time                        `json:"blocked_until,omitempty"`
	CircuitOpen   bool                              `json:"circuit_open,omitempty"`
	RecoveredAt   *time.Time                        `json:"recovered_at,omitempty"`
	ProbeMode     string                            `json:"probe_mode,omitempty"`
	ProbeModes    []string                          `json:"probe_modes,omitempty"`
	TriggerSource string                            `json:"trigger_source,omitempty"`
	Models        []string                          `json:"models"`
	Reason        string                            `json:"reason,omitempty"`
	ProbeResults  []CodexAutoDegradationProbeResult `json:"probe_results,omitempty"`
}

// decodeCodexAutoDegradationCheckState 兼容两种载体：DB 读回的 map（JSON）
// 与测试/内存路径直接写入的结构体指针；任何解析失败都视作“无状态”（首次运行）。
func decodeCodexAutoDegradationCheckState(extra map[string]any) *CodexAutoDegradationCheckState {
	if extra == nil {
		return nil
	}
	raw, ok := extra[CodexAutoDegradationCheckExtraKey]
	if !ok || raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case *CodexAutoDegradationCheckState:
		return typed
	case CodexAutoDegradationCheckState:
		return &typed
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var state CodexAutoDegradationCheckState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil
	}
	return &state
}

// codexAutoDegradationCheckReasonPayload 是写入 temp_unschedulable_reason 的
// 机器可读封锁原因。source 是本功能的识别标记；until_unix/error_message 与
// 既有 TempUnsched 展示链路（tempUnschedStateFromStoredReason）字段对齐。
type codexAutoDegradationCheckReasonPayload struct {
	Source        string                            `json:"source"`
	Status        string                            `json:"status"`
	CircuitOpen   bool                              `json:"circuit_open,omitempty"`
	RecheckAtUnix int64                             `json:"recheck_at_unix,omitempty"`
	Models        []string                          `json:"models"`
	ProbeResults  []CodexAutoDegradationProbeResult `json:"probe_results,omitempty"`
	UntilUnix     int64                             `json:"until_unix"`
	ErrorMessage  string                            `json:"error_message"`
}

func buildCodexAutoDegradationCheckReason(
	status string,
	models []string,
	until time.Time,
	recheckAt time.Time,
	circuitOpen bool,
	results []CodexAutoDegradationProbeResult,
) string {
	message := fmt.Sprintf("auto degradation check: %s", status)
	var details []string
	for _, result := range results {
		if result.Status != codexAutoDegradationStatusDegraded {
			continue
		}
		switch {
		case result.PredictedModel != "":
			detail := result.Model + " → " + result.PredictedModel
			if result.Probability != nil {
				detail += fmt.Sprintf(" (%.2f%%)", *result.Probability*100)
			} else if result.Decision != "" {
				detail += fmt.Sprintf(" [%s]", result.Decision)
			}
			details = append(details, detail)
		case result.Reason != "":
			details = append(details, result.Model+": "+result.Reason)
		}
	}
	if len(details) > 0 {
		message += ": " + strings.Join(details, "; ")
	}
	var recheckUnix int64
	if !recheckAt.IsZero() {
		recheckUnix = recheckAt.UTC().Unix()
	}
	payload := codexAutoDegradationCheckReasonPayload{
		Source:        CodexAutoDegradationCheckReasonSource,
		Status:        status,
		CircuitOpen:   circuitOpen,
		RecheckAtUnix: recheckUnix,
		Models:        models,
		ProbeResults:  results,
		UntilUnix:     until.UTC().Unix(),
		ErrorMessage:  message,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return BuildTempUnschedReasonPayload(CodexAutoDegradationCheckReasonSource, payload.ErrorMessage)
	}
	return string(raw)
}

func refreshCodexDegradationReasonLease(rawReason string, until time.Time, recheckAt time.Time) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(rawReason), &payload); err != nil || len(payload) == 0 {
		return BuildTempUnschedReasonPayload(CodexAutoDegradationCheckReasonSource, "degradation circuit breaker hold")
	}
	payload["until_unix"] = until.UTC().Unix()
	payload["circuit_open"] = true
	if !recheckAt.IsZero() {
		payload["recheck_at_unix"] = recheckAt.UTC().Unix()
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return rawReason
	}
	return string(encoded)
}

// IsCodexAutoDegradationCheckReason 报告一条 temp_unschedulable_reason 是否由主动降智检测写入。
func IsCodexAutoDegradationCheckReason(rawReason string) bool {
	payload, ok := parseTempUnschedReasonPayload(rawReason)
	return ok && payload.Source == CodexAutoDegradationCheckReasonSource
}

// IsCodexDegradationBlockReason 报告一条 temp_unschedulable_reason 是否由主动或被动降智检测写入。
func IsCodexDegradationBlockReason(rawReason string) bool {
	return IsCodexAutoDegradationCheckReason(rawReason) || IsCodexPassiveDegradationReason(rawReason)
}

// codexAutoDegradationProbe 以账号自身的上游凭据执行一发降智探测并给出判定。
// 抽成接口是为了让状态机测试不触网。
type codexAutoDegradationProbe interface {
	ProbeCodexAutoDegradation(ctx context.Context, accountID int64, model string) (CodexDiagnosticVerdict, error)
}

type codexAutoDegradationConfigurableProbe interface {
	ProbeCodexAutoDegradationWithOptions(
		ctx context.Context,
		accountID int64,
		model string,
		opts CodexAutoDegradationProbeOptions,
	) (CodexDiagnosticVerdict, error)
}

type codexAutoDegradationPassiveResetter interface {
	ResetCodexPassiveDegradationAccount(accountID int64)
}

// codexAutoDegradationGatewayProbe 是生产实现：支持轻量双信号探针、音频双信号探针及 Dubias 三份采样。
type codexAutoDegradationGatewayProbe struct {
	gateway *OpenAIGatewayService
	timeout time.Duration
}

func (p *codexAutoDegradationGatewayProbe) ProbeCodexAutoDegradation(ctx context.Context, accountID int64, model string) (CodexDiagnosticVerdict, error) {
	return p.ProbeCodexAutoDegradationWithOptions(ctx, accountID, model, CodexAutoDegradationProbeOptions{
		Mode:                   CodexDegradationProbeModeLightweight,
		RecoveryVerifyQuestion: true,
	})
}

func (p *codexAutoDegradationGatewayProbe) ProbeCodexAutoDegradationWithOptions(
	ctx context.Context,
	accountID int64,
	model string,
	opts CodexAutoDegradationProbeOptions,
) (CodexDiagnosticVerdict, error) {
	if p == nil || p.gateway == nil {
		return CodexDiagnosticVerdict{Status: codexAutoDegradationStatusFailed}, errors.New("codex degradation probe unavailable")
	}
	return p.gateway.RunCodexLightweightDegradationProbe(ctx, accountID, model, opts, p.timeout), nil
}

func (p *codexAutoDegradationGatewayProbe) ResetCodexPassiveDegradationAccount(accountID int64) {
	if p == nil || p.gateway == nil {
		return
	}
	p.gateway.ResetCodexPassiveDegradationAccount(accountID)
}

// CodexAutoDegradationCheckService 是“自动降智轮询 + 自动熔断自愈”后台运行器：
//   - 健康池巡检（Enabled=true）：轮询所有正常、可调度且未限流的 OpenAI oauth/setup-token 账号；
//   - 熔断池复检（AutoRecoverEnabled=true）：轮询已被降智熔断（主动或被动）的到期账号；
//   - degraded → 按 CircuitBreakerEnabled 执行熔断停调（开启自动重启时附加租约保护防止裸放行）；
//   - normal → 立即解除本功能（主动/被动）写入的熔断封锁，清零被动连续计数，自动重启恢复调度；
//   - failed/uncertain → 健康账号不误封；已熔断账号在锁存模式下顺延保护租约并快速重测，不漏流量。
type CodexAutoDegradationCheckService struct {
	accountRepo      AccountRepository
	settingService   *SettingService
	rateLimitService *RateLimitService
	probe            codexAutoDegradationProbe

	parentCtx    context.Context
	parentCancel context.CancelFunc
	wg           sync.WaitGroup
	mu           sync.Mutex
	started      bool
	stopped      bool
	cycleMu      sync.Mutex
	now          func() time.Time
	lockCache    LeaderLockCache
	db           *sql.DB
	instanceID   string
}

type codexAutoDegradationCheckDueAccountLister interface {
	ListDueCodexAutoDegradationCheckAccounts(ctx context.Context, now time.Time, limit int) ([]Account, error)
}

type codexAutoDegradationCheckPoolDueAccountLister interface {
	ListDueCodexAutoDegradationCheckAccountsByMode(ctx context.Context, now time.Time, limit int, includeHealthy, includeRecovery bool) ([]Account, error)
}

func NewCodexAutoDegradationCheckService(
	accountRepo AccountRepository,
	settingService *SettingService,
	rateLimitService *RateLimitService,
	probe codexAutoDegradationProbe,
) *CodexAutoDegradationCheckService {
	ctx, cancel := context.WithCancel(context.Background())
	return &CodexAutoDegradationCheckService{
		accountRepo:      accountRepo,
		settingService:   settingService,
		rateLimitService: rateLimitService,
		probe:            probe,
		parentCtx:        ctx,
		parentCancel:     cancel,
		now:              time.Now,
		instanceID:       uuid.NewString(),
	}
}

func (s *CodexAutoDegradationCheckService) SetLeaderLock(lockCache LeaderLockCache, db *sql.DB) {
	if s == nil {
		return
	}
	s.lockCache = lockCache
	s.db = db
}

// ProvideCodexAutoDegradationCheckService 构造并启动进程级周期运行器。
func ProvideCodexAutoDegradationCheckService(
	gateway *OpenAIGatewayService,
	accountRepo AccountRepository,
	settingService *SettingService,
	rateLimitService *RateLimitService,
	lockCache LeaderLockCache,
	db *sql.DB,
) *CodexAutoDegradationCheckService {
	probe := &codexAutoDegradationGatewayProbe{gateway: gateway, timeout: CodexDiagnosticRoundTimeout}
	svc := NewCodexAutoDegradationCheckService(accountRepo, settingService, rateLimitService, probe)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

func (s *CodexAutoDegradationCheckService) Start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.wg.Add(1)
	s.mu.Unlock()
	go s.runLoop()
}

func (s *CodexAutoDegradationCheckService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.parentCancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *CodexAutoDegradationCheckService) runLoop() {
	defer s.wg.Done()
	_ = s.RunDue(s.parentCtx)
	ticker := time.NewTicker(codexAutoDegradationCheckCycleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.parentCtx.Done():
			return
		case <-ticker.C:
			if err := s.RunDue(s.parentCtx); err != nil {
				logger.LegacyPrintf("service.codex_auto_degradation_check", "run_due_failed: err=%v", err)
			}
		}
	}
}

// RunDue 执行一轮到期账号检查（正常未限流巡检池 + 降智熔断恢复池）；
// 全程顺序执行，配合 cycleMu 保证同一账号任何时刻至多一发探测在飞。
func (s *CodexAutoDegradationCheckService) RunDue(ctx context.Context) error {
	if s == nil || s.accountRepo == nil {
		return nil
	}
	s.cycleMu.Lock()
	defer s.cycleMu.Unlock()

	settings, err := s.getSettings(ctx)
	if err != nil {
		return err
	}
	if !settings.Enabled && !settings.AutoRecoverEnabled {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, codexAutoDegradationCheckRunTimeout)
	defer cancel()
	runRelease, acquired, lockErr := s.tryAcquireLeaderLock(ctx, codexAutoDegradationCheckLeaderLockKey)
	if lockErr != nil {
		return fmt.Errorf("acquire codex auto degradation check leader lock: %w", lockErr)
	}
	if !acquired {
		return nil
	}
	defer runRelease()

	lockNow := s.currentTime()
	cadenceKey := codexAutoDegradationCheckLeaderLockKey + ":" + strconv.FormatInt(lockNow.Unix()/int64(codexAutoDegradationCheckCycleInterval/time.Second), 10)
	cadenceRelease, acquired, lockErr := s.tryAcquireLeaderLock(ctx, cadenceKey)
	if lockErr != nil {
		return fmt.Errorf("acquire codex auto degradation check cadence lock: %w", lockErr)
	}
	if !acquired {
		return nil
	}
	defer cadenceRelease()

	now := s.currentTime().UTC()
	accounts, err := s.listDueAccounts(ctx, now, settings.Enabled, settings.AutoRecoverEnabled)
	if err != nil {
		return fmt.Errorf("list due codex auto degradation check accounts: %w", err)
	}
	due := make([]Account, 0, len(accounts))
	for i := range accounts {
		account := accounts[i]
		eligible, isRecovery := codexAutoDegradationPollEligible(&account, now)
		if !eligible {
			continue
		}
		if isRecovery && !settings.AutoRecoverEnabled {
			continue
		}
		if !isRecovery && !settings.Enabled {
			continue
		}
		state := decodeCodexAutoDegradationCheckState(account.Extra)
		if state != nil && !state.NextCheckAt.IsZero() && now.Before(state.NextCheckAt) {
			continue
		}
		due = append(due, account)
	}
	sort.SliceStable(due, func(i, j int) bool {
		leftRecovery := hasActiveCodexDegradationBlock(&due[i], now)
		rightRecovery := hasActiveCodexDegradationBlock(&due[j], now)
		if leftRecovery != rightRecovery {
			return leftRecovery
		}
		left := decodeCodexAutoDegradationCheckState(due[i].Extra)
		right := decodeCodexAutoDegradationCheckState(due[j].Extra)
		leftUnset := left == nil || left.NextCheckAt.IsZero()
		rightUnset := right == nil || right.NextCheckAt.IsZero()
		if leftUnset && rightUnset {
			return due[i].ID < due[j].ID
		}
		if leftUnset {
			return true
		}
		if rightUnset {
			return false
		}
		return left.NextCheckAt.Before(right.NextCheckAt)
	})
	if len(due) > codexAutoDegradationCheckMaxPerRun {
		due = due[:codexAutoDegradationCheckMaxPerRun]
	}

	for i := range due {
		if ctx.Err() != nil {
			break
		}
		// 每处理一个账号前刷新一次配置缓存/设置：管理员在运行中途停用开关时立即停止后续探测。
		latestSettings, latestErr := s.getSettings(ctx)
		if latestErr == nil && latestSettings != nil {
			if !latestSettings.Enabled && !latestSettings.AutoRecoverEnabled {
				break
			}
			settings = latestSettings
		}
		if err := s.runAccountCheck(ctx, due[i].ID, settings); err != nil {
			logger.LegacyPrintf("service.codex_auto_degradation_check", "account_check_failed: account_id=%d err=%v", due[i].ID, err)
		}
	}
	return nil
}

// codexAutoDegradationCheckEligible 即诊断面板的基础账号口径：
// OpenAI 平台 + oauth/setup-token 类型 + 非影子账号。
func codexAutoDegradationCheckEligible(account *Account) bool {
	return account != nil && account.IsOpenAIOAuthLike() && !account.IsShadow()
}

func hasActiveCodexDegradationBlock(account *Account, now time.Time) bool {
	if account == nil || account.TempUnschedulableUntil == nil || !now.Before(*account.TempUnschedulableUntil) {
		return false
	}
	return IsCodexDegradationBlockReason(account.TempUnschedulableReason)
}

func isAccountRateLimitedOrOverloadedAt(account *Account, now time.Time) (bool, time.Time) {
	if account == nil {
		return false, time.Time{}
	}
	var until time.Time
	limited := false
	if account.RateLimitResetAt != nil && now.Before(*account.RateLimitResetAt) {
		limited = true
		until = account.RateLimitResetAt.UTC()
	}
	if account.OverloadUntil != nil && now.Before(*account.OverloadUntil) {
		limited = true
		if account.OverloadUntil.After(until) {
			until = account.OverloadUntil.UTC()
		}
	}
	return limited, until
}

// codexAutoDegradationPollEligible 判断账号是否属于本轮自动轮询候选，并区分
// “正常未限流健康池（isRecovery=false）”与“降智熔断待恢复池（isRecovery=true）”。
func codexAutoDegradationPollEligible(account *Account, now time.Time) (eligible bool, isRecovery bool) {
	if !codexAutoDegradationCheckEligible(account) || !account.IsActive() || !account.Schedulable {
		return false, false
	}
	if account.AutoPauseOnExpired && account.ExpiresAt != nil && !now.Before(*account.ExpiresAt) {
		return false, false
	}
	if account.SupportsQuotaLimits() && account.IsQuotaExceeded() {
		return false, false
	}
	if limited, _ := isAccountRateLimitedOrOverloadedAt(account, now); limited {
		return false, false
	}
	if account.TempUnschedulableUntil != nil && now.Before(*account.TempUnschedulableUntil) {
		if IsCodexDegradationBlockReason(account.TempUnschedulableReason) {
			return true, true
		}
		return false, false
	}
	return true, false
}

func (s *CodexAutoDegradationCheckService) listDueAccounts(
	ctx context.Context,
	now time.Time,
	includeHealthy bool,
	includeRecovery bool,
) ([]Account, error) {
	if poolLister, ok := s.accountRepo.(codexAutoDegradationCheckPoolDueAccountLister); ok {
		return poolLister.ListDueCodexAutoDegradationCheckAccountsByMode(
			ctx,
			now,
			codexAutoDegradationCheckMaxPerRun,
			includeHealthy,
			includeRecovery,
		)
	}
	lister, ok := s.accountRepo.(codexAutoDegradationCheckDueAccountLister)
	if !ok {
		return nil, errors.New("account repository does not list due codex auto degradation check accounts")
	}
	return lister.ListDueCodexAutoDegradationCheckAccounts(ctx, now, codexAutoDegradationCheckMaxPerRun)
}

func (s *CodexAutoDegradationCheckService) getSettings(ctx context.Context) (*CodexAutoDegradationCheckSettings, error) {
	if s.settingService == nil {
		return DefaultCodexAutoDegradationCheckSettings(), nil
	}
	return s.settingService.GetCodexAutoDegradationCheckSettings(ctx)
}

func (s *CodexAutoDegradationCheckService) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// runAccountCheck 对单个账号执行一次完整的“资格复核 → 探测 → 熔断/重启状态迁移”。
func (s *CodexAutoDegradationCheckService) runAccountCheck(ctx context.Context, accountID int64, settings *CodexAutoDegradationCheckSettings) error {
	if s == nil || s.accountRepo == nil || settings == nil {
		return nil
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	if account == nil || !codexAutoDegradationCheckEligible(account) || !account.IsActive() {
		return nil
	}
	now := s.currentTime().UTC()
	previous := decodeCodexAutoDegradationCheckState(account.Extra)
	if previous != nil && !previous.NextCheckAt.IsZero() && now.Before(previous.NextCheckAt) {
		return nil
	}

	models := append([]string(nil), settings.Models...)
	if len(models) == 0 {
		models = DefaultCodexAutoDegradationCheckSettings().Models
	}
	probeModes := resolveEffectiveCodexProbeModes(settings.ProbeModes, settings.ProbeMode)
	probeMode := probeModes[0]
	interval := time.Duration(settings.IntervalMinutes) * time.Minute
	if interval < time.Minute {
		interval = time.Minute
	}
	blockDuration := time.Duration(settings.BlockMinutes) * time.Minute
	if blockDuration < time.Minute {
		blockDuration = time.Minute
	}

	hasOwnBlock := hasActiveCodexDegradationBlock(account, now)
	shouldBlockOnDegraded := settings.CircuitBreakerEnabled || (hasOwnBlock && settings.AutoRecoverEnabled)
	circuitLatchActive := settings.AutoRecoverEnabled && (settings.CircuitBreakerEnabled || hasOwnBlock)

	// 二次限流/过载守卫：仅对未限流账号发探测；若账号正处于降智锁存熔断且碰上 429/529，
	// 推迟复检至限流结束并顺延熔断保护租约，防止限流刚结束时熔断租约已过期导致裸放行。
	if limited, limitUntil := isAccountRateLimitedOrOverloadedAt(account, now); limited {
		if hasOwnBlock && circuitLatchActive {
			recheckAt := limitUntil
			minRetry := now.Add(codexDegradationRecoveryRetryInterval(interval))
			if recheckAt.Before(minRetry) {
				recheckAt = minRetry
			}
			holdUntil := recheckAt.Add(codexDegradationCircuitLeaseGrace(blockDuration))
			effectiveUntil := holdUntil
			if account.TempUnschedulableUntil != nil && !account.TempUnschedulableUntil.Before(holdUntil) {
				effectiveUntil = account.TempUnschedulableUntil.UTC()
			} else {
				refreshedReason := refreshCodexDegradationReasonLease(account.TempUnschedulableReason, holdUntil, recheckAt)
				if err := s.accountRepo.SetTempUnschedulable(ctx, accountID, holdUntil, refreshedReason); err != nil {
					return fmt.Errorf("extend circuit breaker lease on rate limit: %w", err)
				}
			}
			deferredState := &CodexAutoDegradationCheckState{
				Status:        codexAutoDegradationStatusDegraded,
				CheckedAt:     now,
				NextCheckAt:   recheckAt,
				BlockedUntil:  &effectiveUntil,
				CircuitOpen:   true,
				ProbeMode:     probeMode,
				ProbeModes:    probeModes,
				TriggerSource: "rate_limit_deferred",
				Models:        models,
				Reason:        "rate_limited_deferred",
			}
			if previous != nil {
				deferredState.ProbeResults = previous.ProbeResults
			}
			return s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{CodexAutoDegradationCheckExtraKey: deferredState})
		}
		return nil
	}

	// 智能避让近期已被真实业务流量确认正常的健康账号，避免无意义消耗主动探测额度。
	if !hasOwnBlock && settings.PassiveEnabled {
		if passive := decodeCodexPassiveDegradationState(account.Extra); passive != nil &&
			passive.Status == codexAutoDegradationStatusNormal &&
			passive.ConsecutiveDegraded == 0 &&
			!passive.ObservedAt.IsZero() {
			passiveValidUntil := passive.ObservedAt.UTC().Add(interval)
			if now.Before(passiveValidUntil) {
				skippedState := &CodexAutoDegradationCheckState{
					Status:        codexAutoDegradationStatusNormal,
					CheckedAt:     passive.ObservedAt.UTC(),
					NextCheckAt:   passiveValidUntil,
					CircuitOpen:   false,
					ProbeMode:     probeMode,
					ProbeModes:    probeModes,
					TriggerSource: "passive_recent_normal",
					Models:        models,
					Reason:        "passive_recent_normal",
				}
				if previous != nil && len(previous.ProbeResults) > 0 {
					skippedState.ProbeResults = previous.ProbeResults
				}
				return s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{CodexAutoDegradationCheckExtraKey: skippedState})
			}
		}
	}

	needsRecovery := hasOwnBlock || (previous != nil && previous.Status == codexAutoDegradationStatusDegraded)
	status, reason, results := s.probeModelsWithOptions(ctx, accountID, models, CodexAutoDegradationProbeOptions{
		Mode:                   probeMode,
		Modes:                  probeModes,
		NeedsRecovery:          needsRecovery,
		RecoveryVerifyQuestion: settings.RecoveryVerifyQuestion,
	})

	state := &CodexAutoDegradationCheckState{
		Status:       status,
		CheckedAt:    now,
		ProbeMode:    probeMode,
		ProbeModes:   probeModes,
		Models:       models,
		Reason:       reason,
		ProbeResults: results,
	}
	if previous != nil {
		state.BlockedUntil = previous.BlockedUntil
		state.CircuitOpen = previous.CircuitOpen
	}

	extraUpdates := map[string]any{}

	switch status {
	case codexAutoDegradationStatusDegraded:
		recheckAt := now.Add(blockDuration)
		if shouldBlockOnDegraded {
			holdUntil := recheckAt
			latch := settings.AutoRecoverEnabled
			if latch {
				holdUntil = recheckAt.Add(codexDegradationCircuitLeaseGrace(blockDuration))
			}
			// SetTempUnschedulable 是单调只延长：已有更晚的封锁（例如 503 规则的长封锁）不会被缩短。
			blockReason := buildCodexAutoDegradationCheckReason(status, models, holdUntil, recheckAt, latch, results)
			if err := s.accountRepo.SetTempUnschedulable(ctx, accountID, holdUntil, blockReason); err != nil {
				return fmt.Errorf("set temp unschedulable: %w", err)
			}
			state.BlockedUntil = &holdUntil
			state.CircuitOpen = latch
			state.NextCheckAt = recheckAt
		} else {
			state.CircuitOpen = false
			state.NextCheckAt = now.Add(interval)
		}

	case codexAutoDegradationStatusFailed, codexAutoDegradationStatusUncertain:
		if hasOwnBlock && circuitLatchActive {
			// 锁存熔断：临时错误（429/5xx/超时）或证据不足绝不解封漏流量；
			// 若当前租约剩余时间不足以覆盖下次复检+保护余量，则顺延租约。
			recheckAt := now.Add(codexDegradationRecoveryRetryInterval(interval))
			holdUntil := recheckAt.Add(codexDegradationCircuitLeaseGrace(blockDuration))
			effectiveUntil := holdUntil
			if account.TempUnschedulableUntil != nil && !account.TempUnschedulableUntil.Before(holdUntil) {
				effectiveUntil = account.TempUnschedulableUntil.UTC()
			} else {
				refreshedReason := refreshCodexDegradationReasonLease(account.TempUnschedulableReason, holdUntil, recheckAt)
				if err := s.accountRepo.SetTempUnschedulable(ctx, accountID, holdUntil, refreshedReason); err != nil {
					return fmt.Errorf("extend circuit breaker lease on transient failure: %w", err)
				}
			}
			state.BlockedUntil = &effectiveUntil
			state.CircuitOpen = true
			state.NextCheckAt = recheckAt
		} else {
			state.NextCheckAt = now.Add(interval)
		}

	case codexAutoDegradationStatusNormal:
		state.NextCheckAt = now.Add(interval)
		state.CircuitOpen = false
		if account.TempUnschedulableUntil != nil && IsCodexDegradationBlockReason(account.TempUnschedulableReason) {
			if s.rateLimitService == nil {
				return errors.New("rate limit service unavailable for clearing auto degradation block")
			}
			// 通过 RateLimitService 清除 DB 与 Redis 临时停调缓存，保证调度器立即自动重启恢复该账号。
			if err := s.rateLimitService.ClearTempUnschedulable(ctx, accountID); err != nil {
				return fmt.Errorf("clear temp unschedulable: %w", err)
			}
			state.BlockedUntil = nil
			state.RecoveredAt = &now
		}
		if resetter, ok := s.probe.(codexAutoDegradationPassiveResetter); ok {
			resetter.ResetCodexPassiveDegradationAccount(accountID)
		}
		if passive := decodeCodexPassiveDegradationState(account.Extra); passive != nil &&
			(passive.Status == codexAutoDegradationStatusDegraded || passive.ConsecutiveDegraded > 0 || passive.BlockedUntil != nil) {
			passive.Status = codexAutoDegradationStatusNormal
			passive.ConsecutiveDegraded = 0
			passive.BlockedUntil = nil
			passive.ObservedAt = now
			passive.Reason = "active_probe_recovered"
			passive.Detail = "主动探针复测通过，已自动解除降智熔断并恢复调度"
			extraUpdates[CodexPassiveDegradationExtraKey] = passive
		}
	}

	extraUpdates[CodexAutoDegradationCheckExtraKey] = state
	return s.accountRepo.UpdateExtra(ctx, accountID, extraUpdates)
}

func (s *CodexAutoDegradationCheckService) probeModels(ctx context.Context, accountID int64, models []string) (string, string, []CodexAutoDegradationProbeResult) {
	return s.probeModelsWithOptions(ctx, accountID, models, CodexAutoDegradationProbeOptions{
		Mode:                   CodexDegradationProbeModeLightweight,
		RecoveryVerifyQuestion: true,
	})
}

// probeModelsWithOptions 顺序探测全部配置模型并合并判定：
// 任一 degraded → degraded；否则任一 failed → failed；否则任一 uncertain →
// uncertain；全 normal → normal。
func (s *CodexAutoDegradationCheckService) probeModelsWithOptions(
	ctx context.Context,
	accountID int64,
	models []string,
	opts CodexAutoDegradationProbeOptions,
) (string, string, []CodexAutoDegradationProbeResult) {
	results := make([]CodexAutoDegradationProbeResult, 0, len(models))
	var degraded []string
	var failures []string
	uncertain := false
	for _, model := range models {
		var verdict CodexDiagnosticVerdict
		switch {
		case ctx.Err() != nil:
			verdict = CodexDiagnosticVerdict{Status: codexAutoDegradationStatusFailed, Reason: probeFailureMessage(ctx.Err())}
		case s == nil || s.probe == nil:
			verdict = CodexDiagnosticVerdict{Status: codexAutoDegradationStatusFailed, Reason: "probe_unavailable"}
		default:
			var err error
			if configurable, ok := s.probe.(codexAutoDegradationConfigurableProbe); ok {
				verdict, err = configurable.ProbeCodexAutoDegradationWithOptions(ctx, accountID, model, opts)
			} else {
				verdict, err = s.probe.ProbeCodexAutoDegradation(ctx, accountID, model)
			}
			if err != nil {
				verdict = CodexDiagnosticVerdict{Status: codexAutoDegradationStatusFailed, Reason: probeFailureMessage(err)}
			}
		}
		result := CodexAutoDegradationProbeResult{
			Model:          model,
			Status:         verdict.Status,
			PredictedModel: verdict.PredictedModel,
			Reason:         verdict.Reason,
		}
		result.Probability = verdict.Probability
		result.Detector, result.FingerprintVersion = verdict.Detector, verdict.FingerprintVersion
		result.UpstreamModel = verdict.UpstreamModel
		result.Decision, result.UsedOutputs = verdict.Decision, verdict.UsedOutputs
		if verdict.PredictedModel != "" || verdict.ParsedCount > 0 {
			result.ParsedCount = &verdict.ParsedCount
		}
		if verdict.Reason == "model_not_supported" {
			result.Status = "skipped"
			results = append(results, result)
			continue
		}
		switch verdict.Status {
		case codexAutoDegradationStatusDegraded:
			degraded = append(degraded, model)
		case codexAutoDegradationStatusUncertain:
			uncertain = true
		case codexAutoDegradationStatusNormal:
		default:
			result.Status = codexAutoDegradationStatusFailed
			if result.Reason == "" {
				result.Reason = codexAutoDegradationStatusFailed
			}
			failures = append(failures, fmt.Sprintf("%s: %s", model, result.Reason))
		}
		results = append(results, result)
	}
	if len(degraded) > 0 {
		return codexAutoDegradationStatusDegraded, "degraded models: " + strings.Join(degraded, ","), results
	}
	if len(failures) > 0 {
		return codexAutoDegradationStatusFailed, strings.Join(failures, ";"), results
	}
	if uncertain {
		return codexAutoDegradationStatusUncertain, "", results
	}
	allSkipped := len(results) == 0
	if len(results) > 0 {
		allSkipped = true
		for _, result := range results {
			if result.Status != "skipped" {
				allSkipped = false
				break
			}
		}
	}
	if allSkipped {
		return codexAutoDegradationStatusUncertain, "no_supported_diagnostic_models", results
	}
	return codexAutoDegradationStatusNormal, "", results
}

func probeFailureMessage(err error) string {
	message := strings.TrimSpace(err.Error())
	if message == "" {
		return "probe_failed"
	}
	return message
}

func (s *CodexAutoDegradationCheckService) tryAcquireLeaderLock(ctx context.Context, key string) (func(), bool, error) {
	lockCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.lockCache != nil {
		acquired, err := s.lockCache.TryAcquireLeaderLock(lockCtx, key, s.instanceID, codexAutoDegradationCheckLeaderLockTTL)
		if err != nil {
			return nil, false, err
		}
		if !acquired {
			return nil, false, nil
		}
		return func() {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer releaseCancel()
			_ = s.lockCache.ReleaseLeaderLock(releaseCtx, key, s.instanceID)
		}, true, nil
	}
	if s.db != nil {
		return tryAcquireDBAdvisoryLockWithError(lockCtx, s.db, hashAdvisoryLockID(key))
	}
	return func() {}, true, nil
}
