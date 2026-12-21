package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"golang.org/x/sync/singleflight"
)

const (
	// CodexDiagnosticRoundTimeout covers all three challenges and scoring for one model.
	CodexDiagnosticRoundTimeout = 300 * time.Second
	codexDubiasMinProbability   = 0.9
)

// CodexDiagnosticScorer is implemented by the official Dubias Go SDK.
type CodexDiagnosticScorer interface {
	Analyze([]lmfpd.Output, bool) (*lmfpd.Analysis, error)
}

// CodexDiagnosticBank pins the catalog and scorer to the same data build.
// Models contains GPT classes, or an account's public aliases for those classes.
type CodexDiagnosticBank struct {
	Scorer  CodexDiagnosticScorer
	Version string
	Models  []string
	// ReferenceModels records explicitly shared identities in the Dubias bank.
	ReferenceModels map[string]string
	Targets         map[string]string
	accountID       int64
}

type codexDubiasCatalog struct {
	BuiltAt string `json:"built_at"`
	Models  []struct {
		ID          string `json:"id"`
		Family      string `json:"family"`
		DisplayName string `json:"display_name"`
	} `json:"models"`
}

type codexDubiasBankLoader struct {
	mu       sync.Mutex
	loadMu   sync.Mutex
	bank     *CodexDiagnosticBank
	loadedAt time.Time
	group    singleflight.Group
}

var defaultCodexDubiasBankLoader codexDubiasBankLoader

// LoadCodexDiagnosticBank reuses the detector in memory and the SDK's disk cache.
// A failed update keeps the previous snapshot usable. Explicit refreshes report
// errors to the caller instead of claiming that an update succeeded.
func LoadCodexDiagnosticBank(ctx context.Context, refresh bool) (*CodexDiagnosticBank, error) {
	return defaultCodexDubiasBankLoader.load(ctx, refresh)
}

func (l *codexDubiasBankLoader) load(ctx context.Context, refresh bool) (*CodexDiagnosticBank, error) {
	l.mu.Lock()
	if !refresh && l.bank != nil && time.Since(l.loadedAt) < time.Hour {
		bank := l.bank
		l.mu.Unlock()
		return bank, nil
	}
	l.mu.Unlock()
	key := "load"
	if refresh {
		key = "refresh"
	}
	result := l.group.DoChan(key, func() (any, error) {
		l.loadMu.Lock()
		defer l.loadMu.Unlock()
		// One cancelled HTTP client must not cancel a shared data download.
		loadCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		bank, err := loadCodexDubiasBank(loadCtx, refresh)
		l.mu.Lock()
		defer l.mu.Unlock()
		if err != nil {
			if !refresh && l.bank != nil {
				l.loadedAt = time.Now()
				return l.bank, nil
			}
			return nil, err
		}
		l.bank, l.loadedAt = bank, time.Now()
		return bank, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*CodexDiagnosticBank), nil
	}
}

func loadCodexDubiasBank(ctx context.Context, refresh bool) (*CodexDiagnosticBank, error) {
	// A local directory supports offline installations using the documented SDK
	// layout (unified_bank.json and shared_detector.bin).
	if dir := strings.TrimSpace(os.Getenv("SUB4API_DUBIAS_DATA_DIR")); dir != "" {
		detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Sources: []string{dir}})
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(filepath.Join(dir, "unified_bank.json"))
		if err != nil {
			return nil, err
		}
		return codexDubiasBankFromCatalog(detector, raw)
	}
	cacheDir := strings.TrimSpace(os.Getenv("SUB4API_DUBIAS_CACHE_DIR"))
	if cacheDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		cacheDir = filepath.Join(dir, "sub4api", "dubias")
	}
	cachePath := filepath.Join(cacheDir, "data.bin")
	catalogPath := filepath.Join(cacheDir, "catalog.json")
	options := lmfpd.LoadOptions{Cache: cachePath}
	if refresh {
		// The SDK normally refreshes stale data in the background. An explicit
		// refresh uses a new cache so it waits for the new detector to download.
		if err := os.MkdirAll(cacheDir, 0700); err != nil {
			return nil, err
		}
		file, err := os.CreateTemp(cacheDir, "refresh-*.bin")
		if err != nil {
			return nil, err
		}
		_ = file.Close()
		options.Cache = file.Name()
		defer os.Remove(options.Cache)
	}
	detector, err := lmfpd.Load(ctx, options)
	if err != nil {
		return nil, err
	}
	// The SDK does not expose model enumeration. Read its documented public
	// bundle metadata, keeping a sidecar for offline use of the SDK cache.
	if !refresh {
		if raw, err := os.ReadFile(catalogPath); err == nil {
			if bank, err := codexDubiasBankFromCatalog(detector, raw); err == nil {
				return bank, nil
			}
		}
	}
	client := &http.Client{Timeout: 20 * time.Second}
	for _, source := range lmfpd.DefaultDataURLs {
		raw, err := fetchCodexDubiasCatalog(ctx, client, source+"bundle.json")
		if err != nil {
			continue
		}
		bank, err := codexDubiasBankFromCatalog(detector, raw)
		if err != nil {
			continue
		}
		if refresh {
			if err := os.Rename(options.Cache, cachePath); err != nil {
				return nil, fmt.Errorf("save Dubias data: %w", err)
			}
		}
		// Cache writes are best effort, matching the SDK's behavior on read-only
		// installations. The in-memory detector remains usable.
		if os.MkdirAll(cacheDir, 0700) == nil {
			if file, err := os.CreateTemp(cacheDir, "catalog-*.json"); err == nil {
				name := file.Name()
				_, writeErr := file.Write(raw)
				closeErr := file.Close()
				if writeErr == nil && closeErr == nil {
					_ = os.Rename(name, catalogPath)
				}
				_ = os.Remove(name)
			}
		}
		return bank, nil
	}
	return nil, errors.New("Dubias catalog unavailable or does not match the detector data build")
}

func fetchCodexDubiasCatalog(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Dubias catalog HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func codexDubiasBankFromCatalog(detector interface {
	CodexDiagnosticScorer
	BuiltAt() string
}, raw []byte) (*CodexDiagnosticBank, error) {
	var catalog codexDubiasCatalog
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return nil, err
	}
	if catalog.BuiltAt == "" || catalog.BuiltAt != detector.BuiltAt() {
		return nil, errors.New("Dubias catalog build mismatch")
	}
	bank := &CodexDiagnosticBank{Scorer: detector, Version: catalog.BuiltAt}
	for _, model := range catalog.Models {
		if model.Family == "gpt" && strings.HasPrefix(model.ID, "gpt-") && !slices.Contains(bank.Models, model.ID) {
			bank.Models = append(bank.Models, model.ID)
		}
	}
	// Dubias explicitly merges these two request models into one identity:
	// https://lm.ikale.io/docs/reference/data/#2026-10-08-astra-sol
	// Do not apply the alias when a later data build adds its own class.
	if !slices.Contains(bank.Models, "gpt-6.1-sol") {
		for _, model := range catalog.Models {
			if model.ID == "gpt-6-astra" && strings.Contains(model.DisplayName, "6.1-sol") {
				bank.Models = append(bank.Models, "gpt-6.1-sol")
				bank.ReferenceModels = map[string]string{"gpt-6.1-sol": "gpt-6-astra"}
				break
			}
		}
	}
	if len(bank.Models) == 0 {
		return nil, errors.New("Dubias catalog has no GPT models")
	}
	return bank, nil
}

type CodexNativeDiagnosticProbe interface {
	RunCodexNativeDiagnostic(context.Context, int64, string, ModelTraceChallenge, time.Duration) CodexNativeDiagnostic
	CodexDiagnosticBankForAccount(context.Context, int64, *CodexDiagnosticBank) (*CodexDiagnosticBank, error)
}

// CodexDiagnosticBankForAccount uses the same authoritative discovery and
// account mapping projection as the account model picker, without its fallback
// catalog. A discovery failure must never authorize probes of extra models.
func (s *OpenAIGatewayService) CodexDiagnosticBankForAccount(ctx context.Context, accountID int64, bank *CodexDiagnosticBank) (*CodexDiagnosticBank, error) {
	if s == nil || s.accountRepo == nil || bank == nil {
		return nil, errors.New("account model discovery unavailable")
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil || !account.IsOpenAIOAuthLike() {
		return nil, errors.New("account is not eligible for Codex diagnostics")
	}
	response, err := s.FetchOpenAIModelsList(ctx, account)
	if err != nil {
		return nil, err
	}
	return codexDiagnosticAccountBank(bank, account, response.Body)
}

func codexDiagnosticAccountBank(bank *CodexDiagnosticBank, account *Account, raw []byte) (*CodexDiagnosticBank, error) {
	body, err := projectAccountModelsBody(raw, account, nil, false)
	if err != nil {
		return nil, err
	}
	if _, _, err := modelCatalogEntries(body, "data"); err != nil {
		return nil, err
	}
	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &catalog); err != nil {
		return nil, err
	}
	filtered := *bank
	filtered.accountID = account.ID
	filtered.Models = []string{}
	filtered.Targets = make(map[string]string)
	for _, model := range catalog.Data {
		target := model.ID
		if !account.IsOpenAIPassthroughEnabled() {
			target = account.GetMappedModel(model.ID)
		}
		if slices.Contains(bank.Models, target) && !slices.Contains(filtered.Models, model.ID) {
			filtered.Models = append(filtered.Models, model.ID)
			filtered.Targets[model.ID] = target
		}
	}
	return &filtered, nil
}

func diagnosticFailureReason(ctx context.Context, fallback string) string {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return "timeout"
	case context.Canceled:
		return "cancelled"
	default:
		return fallback
	}
}

// RunCodexDubiasDiagnostic uses the existing account-native transport for three
// independently generated SDK challenges. Sampling is sequential to respect
// account concurrency, with a deadline for the whole round, including loading.
func RunCodexDubiasDiagnostic(ctx context.Context, probe CodexNativeDiagnosticProbe, bank *CodexDiagnosticBank, accountID int64, model string, timeout time.Duration) CodexDiagnosticVerdict {
	if timeout <= 0 {
		timeout = CodexDiagnosticRoundTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if bank == nil {
		var err error
		bank, err = LoadCodexDiagnosticBank(ctx, false)
		if err != nil {
			return CodexDiagnosticVerdict{Status: "failed", Reason: diagnosticFailureReason(ctx, "detector_unavailable")}
		}
	}
	verdict := CodexDiagnosticVerdict{Status: "failed", Detector: "dubias", FingerprintVersion: bank.Version}
	if probe == nil || bank.Scorer == nil {
		verdict.Reason = "probe_unavailable"
		return verdict
	}
	if bank.accountID != accountID {
		var err error
		bank, err = probe.CodexDiagnosticBankForAccount(ctx, accountID, bank)
		if err != nil {
			verdict.Reason = diagnosticFailureReason(ctx, "account_models_unavailable")
			return verdict
		}
	}
	if !slices.Contains(bank.Models, model) {
		verdict.Status, verdict.Reason = "uncertain", "model_not_supported"
		return verdict
	}
	upstreamModel := model
	if target, ok := bank.Targets[model]; ok {
		upstreamModel = target
	}
	verdict.UpstreamModel = upstreamModel
	challenges, err := lmfpd.GenerateChallenges(3)
	if err != nil {
		verdict.Reason = "challenge_generation_failed"
		return verdict
	}
	// The native transport is scoped to this model's three sequential challenges.
	round := &codexDiagnosticRound{}
	defer round.closeWS()
	ctx = context.WithValue(ctx, codexDiagnosticRoundKey{}, round)
	outputs := make([]lmfpd.Output, 0, len(challenges))
	failureReason := ""
	for _, challenge := range challenges {
		if ctx.Err() != nil {
			verdict.Reason = diagnosticFailureReason(ctx, "")
			return verdict
		}
		result := probe.RunCodexNativeDiagnostic(ctx, accountID, upstreamModel, ModelTraceChallenge{Prompt: challenge.Prompt, ExpectedCount: challenge.ExpectedCount}, timeout)
		verdict.HTTPStatus = result.HTTPStatus
		if ctx.Err() != nil {
			verdict.Reason = diagnosticFailureReason(ctx, "")
			return verdict
		}
		if result.Reason != "" {
			failureReason = result.Reason
			switch result.Reason {
			case "credentials", "template_invalid", "template_unavailable", "identity_resolution_failed", "upstream_unavailable", "proxy_unavailable", "unavailable":
				verdict.Reason = result.Reason
				return verdict
			}
			outputs = append(outputs, lmfpd.Output{ExpectedCount: challenge.ExpectedCount})
			continue
		}
		outputs = append(outputs, lmfpd.Output{Text: result.Output, ExpectedCount: challenge.ExpectedCount})
	}
	analysis, err := bank.Scorer.Analyze(outputs, false)
	if err != nil || ctx.Err() != nil {
		verdict.Reason = diagnosticFailureReason(ctx, "scoring_failed")
		return verdict
	}
	reference := upstreamModel
	if shared, ok := bank.ReferenceModels[upstreamModel]; ok {
		reference = shared
	}
	verdict = evaluateCodexDubiasDiagnostic(reference, analysis, verdict)
	if verdict.Status == "normal" {
		for _, shared := range bank.ReferenceModels {
			if shared == reference {
				verdict.Status, verdict.Reason = "uncertain", "shared_fingerprint_class"
				break
			}
		}
	}
	if verdict.Status == "failed" && failureReason != "" {
		verdict.Reason = failureReason
	}
	return verdict
}

func evaluateCodexDubiasDiagnostic(model string, analysis *lmfpd.Analysis, verdict CodexDiagnosticVerdict) CodexDiagnosticVerdict {
	verdict.Status = "failed"
	if analysis == nil {
		verdict.Reason = "scoring_failed"
		return verdict
	}
	verdict.Decision, verdict.UsedOutputs = analysis.Decision, analysis.UsedOutputs
	verdict.PredictedModel = analysis.Prediction
	if analysis.Decision == "scored" && analysis.Probability != nil && *analysis.Probability >= 0 && *analysis.Probability <= 1 {
		verdict.Probability = analysis.Probability
	}
	for _, diagnostic := range analysis.Diagnostics {
		verdict.ParsedCount += diagnostic.ParsedNumbers
	}
	switch analysis.Decision {
	case "partial":
		verdict.Status, verdict.Reason = "uncertain", "partial_samples"
	case "not_model", "unscorable":
		verdict.Reason = analysis.Decision
	case "scored":
		if analysis.UsedOutputs != 3 || analysis.Prediction == "" {
			verdict.Reason = "scoring_failed"
			break
		}
		if analysis.Probability == nil || analysis.ProbabilityStatus != "reference_calibrated" || !(*analysis.Probability >= codexDubiasMinProbability && *analysis.Probability <= 1) {
			verdict.Status, verdict.Reason = "uncertain", "low_confidence"
		} else if analysis.Prediction == model {
			verdict.Status, verdict.Reason = "normal", ""
		} else {
			verdict.Status, verdict.Reason = "degraded", "fingerprint_mismatch"
		}
	default:
		verdict.Reason = "scoring_failed"
	}
	return verdict
}
