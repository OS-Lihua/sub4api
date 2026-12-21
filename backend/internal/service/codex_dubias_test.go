package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/stretchr/testify/require"
)

type dubiasScorerStub struct {
	analysis *lmfpd.Analysis
	err      error
	calls    int
	outputs  []lmfpd.Output
}

func (s *dubiasScorerStub) Analyze(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
	s.calls++
	s.outputs = outputs
	return s.analysis, s.err
}
func (*dubiasScorerStub) BuiltAt() string  { return "build-1" }
func dubiasProbability(p float64) *float64 { return &p }
func dubiasScored(model string) *lmfpd.Analysis {
	return &lmfpd.Analysis{Decision: "scored", Prediction: model, Probability: dubiasProbability(.99), ProbabilityStatus: "reference_calibrated", UsedOutputs: 3,
		Diagnostics: []lmfpd.Diagnostic{{ParsedNumbers: 300}, {ParsedNumbers: 310}, {ParsedNumbers: 320}}}
}
func TestEvaluateCodexDubiasVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name           string
		change         func(*lmfpd.Analysis)
		status, reason string
	}{
		{"match", func(*lmfpd.Analysis) {}, "normal", ""},
		{"mismatch", func(a *lmfpd.Analysis) { a.Prediction = "gpt-5.4" }, "degraded", "fingerprint_mismatch"},
		{"low confidence", func(a *lmfpd.Analysis) { a.Prediction = "gpt-5.4"; a.Probability = dubiasProbability(.89) }, "uncertain", "low_confidence"},
		{"uncalibrated", func(a *lmfpd.Analysis) { a.ProbabilityStatus = "unavailable" }, "uncertain", "low_confidence"},
		{"no probability", func(a *lmfpd.Analysis) { a.Probability = nil }, "uncertain", "low_confidence"},
		{"invalid probability", func(a *lmfpd.Analysis) { a.Probability = dubiasProbability(math.NaN()) }, "uncertain", "low_confidence"},
		{"partial", func(a *lmfpd.Analysis) { a.Decision = "partial"; a.UsedOutputs = 2; a.Probability = nil }, "uncertain", "partial_samples"},
		{"unscorable", func(a *lmfpd.Analysis) { a.Decision = "unscorable"; a.Prediction = ""; a.Probability = nil }, "failed", "unscorable"},
		{"not model", func(a *lmfpd.Analysis) { a.Decision = "not_model"; a.Prediction = ""; a.Probability = nil }, "failed", "not_model"},
		{"missing output", func(a *lmfpd.Analysis) { a.UsedOutputs = 2 }, "failed", "scoring_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := dubiasScored("gpt-6.1-sol")
			tc.change(a)
			v := evaluateCodexDubiasDiagnostic("gpt-6.1-sol", a, CodexDiagnosticVerdict{Detector: "dubias", FingerprintVersion: "build-1"})
			require.Equal(t, tc.status, v.Status)
			require.Equal(t, tc.reason, v.Reason)
			require.Equal(t, 930, v.ParsedCount)
			if a.Probability == nil {
				raw, err := json.Marshal(v)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "probability")
			}
		})
	}
}

type dubiasNativeProbeStub struct {
	filter     func(context.Context, int64, *CodexDiagnosticBank) (*CodexDiagnosticBank, error)
	models     []string
	calls      int
	challenges []ModelTraceChallenge
	next       func(context.Context, int, ModelTraceChallenge) CodexNativeDiagnostic
}

func (p *dubiasNativeProbeStub) CodexDiagnosticBankForAccount(ctx context.Context, id int64, bank *CodexDiagnosticBank) (*CodexDiagnosticBank, error) {
	if p.filter != nil {
		return p.filter(ctx, id, bank)
	}
	filtered := *bank
	filtered.accountID = id
	return &filtered, nil
}
func (p *dubiasNativeProbeStub) RunCodexNativeDiagnostic(ctx context.Context, _ int64, model string, c ModelTraceChallenge, _ time.Duration) CodexNativeDiagnostic {
	p.calls++
	p.models = append(p.models, model)
	p.challenges = append(p.challenges, c)
	if p.next != nil {
		return p.next(ctx, p.calls, c)
	}
	return CodexNativeDiagnostic{Output: fmt.Sprintf("reply-%d", p.calls), HTTPStatus: 200}
}
func TestRunCodexDubiasDiagnosticUsesSameThreeChallengesForScoring(t *testing.T) {
	scorer := &dubiasScorerStub{analysis: dubiasScored("gpt-6.1-sol")}
	bank := &CodexDiagnosticBank{Scorer: scorer, Version: "build-1", Models: []string{"gpt-6.1-sol"}}
	probe := &dubiasNativeProbeStub{}
	v := RunCodexDubiasDiagnostic(context.Background(), probe, bank, 41, "gpt-6.1-sol", time.Second)
	require.Equal(t, "normal", v.Status)
	require.Equal(t, 3, probe.calls)
	require.Equal(t, 1, scorer.calls)
	seen := map[int]bool{}
	for i, c := range probe.challenges {
		require.False(t, seen[c.ExpectedCount])
		seen[c.ExpectedCount] = true
		require.Equal(t, c.ExpectedCount, scorer.outputs[i].ExpectedCount)
		require.Equal(t, fmt.Sprintf("reply-%d", i+1), scorer.outputs[i].Text)
	}
	require.Equal(t, "dubias", v.Detector)
	require.Equal(t, "build-1", v.FingerprintVersion)
}
func TestRunCodexDubiasDiagnosticFailuresNeverScoreAsDegraded(t *testing.T) {
	for _, tc := range []string{"credentials", "cancelled", "deadline", "unknown model", "scoring error"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			scorer := &dubiasScorerStub{analysis: dubiasScored("gpt-5.4")}
			bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{"gpt-6.1-sol"}}
			model := "gpt-6.1-sol"
			timeout := time.Second
			probe := &dubiasNativeProbeStub{}
			switch tc {
			case "credentials":
				probe.next = func(context.Context, int, ModelTraceChallenge) CodexNativeDiagnostic {
					return CodexNativeDiagnostic{Reason: "credentials"}
				}
			case "cancelled":
				probe.next = func(context.Context, int, ModelTraceChallenge) CodexNativeDiagnostic {
					cancel()
					return CodexNativeDiagnostic{}
				}
			case "deadline":
				timeout = time.Millisecond
				probe.next = func(ctx context.Context, _ int, _ ModelTraceChallenge) CodexNativeDiagnostic {
					<-ctx.Done()
					return CodexNativeDiagnostic{Reason: "timeout"}
				}
			case "unknown model":
				model = "gpt-7-unknown"
			case "scoring error":
				scorer.err = errors.New("invalid data")
			}
			v := RunCodexDubiasDiagnostic(ctx, probe, bank, 41, model, timeout)
			if tc == "unknown model" {
				require.Equal(t, "uncertain", v.Status)
				require.Equal(t, "model_not_supported", v.Reason)
			} else {
				require.Equal(t, "failed", v.Status)
			}
			if tc == "deadline" {
				require.Equal(t, "timeout", v.Reason)
			} else if tc == "cancelled" {
				require.Equal(t, "cancelled", v.Reason)
			}
			require.Nil(t, v.Probability)
			if tc != "scoring error" {
				require.Zero(t, scorer.calls)
			}
			if tc == "unknown model" {
				require.Zero(t, probe.calls)
			}
		})
	}
}
func TestRunCodexDubiasDiagnosticScoresPartialReplies(t *testing.T) {
	a := dubiasScored("gpt-6.1-sol")
	a.Decision = "partial"
	a.Probability = nil
	a.UsedOutputs = 2
	scorer := &dubiasScorerStub{analysis: a}
	bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{"gpt-6.1-sol"}}
	probe := &dubiasNativeProbeStub{next: func(_ context.Context, i int, _ ModelTraceChallenge) CodexNativeDiagnostic {
		if i == 2 {
			return CodexNativeDiagnostic{Reason: "http_status", HTTPStatus: 503}
		}
		return CodexNativeDiagnostic{Output: "valid output", HTTPStatus: 200}
	}}
	v := RunCodexDubiasDiagnostic(context.Background(), probe, bank, 41, "gpt-6.1-sol", time.Second)
	require.Equal(t, 3, probe.calls)
	require.Equal(t, "uncertain", v.Status)
	require.Nil(t, v.Probability)
	require.Empty(t, scorer.outputs[1].Text)
}
func TestDubiasCatalogPinsBuildAndFiltersAccountModels(t *testing.T) {
	raw := []byte(`{"built_at":"build-1","models":[{"id":"gpt-6.1-sol","family":"gpt"},{"id":"claude-opus-5","family":"claude"},{"id":"gpt-6.1-sol","family":"gpt"}]}`)
	bank, err := codexDubiasBankFromCatalog(&dubiasScorerStub{}, raw)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6.1-sol"}, bank.Models)
	_, err = codexDubiasBankFromCatalog(&dubiasScorerStub{}, []byte(strings.ReplaceAll(string(raw), "build-1", "build-2")))
	require.ErrorContains(t, err, "build mismatch")
}
func TestCodexAutoDegradationUncertainPreservesOwnBlock(t *testing.T) {
	base := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	account := activeOpenAIOAuthAccount(1)
	until := base.Add(30 * time.Minute)
	account.TempUnschedulableUntil = &until
	account.TempUnschedulableReason = `{"source":"auto_degradation_check"}`
	repo := newCodexDegradationRepoStub(account)
	svc := newCodexDegradationTestService(repo, fixedVerdict("uncertain"), enabledDegradationSettings())
	svc.now = func() time.Time { return base }
	settings, err := svc.getSettings(context.Background())
	require.NoError(t, err)
	require.NoError(t, svc.runAccountCheck(context.Background(), 1, settings))
	require.Empty(t, repo.setCalls)
	require.Empty(t, repo.clearCalls)
	require.Equal(t, &until, account.TempUnschedulableUntil)
}

// Opt-in smoke test: normal tests never download reference data or call model APIs.
func TestCodexDubiasSDKReferenceData(t *testing.T) {
	dir := os.Getenv("SUB4API_DUBIAS_TEST_DATA_DIR")
	if dir == "" {
		t.Skip("set SUB4API_DUBIAS_TEST_DATA_DIR to a Dubias data directory")
	}
	t.Setenv("SUB4API_DUBIAS_DATA_DIR", dir)
	bank, err := loadCodexDubiasBank(context.Background(), false)
	require.NoError(t, err)
	require.Contains(t, bank.Models, "gpt-6.1-sol")
	text, count := referenceSampleText(t, "gpt-6-sol")
	a, err := bank.Scorer.Analyze([]lmfpd.Output{{Text: text, ExpectedCount: count}, {Text: text, ExpectedCount: count}, {Text: text, ExpectedCount: count}}, false)
	require.NoError(t, err)
	require.Equal(t, "scored", a.Decision)
	require.NotEmpty(t, a.Prediction)
	require.NotNil(t, a.Probability)
	require.Equal(t, 3, a.UsedOutputs)
	t.Logf("Dubias build %s, prediction %s, confidence %.4f", bank.Version, a.Prediction, *a.Probability)
}

func TestRunCodexDubiasSharedFingerprintIsUncertain(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
		scorer := &dubiasScorerStub{analysis: dubiasScored("gpt-6-astra")}
		bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{"gpt-6-astra", "gpt-6.1-sol"}, ReferenceModels: map[string]string{"gpt-6.1-sol": "gpt-6-astra"}}
		v := RunCodexDubiasDiagnostic(context.Background(), &dubiasNativeProbeStub{}, bank, 41, model, time.Second)
		require.Equal(t, "uncertain", v.Status)
		require.Equal(t, "shared_fingerprint_class", v.Reason)
		scorer.analysis = dubiasScored("gpt-5.4")
		v = RunCodexDubiasDiagnostic(context.Background(), &dubiasNativeProbeStub{}, bank, 41, model, time.Second)
		require.Equal(t, "degraded", v.Status)
	}
}

// Downloads only public reference data. No account tokens or model API calls.
func TestCodexDubiasPublishedDataCache(t *testing.T) {
	if os.Getenv("SUB4API_DUBIAS_TEST_DOWNLOAD") != "1" {
		t.Skip("set SUB4API_DUBIAS_TEST_DOWNLOAD=1 to check published data and offline cache")
	}
	t.Setenv("SUB4API_DUBIAS_DATA_DIR", "")
	t.Setenv("SUB4API_DUBIAS_CACHE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	first, err := loadCodexDubiasBank(ctx, false)
	require.NoError(t, err)
	require.NotEmpty(t, first.Models)
	sources := lmfpd.DefaultDataURLs
	t.Cleanup(func() { lmfpd.DefaultDataURLs = sources })
	lmfpd.DefaultDataURLs = []string{"http://127.0.0.1:1/"}
	cached, err := loadCodexDubiasBank(ctx, false)
	require.NoError(t, err)
	require.Equal(t, first.Version, cached.Version)
	require.Equal(t, first.Models, cached.Models)
	t.Logf("Public Dubias build %s, %d selectable GPT model names; offline cache works", first.Version, len(first.Models))
}

func referenceSampleText(t *testing.T, model string) (string, int) {
	t.Helper()
	raw, err := os.ReadFile("testdata/modeltrace_gpt_reference.json")
	require.NoError(t, err)
	var samples []struct {
		Model         string `json:"model"`
		ExpectedCount int    `json:"expected_count"`
		Text          string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &samples))
	for _, sample := range samples {
		if sample.Model == model {
			return sample.Text, sample.ExpectedCount
		}
	}
	t.Fatalf("no reference sample for %s", model)
	return "", 0
}

func TestCodexDiagnosticModelsAreIntersectionOfAccountCatalogAndDubias(t *testing.T) {
	bank := &CodexDiagnosticBank{Scorer: &dubiasScorerStub{}, Models: []string{"gpt-5.4", "gpt-5.5", "gpt-6-sol"}}
	for _, tc := range []struct {
		name, raw   string
		mapping     map[string]any
		passthrough bool
		expected    []string
		targets     map[string]string
	}{
		{name: "only supported models", raw: `{"data":[{"id":"gpt-5.4"},{"id":"gpt-new-unrecognized"},{"id":"gpt-image-2.5"}]}`, expected: []string{"gpt-5.4"}, targets: map[string]string{"gpt-5.4": "gpt-5.4"}},
		{name: "empty stays empty", raw: `{"data":[]}`, expected: []string{}, targets: map[string]string{}},
		{name: "mapping restricts catalog and resolves aliases", raw: `{"data":[{"id":"gpt-5.4"},{"id":"gpt-5.5"}]}`, mapping: map[string]any{"custom-alias": "gpt-5.4", "unavailable": "gpt-6-sol"}, expected: []string{"custom-alias"}, targets: map[string]string{"custom-alias": "gpt-5.4"}},
		{name: "passthrough ignores stale mapping", raw: `{"data":[{"id":"gpt-5.4"}]}`, mapping: map[string]any{"stale": "gpt-5.5"}, passthrough: true, expected: []string{"gpt-5.4"}, targets: map[string]string{"gpt-5.4": "gpt-5.4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newCodexModelsTestAccount()
			account.Credentials["model_mapping"] = tc.mapping
			account.Extra = map[string]any{"openai_passthrough": tc.passthrough}
			filtered, err := codexDiagnosticAccountBank(bank, account, []byte(tc.raw))
			require.NoError(t, err)
			require.Equal(t, tc.expected, filtered.Models)
			require.Equal(t, tc.targets, filtered.Targets)
			require.Equal(t, account.ID, filtered.accountID)
			require.Equal(t, []string{"gpt-5.4", "gpt-5.5", "gpt-6-sol"}, bank.Models, "shared bank must not be mutated")
		})
	}
	account := newCodexModelsTestAccount()
	for _, raw := range []string{`{}`, `{"data":null}`, `{"error":"unavailable"}`} {
		_, err := codexDiagnosticAccountBank(bank, account, []byte(raw))
		require.Error(t, err)
	}
}
func TestRunCodexDubiasChecksAccountSupportBeforeAnyProbe(t *testing.T) {
	scorer := &dubiasScorerStub{analysis: dubiasScored("gpt-5.4")}
	bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{"gpt-5.4", "gpt-5.5"}}
	probe := &dubiasNativeProbeStub{filter: func(_ context.Context, id int64, b *CodexDiagnosticBank) (*CodexDiagnosticBank, error) {
		return codexDiagnosticAccountBank(b, &Account{ID: id}, []byte(`{"data":[{"id":"gpt-5.4"}]}`))
	}}
	verdict := RunCodexDubiasDiagnostic(context.Background(), probe, bank, 41, "gpt-5.5", time.Second)
	require.Equal(t, "model_not_supported", verdict.Reason)
	require.Zero(t, probe.calls)
	require.Zero(t, scorer.calls)
	probe.filter = func(context.Context, int64, *CodexDiagnosticBank) (*CodexDiagnosticBank, error) {
		return nil, errors.New("model discovery failed")
	}
	verdict = RunCodexDubiasDiagnostic(context.Background(), probe, bank, 41, "gpt-5.4", time.Second)
	require.Equal(t, "failed", verdict.Status)
	require.Equal(t, "account_models_unavailable", verdict.Reason)
	require.Zero(t, probe.calls)
}
func TestRunCodexDubiasUsesMappedUpstreamModelForRequestAndScoring(t *testing.T) {
	scorer := &dubiasScorerStub{analysis: dubiasScored("gpt-5.4")}
	bank := &CodexDiagnosticBank{Scorer: scorer, Models: []string{"custom-alias"}, Targets: map[string]string{"custom-alias": "gpt-5.4"}, accountID: 41}
	probe := &dubiasNativeProbeStub{}
	verdict := RunCodexDubiasDiagnostic(context.Background(), probe, bank, 41, "custom-alias", time.Second)
	require.Equal(t, "normal", verdict.Status)
	require.Equal(t, []string{"gpt-5.4", "gpt-5.4", "gpt-5.4"}, probe.models)
}
func TestCodexAutoDegradationIgnoresUnsupportedModels(t *testing.T) {
	probe := &codexDegradationProbeStub{next: func(_ int64, model string) (CodexDiagnosticVerdict, error) {
		if model == "unsupported" {
			return CodexDiagnosticVerdict{Status: "uncertain", Reason: "model_not_supported"}, nil
		}
		return CodexDiagnosticVerdict{Status: "normal"}, nil
	}}
	svc := newCodexDegradationTestService(newCodexDegradationRepoStub(), probe, enabledDegradationSettings())
	status, _, results := svc.probeModels(context.Background(), 1, []string{"unsupported", "supported"})
	require.Equal(t, "normal", status)
	require.Equal(t, "skipped", results[0].Status)
	status, reason, _ := svc.probeModels(context.Background(), 1, []string{"unsupported"})
	require.Equal(t, "uncertain", status)
	require.Equal(t, "no_supported_diagnostic_models", reason)
}

func TestCodexDiagnosticBankForAccountUsesAccountDiscovery(t *testing.T) {
	_, calls := newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-5.4"},{"slug":"gpt-5.5"},{"slug":"gpt-unrecognized"}]}`)
	account := newCodexModelsTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4"}
	gateway := &OpenAIGatewayService{accountRepo: &nativeProbeAccountRepo{known: account}}
	bank := &CodexDiagnosticBank{Scorer: &dubiasScorerStub{}, Models: []string{"gpt-5.4", "gpt-5.5"}}
	filtered, err := gateway.CodexDiagnosticBankForAccount(context.Background(), account.ID, bank)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-5.4"}, filtered.Models)
	require.EqualValues(t, 1, calls.Load())
}
