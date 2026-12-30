package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
)

func buildLightweightTestService(t *testing.T, account *Account, do func(*http.Request) (*http.Response, error)) *OpenAIGatewayService {
	t.Helper()
	repo := newCodexDegradationRepoStub(account)
	settingRepo := &upstreamBillingProbeSettingRepo{}
	settingSvc := NewSettingService(settingRepo, &config.Config{})
	settingSvc.proxyRepo = &diagnosticProxyPool{}
	return &OpenAIGatewayService{
		cfg:            &config.Config{},
		accountRepo:    repo,
		settingService: settingSvc,
		httpUpstream:   &codexTicketFuncUpstream{do: do},
	}
}

func makeCodexSSEResponse(status int, headers http.Header, events ...string) *http.Response {
	if headers == nil {
		headers = http.Header{}
	}
	var sb strings.Builder
	for _, ev := range events {
		sb.WriteString("data: ")
		sb.WriteString(ev)
		sb.WriteString("\n\n")
	}
	sb.WriteString("data: [DONE]\n\n")
	return &http.Response{
		StatusCode: status,
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(sb.String())),
	}
}

func TestCodexCandyAnswerMatches(t *testing.T) {
	for _, okReply := range []string{
		"21",
		" 21\n",
		"最终答案：**21** 颗。",
		"推理过程略\n答案为 21 个糖果",
	} {
		require.True(t, codexCandyAnswerMatches(okReply), okReply)
	}
	for _, badReply := range []string{
		"",
		"20",
		"121",
		"210",
		"21 或 22",
		"先假设 21\n答案是 22",
	} {
		require.False(t, codexCandyAnswerMatches(badReply), badReply)
	}
}

func TestRunCodexLightweightDegradationProbe_NormalAndDegradedDualSignal(t *testing.T) {
	account := ticketTestAccount(51)
	account.Schedulable = true

	t.Run("healthy gpt-6.1-sol passes via safety buffering header despite native top_p=0.98", func(t *testing.T) {
		svc := buildLightweightTestService(t, account, func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			_, hasTopP := payload["top_p"]
			require.False(t, hasTopP, "probe must never set top_p")

			hdr := http.Header{}
			hdr.Set("X-Codex-Safety-Buffering-Enabled", "true")
			return makeCodexSSEResponse(
				http.StatusOK,
				hdr,
				`{"type":"response.created","response":{"model":"gpt-6.1-sol","top_p":0.98}}`,
				`{"type":"response.output_text.delta","delta":"OK"}`,
				`{"type":"response.completed","response":{"model":"gpt-6.1-sol","top_p":0.98,"status":"completed"}}`,
			), nil
		})

		verdict := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.1-sol", CodexAutoDegradationProbeOptions{
			Mode: CodexDegradationProbeModeLightweight,
		}, 5*time.Second)
		require.Equal(t, "normal", verdict.Status)
		require.Equal(t, "gpt-6.1-sol", verdict.PredictedModel)
		require.Equal(t, "safety_buffering_enabled", verdict.Decision)
	})

	t.Run("degraded gpt-6.3-astra detected via dual signal", func(t *testing.T) {
		svc := buildLightweightTestService(t, account, func(_ *http.Request) (*http.Response, error) {
			hdr := http.Header{}
			hdr.Set("X-Request-Id", "req_deg_1")
			return makeCodexSSEResponse(
				http.StatusOK,
				hdr,
				`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":0.98}}`,
				`{"type":"response.output_text.delta","delta":"OK"}`,
				`{"type":"response.completed","response":{"model":"gpt-6.3-astra","top_p":0.98,"status":"completed"}}`,
			), nil
		})

		verdict := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.3-astra", CodexAutoDegradationProbeOptions{
			Mode: CodexDegradationProbeModeLightweight,
		}, 5*time.Second)
		require.Equal(t, "degraded", verdict.Status)
		require.Equal(t, "luna", verdict.PredictedModel)
		require.Equal(t, "safety_buffering_absent_and_top_p_098", verdict.Reason)
	})
}

func TestRunCodexLightweightDegradationProbe_RecoveryDoubleCheckQuestion(t *testing.T) {
	account := ticketTestAccount(52)
	account.Schedulable = true

	var answerToReturn string
	svc := buildLightweightTestService(t, account, func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Contains(t, string(raw), "五角星形", "recovery probe must send candy reasoning question")

		hdr := http.Header{}
		hdr.Set("X-Codex-Safety-Buffering-Enabled", "true")
		return makeCodexSSEResponse(
			http.StatusOK,
			hdr,
			`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":1.0}}`,
			`{"type":"response.output_text.delta","delta":"`+answerToReturn+`"}`,
			`{"type":"response.completed","response":{"model":"gpt-6.3-astra","top_p":1.0,"status":"completed"}}`,
		), nil
	})

	opts := CodexAutoDegradationProbeOptions{
		Mode:                   CodexDegradationProbeModeLightweight,
		NeedsRecovery:          true,
		RecoveryVerifyQuestion: true,
	}

	// Dual signal normal, but wrong reasoning answer -> kept degraded!
	answerToReturn = "19"
	verdictWrong := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.3-astra", opts, 5*time.Second)
	require.Equal(t, "degraded", verdictWrong.Status)
	require.Equal(t, "recovery_question_wrong", verdictWrong.Reason)

	// Dual signal normal AND correct reasoning answer (21) -> certified normal!
	answerToReturn = "21"
	verdictPass := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.3-astra", opts, 5*time.Second)
	require.Equal(t, "normal", verdictPass.Status)
	require.Equal(t, "safety_buffering_enabled+question_passed", verdictPass.Decision)
}

func TestRunCodexLightweightDegradationProbe_AudioAndTransientErrors(t *testing.T) {
	account := ticketTestAccount(53)
	account.Schedulable = true

	t.Run("audio mode attaches silent wav and catches 400 audio rejection as degraded", func(t *testing.T) {
		svc := buildLightweightTestService(t, account, func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"type":"input_audio"`)
			require.Contains(t, string(raw), "data:audio/wav;base64,UklGR")

			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"Audio input is not supported by this model."}}`)),
			}, nil
		})

		verdict := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.3-astra", CodexAutoDegradationProbeOptions{
			Mode: CodexDegradationProbeModeAudio,
		}, 5*time.Second)
		require.Equal(t, "degraded", verdict.Status)
		require.Equal(t, "luna", verdict.PredictedModel)
		require.Equal(t, "audio_input_rejected", verdict.Reason)
	})

	t.Run("429 and 503 are transient failed, unsupported model is uncertain model_not_supported", func(t *testing.T) {
		statusToReturn := http.StatusTooManyRequests
		bodyToReturn := `{"error":{"message":"rate limit"}}`
		svc := buildLightweightTestService(t, account, func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: statusToReturn,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(bodyToReturn)),
			}, nil
		})

		v429 := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.3-astra", CodexAutoDegradationProbeOptions{}, 5*time.Second)
		require.Equal(t, "failed", v429.Status)
		require.Equal(t, "http_429", v429.Reason)

		statusToReturn = http.StatusBadRequest
		bodyToReturn = `{"error":{"code":"model_not_found","message":"The requested model 'gpt-6.9-astra' does not exist."}}`
		vUnsupported := svc.RunCodexLightweightDegradationProbe(context.Background(), account.ID, "gpt-6.9-astra", CodexAutoDegradationProbeOptions{}, 5*time.Second)
		require.Equal(t, "uncertain", vUnsupported.Status)
		require.Equal(t, "model_not_supported", vUnsupported.Reason)
	})
}

func TestRunCodexMultiSelectProbePipeline_Combinations(t *testing.T) {
	account := ticketTestAccount(54)
	account.Schedulable = true

	t.Run("lightweight + audio merges into single HTTP request with silent wav and dual signal", func(t *testing.T) {
		httpCalls := 0
		svc := buildLightweightTestService(t, account, func(req *http.Request) (*http.Response, error) {
			httpCalls++
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"type":"input_audio"`)
			hdr := http.Header{}
			hdr.Set("X-Codex-Safety-Buffering-Enabled", "true")
			return makeCodexSSEResponse(
				http.StatusOK,
				hdr,
				`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":1.0}}`,
				`{"type":"response.output_text.delta","delta":"OK"}`,
				`{"type":"response.completed","response":{"model":"gpt-6.3-astra","top_p":1.0,"status":"completed","usage":{"input_tokens":23}}}`,
			), nil
		})

		verdict := svc.runCodexDegradationProbePipeline(context.Background(), account.ID, "gpt-6.3-astra", CodexAutoDegradationProbeOptions{
			Modes: []string{CodexDegradationProbeModeAudio, CodexDegradationProbeModeLightweight},
		}, 5*time.Second, nil)
		require.Equal(t, 1, httpCalls, "lightweight + audio must merge into a single HTTP probe")
		require.Equal(t, "normal", verdict.Status)
		require.Equal(t, "codex_dual_signal+audio", verdict.Detector)
	})

	t.Run("lightweight + dubias short-circuits Dubias when stage 1 already confirms degraded", func(t *testing.T) {
		dubiasCalls := 0
		svc := buildLightweightTestService(t, account, func(_ *http.Request) (*http.Response, error) {
			hdr := http.Header{}
			hdr.Set("X-Request-Id", "req_short_circuit")
			return makeCodexSSEResponse(
				http.StatusOK,
				hdr,
				`{"type":"response.created","response":{"model":"gpt-6.3-astra","top_p":0.98}}`,
				`{"type":"response.output_text.delta","delta":"OK"}`,
				`{"type":"response.completed","response":{"model":"gpt-6.3-astra","top_p":0.98,"status":"completed"}}`,
			), nil
		})

		verdict := svc.runCodexDegradationProbePipeline(context.Background(), account.ID, "gpt-6.3-astra", CodexAutoDegradationProbeOptions{
			Modes: []string{CodexDegradationProbeModeLightweight, CodexDegradationProbeModeDubias},
		}, 5*time.Second, func(_ context.Context, _ int64, _ string, _ time.Duration) CodexDiagnosticVerdict {
			dubiasCalls++
			return CodexDiagnosticVerdict{Status: "normal"}
		})
		require.Equal(t, "degraded", verdict.Status)
		require.Equal(t, 0, dubiasCalls, "Dubias 3-sample probe must be skipped when fast stage already detected degradation")
	})

	t.Run("lightweight + audio + dubias runs Dubias after stage 1 passes and catches Dubias mismatch or resolves shared_fingerprint_class", func(t *testing.T) {
		svc := buildLightweightTestService(t, account, func(_ *http.Request) (*http.Response, error) {
			hdr := http.Header{}
			hdr.Set("X-Codex-Safety-Buffering-Enabled", "true")
			return makeCodexSSEResponse(
				http.StatusOK,
				hdr,
				`{"type":"response.created","response":{"model":"gpt-6.1-sol","top_p":0.98}}`,
				`{"type":"response.output_text.delta","delta":"OK"}`,
				`{"type":"response.completed","response":{"model":"gpt-6.1-sol","top_p":0.98,"status":"completed"}}`,
			), nil
		})

		allModes := []string{CodexDegradationProbeModeLightweight, CodexDegradationProbeModeAudio, CodexDegradationProbeModeDubias}

		// Case A: Dubias detects fingerprint mismatch -> degraded wins!
		prob := 0.96
		vMismatch := svc.runCodexDegradationProbePipeline(context.Background(), account.ID, "gpt-6.1-sol", CodexAutoDegradationProbeOptions{
			Modes: allModes,
		}, 5*time.Second, func(_ context.Context, _ int64, _ string, _ time.Duration) CodexDiagnosticVerdict {
			return CodexDiagnosticVerdict{Status: "degraded", PredictedModel: "gpt-5.6", Probability: &prob, UsedOutputs: 3, Reason: "fingerprint_mismatch"}
		})
		require.Equal(t, "degraded", vMismatch.Status)
		require.Equal(t, "gpt-5.6", vMismatch.PredictedModel)
		require.Equal(t, "codex_dual_signal+audio+dubias", vMismatch.Detector)
		require.Equal(t, 4, vMismatch.UsedOutputs)

		// Case B: Healthy gpt-6.1-sol where Dubias returns shared_fingerprint_class -> stage 1 normal certifies recovery!
		vShared := svc.runCodexDegradationProbePipeline(context.Background(), account.ID, "gpt-6.1-sol", CodexAutoDegradationProbeOptions{
			Modes: allModes,
		}, 5*time.Second, func(_ context.Context, _ int64, _ string, _ time.Duration) CodexDiagnosticVerdict {
			return CodexDiagnosticVerdict{Status: "uncertain", Reason: "shared_fingerprint_class", FingerprintVersion: "2026-12", UsedOutputs: 3}
		})
		require.Equal(t, "normal", vShared.Status)
		require.Equal(t, "codex_dual_signal+audio+dubias", vShared.Detector)
		require.Equal(t, "safety_buffering_enabled+dubias_shared_fingerprint_class", vShared.Decision)
		require.Equal(t, 4, vShared.UsedOutputs)
	})
}
