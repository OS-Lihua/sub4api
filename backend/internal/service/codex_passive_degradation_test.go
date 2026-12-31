package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestClassifyCodexPassiveModel(t *testing.T) {
	require.Equal(t, CodexPassiveModelAstra, ClassifyCodexPassiveModel("gpt-6.3-astra"))
	require.Equal(t, CodexPassiveModelAstra, ClassifyCodexPassiveModel("openai/gpt-6.2-astra-fast"))
	// gpt-6-astra shares native top_p=0.98 with gpt-6.1-sol and must follow Sol header-based rules.
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6-astra"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6-astra:high"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("openai/gpt-6-astra-fast"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6-astra-xhigh"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6-astra-2026-09-30"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6.1-sol"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6.2-sol"))
	require.Equal(t, CodexPassiveModelSol, ClassifyCodexPassiveModel("gpt-6-sol"))

	for _, model := range []string{
		"",
		"gpt-6-luna",
		"gpt-5.6-luna",
		"openai/gpt-6-luna",
		"gpt-image-1.5",
		"gpt-image-2.6-sunburst",
		"gpt-6-astra-mini",
		"gpt-6.3-astra-mini",
		"gpt-5.4",
		"gpt-5.3-codex",
		"gpt-5.3-codex-spark",
		"o3-mini",
		"solver-v1",
		"claude-opus-4-6",
	} {
		require.Equal(t, CodexPassiveModelNotApplicable, ClassifyCodexPassiveModel(model), "model %q must be NotApplicable", model)
	}
}

func TestEvaluateCodexPassiveDegradation_AstraHTTP(t *testing.T) {
	t.Run("normal with safety-buffering header and top_p 1.0", func(t *testing.T) {
		hdrs := http.Header{
			"X-Codex-Safety-Buffering-Enabled":      []string{"true"},
			"X-Codex-Safety-Buffering-Faster-Model": []string{"gpt-6-luna"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", hdrs, CodexPassiveTransportHTTP, float64Ptr(1.0), false)
		require.NotNil(t, obs)
		require.False(t, obs.Degraded)
		require.Equal(t, "safety_buffering_enabled", obs.Reason)
		require.Equal(t, "gpt-6-luna", obs.SafetyBufferingFasterModel)
		require.NotNil(t, obs.ObservedTopP)
		require.InDelta(t, 1.0, *obs.ObservedTopP, 0.0001)
	})

	t.Run("degraded dual signal: header absent and top_p 0.98", func(t *testing.T) {
		hdrs := http.Header{
			"X-Request-Id": []string{"req_upstream_1"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", hdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obs)
		require.True(t, obs.Degraded)
		require.Equal(t, "safety_buffering_absent_and_top_p_098", obs.Reason)
		require.Nil(t, obs.SafetyBufferingEnabled)
		require.NotNil(t, obs.ObservedTopP)
		require.InDelta(t, 0.98, *obs.ObservedTopP, 0.0001)
	})

	t.Run("degraded explicit safety-buffering false", func(t *testing.T) {
		hdrs := http.Header{
			"X-Codex-Safety-Buffering-Enabled": []string{"false"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", hdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obs)
		require.True(t, obs.Degraded)
		require.Equal(t, "safety_buffering_false", obs.Reason)
	})

	t.Run("conservative veto when header absent but top_p is 1.0", func(t *testing.T) {
		hdrs := http.Header{
			"X-Request-Id": []string{"req_upstream_2"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", hdrs, CodexPassiveTransportHTTP, float64Ptr(1.0), false)
		require.Nil(t, obs, "header absent with top_p=1.0 must stay conservative")
	})

	t.Run("explicit request top_p=0.98 does not trigger top_p-only false positive", func(t *testing.T) {
		obs := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", http.Header{}, CodexPassiveTransportHTTP, float64Ptr(0.98), true)
		require.Nil(t, obs)
	})
}

func TestEvaluateCodexPassiveDegradation_SolHTTPAndWS(t *testing.T) {
	t.Run("healthy gpt-6.1-sol with native top_p=0.98 and safety header is normal", func(t *testing.T) {
		hdrs := http.Header{
			"X-Codex-Safety-Buffering-Enabled":      []string{"true"},
			"X-Codex-Safety-Buffering-Faster-Model": []string{"gpt-6-luna"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.1-sol", "gpt-6.1-sol", hdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obs)
		require.False(t, obs.Degraded)
		require.Equal(t, "safety_buffering_enabled", obs.Reason)
	})

	t.Run("degraded sol when safety header absent on HTTP response", func(t *testing.T) {
		hdrs := http.Header{
			"X-Codex-Turn-State": []string{"ts_1"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.1-sol", "gpt-6.1-sol", hdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obs)
		require.True(t, obs.Degraded)
		require.Equal(t, "safety_buffering_absent", obs.Reason)
	})

	t.Run("conservative veto on sol when safety header absent but top_p=1.0", func(t *testing.T) {
		hdrs := http.Header{
			"X-Request-Id": []string{"req_sol_1"},
		}
		obs := EvaluateCodexPassiveDegradation("gpt-6.2-sol", "gpt-6.2-sol", hdrs, CodexPassiveTransportHTTP, float64Ptr(1.0), false)
		require.Nil(t, obs)
	})

	t.Run("WS sol and gpt-6-astra with native top_p=0.98 are always inconclusive", func(t *testing.T) {
		require.Nil(t, EvaluateCodexPassiveDegradation("gpt-6.1-sol", "gpt-6.1-sol", nil, CodexPassiveTransportWS, float64Ptr(0.98), false))
		require.Nil(t, EvaluateCodexPassiveDegradation("gpt-6-astra", "gpt-6-astra", nil, CodexPassiveTransportWS, float64Ptr(0.98), false))
	})

	t.Run("HTTP gpt-6-astra checks safety-buffering header instead of native top_p=0.98", func(t *testing.T) {
		healthyHdrs := http.Header{
			"X-Codex-Safety-Buffering-Enabled": []string{"true"},
		}
		obsHealthy := EvaluateCodexPassiveDegradation("gpt-6-astra", "gpt-6-astra", healthyHdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obsHealthy)
		require.False(t, obsHealthy.Degraded)
		require.Equal(t, "safety_buffering_enabled", obsHealthy.Reason)

		degradedHdrs := http.Header{
			"X-Request-Id": []string{"req_g6_astra_deg"},
		}
		obsDegraded := EvaluateCodexPassiveDegradation("gpt-6-astra", "gpt-6-astra", degradedHdrs, CodexPassiveTransportHTTP, float64Ptr(0.98), false)
		require.NotNil(t, obsDegraded)
		require.True(t, obsDegraded.Degraded)
		require.Equal(t, "safety_buffering_absent", obsDegraded.Reason)
	})
}

func TestEvaluateCodexPassiveDegradation_AstraWS(t *testing.T) {
	obsDeg := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", nil, CodexPassiveTransportWS, float64Ptr(0.98), false)
	require.NotNil(t, obsDeg)
	require.True(t, obsDeg.Degraded)
	require.Equal(t, "top_p_098", obsDeg.Reason)
	require.Equal(t, "ws", obsDeg.Transport)

	obsNorm := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", nil, CodexPassiveTransportWS, float64Ptr(1.0), false)
	require.NotNil(t, obsNorm)
	require.False(t, obsNorm.Degraded)
	require.Equal(t, "top_p_1_0", obsNorm.Reason)

	obsExplicit := EvaluateCodexPassiveDegradation("gpt-6.3-astra", "gpt-6.3-astra", nil, CodexPassiveTransportWS, float64Ptr(0.98), true)
	require.Nil(t, obsExplicit)
}

func TestUpstreamResponseModelObserverTopP(t *testing.T) {
	obs := &upstreamResponseModelObserver{}
	// Delta events do not populate top_p
	obs.ObserveOpenAI([]byte(`{"type":"response.output_text.delta","delta":"top_p: 0.98"}`), "response.output_text.delta")
	_, ok := obs.TopP()
	require.False(t, ok)

	// response.created captures response.top_p
	obs.ObserveOpenAI([]byte(`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":0.98}}`), "response.created")
	tp, ok := obs.TopP()
	require.True(t, ok)
	require.InDelta(t, 0.98, tp, 0.0001)
	require.Equal(t, "gpt-6.3-astra", obs.Model())

	// Non-streaming JSON captures top-level top_p
	nonStreamObs := &upstreamResponseModelObserver{}
	nonStreamObs.ObserveOpenAI([]byte(`{"id":"resp_1","model":"gpt-6.3-astra","top_p":1.0}`), "")
	tp2, ok := nonStreamObs.TopP()
	require.True(t, ok)
	require.InDelta(t, 1.0, tp2, 0.0001)

	require.True(t, RequestBodySpecifiedTopP([]byte(`{"model":"gpt-6.3-astra","top_p":0.98}`)))
	require.False(t, RequestBodySpecifiedTopP([]byte(`{"model":"gpt-6.3-astra","top_p":null}`)))
	require.False(t, RequestBodySpecifiedTopP([]byte(`{"model":"gpt-6.3-astra"}`)))
}

func TestCodexPassiveDegradationTrackerStreakBlockAndRecovery(t *testing.T) {
	baseTime := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	now := baseTime
	tracker := newCodexPassiveDegradationTracker()
	tracker.now = func() time.Time { return now }

	account := &Account{
		ID:       42,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
	}
	settings := CodexAutoDegradationCheckSettings{
		Enabled:                false,
		IntervalMinutes:        10,
		BlockMinutes:           30,
		Models:                 []string{"gpt-6.1-sol"},
		ProbeMode:              CodexDegradationProbeModeLightweight,
		CircuitBreakerEnabled:  true,
		AutoRecoverEnabled:     false,
		RecoveryVerifyQuestion: true,
		PassiveEnabled:         true,
		PassiveThreshold:       3,
		PassiveBlockEnabled:    true,
	}

	degObs := EvaluateCodexPassiveDegradation(
		"gpt-6.3-astra",
		"gpt-6.3-astra",
		http.Header{"X-Request-Id": []string{"req_1"}},
		CodexPassiveTransportHTTP,
		float64Ptr(0.98),
		false,
	)
	require.NotNil(t, degObs)

	// 1st degraded signal: persisted, not blocked yet
	tr1 := tracker.record(account, degObs, settings)
	require.True(t, tr1.shouldPersist)
	require.False(t, tr1.shouldBlock)
	require.Equal(t, 1, tr1.state.ConsecutiveDegraded)
	require.Equal(t, "degraded", tr1.state.Status)

	// 2nd degraded signal: persisted, still below threshold
	now = now.Add(5 * time.Second)
	tr2 := tracker.record(account, degObs, settings)
	require.True(t, tr2.shouldPersist)
	require.False(t, tr2.shouldBlock)
	require.Equal(t, 2, tr2.state.ConsecutiveDegraded)

	// 3rd degraded signal: reaches threshold -> triggers 30m temp-unschedulable
	now = now.Add(5 * time.Second)
	tr3 := tracker.record(account, degObs, settings)
	require.True(t, tr3.shouldPersist)
	require.True(t, tr3.shouldBlock)
	require.Equal(t, 3, tr3.state.ConsecutiveDegraded)
	require.Equal(t, now.Add(30*time.Minute), tr3.blockUntil)
	require.True(t, IsCodexPassiveDegradationReason(tr3.blockReason))

	// 4th degraded signal while already blocked: does not spam SetTempUnschedulable
	now = now.Add(5 * time.Second)
	tr4 := tracker.record(account, degObs, settings)
	require.True(t, tr4.shouldPersist)
	require.False(t, tr4.shouldBlock)
	require.Equal(t, 4, tr4.state.ConsecutiveDegraded)

	// Normal observation resets streak and signals unblock when account holds passive block
	account.TempUnschedulableUntil = &tr3.blockUntil
	account.TempUnschedulableReason = tr3.blockReason
	normObs := EvaluateCodexPassiveDegradation(
		"gpt-6.3-astra",
		"gpt-6.3-astra",
		http.Header{"X-Codex-Safety-Buffering-Enabled": []string{"true"}},
		CodexPassiveTransportHTTP,
		float64Ptr(1.0),
		false,
	)
	require.NotNil(t, normObs)

	now = now.Add(5 * time.Second)
	trNorm := tracker.record(account, normObs, settings)
	require.True(t, trNorm.shouldPersist)
	require.True(t, trNorm.shouldUnblock)
	require.Equal(t, 0, trNorm.state.ConsecutiveDegraded)
	require.Equal(t, "normal", trNorm.state.Status)
	require.Nil(t, trNorm.state.BlockedUntil)

	// Subsequent healthy observation within 30s is throttled from DB persistence
	account.TempUnschedulableUntil = nil
	account.TempUnschedulableReason = ""
	now = now.Add(5 * time.Second)
	trThrottled := tracker.record(account, normObs, settings)
	require.False(t, trThrottled.shouldPersist)
	require.False(t, trThrottled.shouldBlock)
	require.False(t, trThrottled.shouldUnblock)

	// After 30s healthy observation persists again
	now = now.Add(31 * time.Second)
	trAfterTTL := tracker.record(account, normObs, settings)
	require.True(t, trAfterTTL.shouldPersist)
}

func TestOpenAIGatewayObserveCodexPassiveDegradation_Integration(t *testing.T) {
	account := Account{
		ID:       77,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
	}
	repo := newCodexDegradationRepoStub(&account)
	settingRepo := &upstreamBillingProbeSettingRepo{
		values: map[string]string{
			SettingKeyCodexAutoDegradationCheck: `{"enabled":false,"interval_minutes":10,"block_minutes":30,"models":["gpt-6.1-sol"],"passive_enabled":true,"passive_threshold":2,"passive_block_enabled":true}`,
		},
	}
	settingSvc := NewSettingService(settingRepo, &config.Config{})
	gw := &OpenAIGatewayService{
		accountRepo:    repo,
		settingService: settingSvc,
	}

	obs := &upstreamResponseModelObserver{}
	obs.ObserveOpenAI([]byte(`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":0.98}}`), "response.created")
	hdrs := http.Header{"X-Request-Id": []string{"req_integ_1"}}

	// 1st degraded turn: records streak 1/2, no block
	gw.observeCodexPassiveDegradation(context.Background(), &account, "gpt-6.3-astra", obs, hdrs, CodexPassiveTransportHTTP, false)
	require.Eventually(t, func() bool {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		st := decodeCodexPassiveDegradationState(repo.accounts[77].Extra)
		return st != nil && st.ConsecutiveDegraded == 1 && st.Status == "degraded"
	}, 2*time.Second, 10*time.Millisecond)
	require.Empty(t, repo.setCalls)

	// 2nd degraded turn: hits threshold 2/2 -> sets temp unschedulable
	gw.observeCodexPassiveDegradation(context.Background(), &account, "gpt-6.3-astra", obs, hdrs, CodexPassiveTransportHTTP, false)
	require.Eventually(t, func() bool {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		return len(repo.setCalls) == 1
	}, 2*time.Second, 10*time.Millisecond)

	repo.mu.Lock()
	call := repo.setCalls[0]
	st := decodeCodexPassiveDegradationState(repo.accounts[77].Extra)
	autoSt := decodeCodexAutoDegradationCheckState(repo.accounts[77].Extra)
	repo.mu.Unlock()
	require.Equal(t, int64(77), call.accountID)
	require.True(t, IsCodexPassiveDegradationReason(call.reason))
	require.True(t, gw.isOpenAIAccountRuntimeBlocked(&account), "passive block must also engage immediate in-memory scheduling block")
	require.NotNil(t, st)
	require.Equal(t, 2, st.ConsecutiveDegraded)
	require.Equal(t, "safety_buffering_absent_and_top_p_098", st.Reason)
	require.NotNil(t, autoSt, "passive block must also seed next_check_at for active recovery")
	require.Equal(t, "degraded", autoSt.Status)
	require.False(t, autoSt.NextCheckAt.IsZero())

	// Manual recovery via ClearAccountSchedulingBlock clears both runtime block and passive streak
	gw.ClearAccountSchedulingBlock(account.ID)
	require.False(t, gw.isOpenAIAccountRuntimeBlocked(&account))
	repo.mu.Lock()
	repo.accounts[77].TempUnschedulableUntil = nil
	repo.accounts[77].TempUnschedulableReason = ""
	repo.mu.Unlock()
	account.TempUnschedulableUntil = nil
	account.TempUnschedulableReason = ""
	account.Extra = nil

	gw.observeCodexPassiveDegradation(context.Background(), &account, "gpt-6.3-astra", obs, hdrs, CodexPassiveTransportHTTP, false)
	require.Eventually(t, func() bool {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		afterClear := decodeCodexPassiveDegradationState(repo.accounts[77].Extra)
		return afterClear != nil && afterClear.ConsecutiveDegraded == 1
	}, 2*time.Second, 10*time.Millisecond)
	repo.mu.Lock()
	require.Len(t, repo.setCalls, 1, "first post-recovery hit must not immediately re-block")
	repo.mu.Unlock()
}

func TestCodexPassiveDegradationTrackerCircuitLatchAndExternalReset(t *testing.T) {
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := baseTime
	tracker := newCodexPassiveDegradationTracker()
	tracker.now = func() time.Time { return now }

	account := &Account{
		ID:          88,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
	}
	settings := CodexAutoDegradationCheckSettings{
		Enabled:                false,
		IntervalMinutes:        10,
		BlockMinutes:           30,
		Models:                 []string{"gpt-6.3-astra"},
		ProbeMode:              CodexDegradationProbeModeLightweight,
		CircuitBreakerEnabled:  true,
		AutoRecoverEnabled:     true,
		RecoveryVerifyQuestion: true,
		PassiveEnabled:         true,
		PassiveThreshold:       2,
		PassiveBlockEnabled:    true,
	}

	degObs := EvaluateCodexPassiveDegradation(
		"gpt-6.3-astra",
		"gpt-6.3-astra",
		http.Header{"X-Request-Id": []string{"req_cb_1"}},
		CodexPassiveTransportHTTP,
		float64Ptr(0.98),
		false,
	)
	require.NotNil(t, degObs)

	_ = tracker.record(account, degObs, settings)
	tr2 := tracker.record(account, degObs, settings)
	require.True(t, tr2.shouldBlock)
	require.True(t, tr2.circuitOpen)
	require.Equal(t, baseTime.Add(30*time.Minute), tr2.recheckAt)
	require.Equal(t, baseTime.Add(45*time.Minute), tr2.blockUntil, "circuit latch adds 15m protection grace beyond recheckAt")

	// While circuit latch is active, an in-flight passive normal resets streak but leaves recovery to active probe
	account.TempUnschedulableUntil = &tr2.blockUntil
	account.TempUnschedulableReason = tr2.blockReason
	normObs := EvaluateCodexPassiveDegradation(
		"gpt-6.3-astra",
		"gpt-6.3-astra",
		http.Header{"X-Codex-Safety-Buffering-Enabled": []string{"true"}},
		CodexPassiveTransportHTTP,
		float64Ptr(1.0),
		false,
	)
	trInFlightNorm := tracker.record(account, normObs, settings)
	require.False(t, trInFlightNorm.shouldUnblock, "active recovery probe must certify recovery when AutoRecoverEnabled is true")
	require.Equal(t, 0, trInFlightNorm.state.ConsecutiveDegraded)

	// Re-trip, observe persisted block on snapshot, then simulate external clear (admin manual recover)
	account.TempUnschedulableUntil = nil
	account.TempUnschedulableReason = ""
	_ = tracker.record(account, degObs, settings)
	trRetrip := tracker.record(account, degObs, settings)
	require.True(t, trRetrip.shouldBlock)
	account.TempUnschedulableUntil = &trRetrip.blockUntil
	account.TempUnschedulableReason = trRetrip.blockReason
	_ = tracker.record(account, degObs, settings) // snapshot confirms persisted block

	account.TempUnschedulableUntil = nil
	account.TempUnschedulableReason = ""
	trAfterManualClear := tracker.record(account, degObs, settings)
	require.Equal(t, 1, trAfterManualClear.state.ConsecutiveDegraded, "external unblock must reset stale streak before counting new hit")
	require.False(t, trAfterManualClear.shouldBlock)

	// Non-nested independence: disabling active CircuitBreakerEnabled must NOT disable passive_block_enabled
	settingsPassiveOnly := settings
	settingsPassiveOnly.CircuitBreakerEnabled = false
	settingsPassiveOnly.PassiveBlockEnabled = true
	trPassiveIndependent := tracker.record(account, degObs, settingsPassiveOnly)
	require.True(t, trPassiveIndependent.shouldBlock, "passive_block_enabled must work independently when active circuit_breaker_enabled is off")
	require.True(t, trPassiveIndependent.circuitOpen)
}

func TestCodexPassiveDegradationTrackerNaturalExpiryAndCrossPodUnblockReset(t *testing.T) {
	baseTime := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := baseTime
	tracker := newCodexPassiveDegradationTracker()
	tracker.now = func() time.Time { return now }

	settings := CodexAutoDegradationCheckSettings{
		BlockMinutes:          30,
		CircuitBreakerEnabled: true,
		AutoRecoverEnabled:    false,
		PassiveEnabled:        true,
		PassiveThreshold:      3,
		PassiveBlockEnabled:   true,
	}
	degObs := EvaluateCodexPassiveDegradation(
		"gpt-6.3-astra",
		"gpt-6.3-astra",
		nil,
		CodexPassiveTransportWS,
		float64Ptr(0.98),
		false,
	)
	require.NotNil(t, degObs)

	t.Run("natural 30m cooldown expiry with non-nil expired DB timestamp resets streak to 1/3", func(t *testing.T) {
		account := &Account{
			ID:          95,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
		}
		_ = tracker.record(account, degObs, settings)
		_ = tracker.record(account, degObs, settings)
		tr3 := tracker.record(account, degObs, settings)
		require.True(t, tr3.shouldBlock)
		require.Equal(t, 3, tr3.state.ConsecutiveDegraded)

		// DB persists TempUnschedulableUntil, and no request hits the account until cooldown expires.
		account.TempUnschedulableUntil = &tr3.blockUntil
		account.TempUnschedulableReason = tr3.blockReason

		now = tr3.blockUntil.Add(10 * time.Second)
		trPostExpiry1 := tracker.record(account, degObs, settings)
		require.Equal(t, 1, trPostExpiry1.state.ConsecutiveDegraded, "expired block must not accumulate into 4/3..20/3")
		require.False(t, trPostExpiry1.shouldBlock, "first post-expiry turn must start a fresh threshold window")

		trPostExpiry2 := tracker.record(account, degObs, settings)
		require.Equal(t, 2, trPostExpiry2.state.ConsecutiveDegraded)
		require.False(t, trPostExpiry2.shouldBlock)

		trPostExpiry3 := tracker.record(account, degObs, settings)
		require.Equal(t, 3, trPostExpiry3.state.ConsecutiveDegraded)
		require.True(t, trPostExpiry3.shouldBlock)
	})

	t.Run("external manual unblock without intermediate turn resets via updated account snapshot", func(t *testing.T) {
		now = baseTime
		account := &Account{
			ID:          102,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
		}
		_ = tracker.record(account, degObs, settings)
		_ = tracker.record(account, degObs, settings)
		tr3 := tracker.record(account, degObs, settings)
		require.True(t, tr3.shouldBlock)

		// No turn ran while blocked (sawPersistedBlock remains false).
		// 40s later admin manually recovers the account on another pod / DB.
		now = baseTime.Add(40 * time.Second)
		account.TempUnschedulableUntil = nil
		account.TempUnschedulableReason = ""
		account.UpdatedAt = now
		account.Extra = map[string]any{
			CodexPassiveDegradationExtraKey: CodexPassiveDegradationState{
				Status:              codexAutoDegradationStatusNormal,
				ConsecutiveDegraded: 0,
				ObservedAt:          now,
			},
		}

		trAfterRecover := tracker.record(account, degObs, settings)
		require.Equal(t, 1, trAfterRecover.state.ConsecutiveDegraded)
		require.False(t, trAfterRecover.shouldBlock)
	})

	t.Run("fresh tracker entry ignores stale BlockedUntil from Extra when DB block is inactive", func(t *testing.T) {
		now = baseTime.Add(time.Hour)
		pastUntil := baseTime.Add(30 * time.Minute)
		account := &Account{
			ID:          105,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				CodexPassiveDegradationExtraKey: CodexPassiveDegradationState{
					Status:              codexAutoDegradationStatusDegraded,
					ConsecutiveDegraded: 20,
					Threshold:           3,
					BlockedUntil:        &pastUntil,
				},
			},
		}
		tr := tracker.record(account, degObs, settings)
		require.Equal(t, 1, tr.state.ConsecutiveDegraded)
		require.False(t, tr.shouldBlock)
	})
}

func TestCodexPassiveDegradationSignalExpirySelfHealingAndManualRecover(t *testing.T) {
	baseTime := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)
	now := baseTime

	t.Run("idle warning streak expires after block_minutes instead of accumulating forever", func(t *testing.T) {
		tracker := newCodexPassiveDegradationTracker()
		tracker.now = func() time.Time { return now }

		account := &Account{
			ID:          201,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
		}
		settings := *DefaultCodexAutoDegradationCheckSettings()
		settings.PassiveBlockEnabled = false // observe-only mode (no block)
		settings.BlockMinutes = 30

		degObs := EvaluateCodexPassiveDegradation(
			"gpt-6.3-astra",
			"gpt-6.3-astra",
			http.Header{"X-Request-Id": []string{"req_ttl_1"}},
			CodexPassiveTransportHTTP,
			float64Ptr(0.98),
			false,
		)
		require.NotNil(t, degObs)

		tr1 := tracker.record(account, degObs, settings)
		require.Equal(t, 1, tr1.state.ConsecutiveDegraded)
		require.NotNil(t, tr1.state.ExpiresAt)
		require.Equal(t, baseTime.Add(30*time.Minute), *tr1.state.ExpiresAt)

		now = baseTime.Add(5 * time.Minute)
		tr2 := tracker.record(account, degObs, settings)
		require.Equal(t, 2, tr2.state.ConsecutiveDegraded)

		// 31 minutes without any new hit -> expired, resets to 1 on next hit instead of reaching 3+
		now = now.Add(31 * time.Minute)
		trAfterExpiry := tracker.record(account, degObs, settings)
		require.Equal(t, 1, trAfterExpiry.state.ConsecutiveDegraded)
	})

	t.Run("inconclusive WS gpt-6-astra turn self-heals stale 208/3 DB streak", func(t *testing.T) {
		staleAccount := Account{
			ID:          208,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				CodexPassiveDegradationExtraKey: CodexPassiveDegradationState{
					Status:              codexAutoDegradationStatusDegraded,
					ConsecutiveDegraded: 208,
					Threshold:           3,
					ObservedAt:          baseTime.Add(-2 * time.Hour),
					Model:               "gpt-6-astra",
					Transport:           "ws",
				},
			},
		}
		repo := newCodexDegradationRepoStub(&staleAccount)
		gw := &OpenAIGatewayService{accountRepo: repo}
		gw.getCodexPassiveDegradationTracker().now = func() time.Time { return baseTime }

		obs := &upstreamResponseModelObserver{}
		obs.ObserveOpenAI([]byte(`{"type":"response.created","response":{"model":"gpt-6-astra","top_p":0.98}}`), "response.created")
		gw.observeCodexPassiveDegradation(context.Background(), &staleAccount, "gpt-6-astra", obs, nil, CodexPassiveTransportWS, false)

		require.Eventually(t, func() bool {
			repo.mu.Lock()
			defer repo.mu.Unlock()
			st := decodeCodexPassiveDegradationState(repo.accounts[208].Extra)
			return st != nil && st.Status == codexAutoDegradationStatusNormal && st.ConsecutiveDegraded == 0
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("RecoverAccountAfterSuccessfulTest clears passive degradation extra even without TempUnschedulable", func(t *testing.T) {
		acc := &Account{
			ID:          209,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				CodexPassiveDegradationExtraKey: CodexPassiveDegradationState{
					Status:              codexAutoDegradationStatusDegraded,
					ConsecutiveDegraded: 208,
					Threshold:           3,
					ObservedAt:          baseTime,
				},
			},
		}
		repo := newCodexDegradationRepoStub(acc)
		blocker := &runtimeBlockRecorder{}
		rlSvc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		rlSvc.SetAccountRuntimeBlocker(blocker)

		_, err := rlSvc.RecoverAccountAfterSuccessfulTest(context.Background(), 209)
		require.NoError(t, err)

		repo.mu.Lock()
		st := decodeCodexPassiveDegradationState(repo.accounts[209].Extra)
		repo.mu.Unlock()
		require.NotNil(t, st)
		require.Equal(t, "normal", st.Status)
		require.Equal(t, 0, st.ConsecutiveDegraded)
		require.Equal(t, []int64{209}, blocker.clearedIDs)
	})
}
