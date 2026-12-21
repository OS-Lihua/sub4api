package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type fakeCodexDiagnosticProbe struct {
	supportedModels []string
	modelsError     error
	calls           int
	accountID       int64
	timeout         time.Duration
	challenges      map[string][]service.ModelTraceChallenge
	reasons         map[string]string
	statuses        map[string]int
	onCall          func(string)
}

func (f *fakeCodexDiagnosticProbe) CodexDiagnosticBankForAccount(_ context.Context, _ int64, bank *service.CodexDiagnosticBank) (*service.CodexDiagnosticBank, error) {
	if f.modelsError != nil {
		return nil, f.modelsError
	}
	filtered := *bank
	if f.supportedModels != nil {
		filtered.Models = f.supportedModels
	}
	return &filtered, nil
}
func (f *fakeCodexDiagnosticProbe) RunCodexNativeDiagnostic(_ context.Context, accountID int64, model string, challenge service.ModelTraceChallenge, timeout time.Duration) service.CodexNativeDiagnostic {
	f.calls++
	f.accountID, f.timeout = accountID, timeout
	if f.challenges == nil {
		f.challenges = map[string][]service.ModelTraceChallenge{}
	}
	f.challenges[model] = append(f.challenges[model], challenge)
	if f.onCall != nil {
		f.onCall(model)
	}
	return service.CodexNativeDiagnostic{Output: strings.Repeat("47 203 12 ", 110), Reason: f.reasons[model], HTTPStatus: f.statuses[model]}
}

type fakeCodexDiagnosticScorer struct{}

func (*fakeCodexDiagnosticScorer) Analyze(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
	p := 0.99
	return &lmfpd.Analysis{Decision: "scored", Prediction: "gpt-5.4", Probability: &p, ProbabilityStatus: "reference_calibrated", UsedOutputs: len(outputs)}, nil
}
func newCodexDiagnosticHandler(t *testing.T, models []string, probe codexDiagnosticProbe) (*AccountHandler, *gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"models": models})
	require.NoError(t, err)
	writer := httptest.NewRecorder()
	client, _ := gin.CreateTestContext(writer)
	client.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/41/codex-ticket-diagnostic", strings.NewReader(string(payload)))
	client.Request.Header.Set("Content-Type", "application/json")
	client.Params = gin.Params{{Key: "id", Value: "41"}}
	client.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 17})
	handler := &AccountHandler{codexDiagnostic: probe, codexDiagnosticBank: func(context.Context, bool) (*service.CodexDiagnosticBank, error) {
		return &service.CodexDiagnosticBank{Scorer: &fakeCodexDiagnosticScorer{}, Version: "dubias-build", Models: []string{"gpt-5.4", "gpt-5.5", "gpt-6-astra", "gpt-6.1-sol"}}, nil
	}}
	return handler, client, writer
}
func TestCodexDiagnosticRunsThreeAccountNativeProbesPerModel(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.4", "gpt-5.5"}, probe)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusOK, writer.Code)
	require.Equal(t, 6, probe.calls)
	require.EqualValues(t, 41, probe.accountID)
	require.Equal(t, 300*time.Second, probe.timeout)
	for _, model := range []string{"gpt-5.4", "gpt-5.5"} {
		require.Len(t, probe.challenges[model], 3)
		counts := map[int]bool{}
		for _, challenge := range probe.challenges[model] {
			require.NotEmpty(t, challenge.Prompt)
			require.GreaterOrEqual(t, challenge.ExpectedCount, 292)
			require.LessOrEqual(t, challenge.ExpectedCount, 332)
			require.False(t, counts[challenge.ExpectedCount])
			counts[challenge.ExpectedCount] = true
		}
	}
	items := gjson.GetBytes(writer.Body.Bytes(), "data.items").Array()
	require.Len(t, items, 2)
	require.Equal(t, "normal", items[0].Get("status").String())
	require.Equal(t, "degraded", items[1].Get("status").String())
	require.Equal(t, "dubias", items[0].Get("detector").String())
	require.Equal(t, "dubias-build", items[0].Get("fingerprint_version").String())
	require.EqualValues(t, 3, items[0].Get("used_outputs").Int())
}
func TestCodexDiagnosticValidatesModels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models []string
		status int
	}{
		{"unknown rejected", []string{"gpt-7-nope"}, http.StatusBadRequest},
		{"duplicate rejected", []string{"gpt-5.4", "gpt-5.4"}, http.StatusBadRequest},
		{"empty rejected", nil, http.StatusBadRequest},
		{"Dubias catalog model accepted", []string{"gpt-6.1-sol"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &fakeCodexDiagnosticProbe{}
			handler, client, writer := newCodexDiagnosticHandler(t, tc.models, probe)
			handler.DiagnoseCodexModels(client)
			require.Equal(t, tc.status, writer.Code)
			if tc.status == http.StatusBadRequest {
				require.Zero(t, probe.calls)
			} else {
				require.Equal(t, 3, probe.calls)
			}
		})
	}
}
func TestCodexDiagnosticProbeFailureKeepsStatusFailed(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{reasons: map[string]string{"gpt-6-astra": "credentials"}, statuses: map[string]int{"gpt-6-astra": http.StatusServiceUnavailable}}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-6-astra"}, probe)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusOK, writer.Code)
	require.Equal(t, 1, probe.calls)
	item := gjson.GetBytes(writer.Body.Bytes(), "data.items.0")
	require.Equal(t, "failed", item.Get("status").String())
	require.Equal(t, "credentials", item.Get("reason").String())
	require.EqualValues(t, http.StatusServiceUnavailable, item.Get("http_status").Int())
	require.False(t, item.Get("probability").Exists())
}
func TestCodexDiagnosticCancellationStopsFollowingModels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &fakeCodexDiagnosticProbe{onCall: func(string) { cancel() }}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-6-astra", "gpt-5.4"}, probe)
	client.Request = client.Request.WithContext(ctx)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, 1, probe.calls)
	require.True(t, gjson.GetBytes(writer.Body.Bytes(), "data.canceled").Bool())
	require.Len(t, gjson.GetBytes(writer.Body.Bytes(), "data.items").Array(), 1)
	require.Equal(t, "failed", gjson.GetBytes(writer.Body.Bytes(), "data.items.0.status").String())
}
func TestCodexDiagnosticCanceledBeforeFirstModelDoesNotSend(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.4"}, probe)
	ctx, cancel := context.WithCancel(client.Request.Context())
	cancel()
	client.Request = client.Request.WithContext(ctx)
	handler.DiagnoseCodexModels(client)
	require.Zero(t, probe.calls)
	require.True(t, gjson.GetBytes(writer.Body.Bytes(), "data.canceled").Bool())
}
func TestCodexDiagnosticUnavailableWithoutProbe(t *testing.T) {
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.4"}, nil)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusUnprocessableEntity, writer.Code)
}
func TestCodexDiagnosticBankUnavailableDoesNotProbe(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.4"}, probe)
	handler.codexDiagnosticBank = func(context.Context, bool) (*service.CodexDiagnosticBank, error) {
		return nil, errors.New("data unavailable")
	}
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusInternalServerError, writer.Code)
	require.Zero(t, probe.calls)
}
func TestCodexDiagnosticFingerprintUsesDubiasCatalog(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		handler, client, writer := newCodexDiagnosticHandler(t, nil, nil)
		loader := handler.codexDiagnosticBank
		handler.codexDiagnosticBank = func(ctx context.Context, force bool) (*service.CodexDiagnosticBank, error) {
			require.Equal(t, refresh, force)
			return loader(ctx, force)
		}
		handler.codexDiagnosticFingerprint(client, refresh)
		require.Equal(t, http.StatusOK, writer.Code)
		require.Equal(t, "dubias", gjson.GetBytes(writer.Body.Bytes(), "data.detector").String())
		require.Equal(t, "dubias-build", gjson.GetBytes(writer.Body.Bytes(), "data.commit").String())
		require.Contains(t, writer.Body.String(), "gpt-6.1-sol")
	}
}

func TestCodexDiagnosticRejectsModelOutsideAccountList(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{supportedModels: []string{"gpt-5.4"}}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.5"}, probe)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusBadRequest, writer.Code)
	require.Zero(t, probe.calls)
}
func TestCodexDiagnosticAccountModelEndpointNeverReturnsGlobalFallback(t *testing.T) {
	for _, models := range [][]string{{"gpt-5.4"}, {}} {
		probe := &fakeCodexDiagnosticProbe{supportedModels: models}
		handler, client, writer := newCodexDiagnosticHandler(t, nil, probe)
		handler.GetCodexDiagnosticModels(client)
		require.Equal(t, http.StatusOK, writer.Code)
		result := gjson.GetBytes(writer.Body.Bytes(), "data.models").Array()
		require.Len(t, result, len(models))
		require.Zero(t, probe.calls)
	}
}
func TestCodexDiagnosticAccountModelsDiscoveryFailureStopsProbe(t *testing.T) {
	probe := &fakeCodexDiagnosticProbe{modelsError: errors.New("catalog unavailable")}
	handler, client, writer := newCodexDiagnosticHandler(t, []string{"gpt-5.4"}, probe)
	handler.DiagnoseCodexModels(client)
	require.Equal(t, http.StatusInternalServerError, writer.Code)
	require.Zero(t, probe.calls)
}
