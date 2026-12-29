package service

import (
	"encoding/json"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestApplyCodexOAuthTransformPreservesVideoReadProtocol(t *testing.T) {
	t.Parallel()

	reqBody := map[string]any{
		"model": "gpt-6.3-astra",
		"tools": []any{
			map[string]any{"type": "video_read", "execution": "client"},
		},
		"input": []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_video_reference", "execution": "client", "video_id": "vid_local_1"},
					map[string]any{"type": "input_text", "text": "Find the timestamp when the button turns green."},
				},
			},
			map[string]any{
				"type":    "video_read_call",
				"id":      "vr_item_001",
				"call_id": "call_vr_001",
				"status":  "completed",
			},
			map[string]any{
				"type":    "video_read_call_output",
				"call_id": "call_vr_001",
				"output": []any{
					map[string]any{"type": "input_image", "image_url": "data:image/jpeg;base64,AQID"},
					map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64,UklGRg=="},
				},
			},
		},
	}

	applyCodexOAuthTransform(reqBody, true, false)

	encoded, err := json.Marshal(reqBody)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	tools := decoded["tools"].([]any)
	require.Len(t, tools, 1)
	tool := tools[0].(map[string]any)
	require.Equal(t, "video_read", tool["type"])
	require.Equal(t, "client", tool["execution"])

	input := decoded["input"].([]any)
	require.Len(t, input, 3)

	msgContent := input[0].(map[string]any)["content"].([]any)
	videoRef := msgContent[0].(map[string]any)
	require.Equal(t, "input_video_reference", videoRef["type"])
	require.Equal(t, "client", videoRef["execution"])
	require.Equal(t, "vid_local_1", videoRef["video_id"])

	videoCall := input[1].(map[string]any)
	require.Equal(t, "video_read_call", videoCall["type"])
	require.Equal(t, "vr_item_001", videoCall["id"])
	require.Equal(t, "call_vr_001", videoCall["call_id"])

	videoOutput := input[2].(map[string]any)
	require.Equal(t, "video_read_call_output", videoOutput["type"])
	require.Equal(t, "call_vr_001", videoOutput["call_id"])
	outputParts := videoOutput["output"].([]any)
	require.Len(t, outputParts, 2)
}

func TestVideoReadToolContinuationSignalsAndOrphanSanitization(t *testing.T) {
	t.Parallel()

	pairedBody := []byte(`{
		"model":"gpt-6.3-astra",
		"input":[
			{"type":"video_read_call","id":"vr_1","call_id":"call_vr_1"},
			{"type":"video_read_call_output","call_id":"call_vr_1","output":[{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}
		]
	}`)

	var paired map[string]any
	require.NoError(t, json.Unmarshal(pairedBody, &paired))
	require.True(t, NeedsToolContinuation(paired))

	signals := AnalyzeToolContinuationSignals(paired)
	require.True(t, signals.HasToolCallContext)
	require.True(t, signals.HasFunctionCallOutput)
	require.Equal(t, []string{"call_vr_1"}, signals.FunctionCallOutputCallIDs)

	validation := ValidateFunctionCallOutputContextBytes(pairedBody)
	require.True(t, validation.HasToolCallContext)
	require.True(t, validation.HasFunctionCallOutput)

	coverage := AnalyzeToolCallOutputContextCoverageBytes(pairedBody)
	require.True(t, coverage.HasFunctionCallOutput)
	require.True(t, coverage.ContextCoversAllCallIDs)

	require.False(t, sanitizeOpenAIResponsesOrphanToolOutputs(paired, paired["input"].([]any), false))

	orphanBody := map[string]any{
		"input": []any{
			map[string]any{"type": "video_read_call_output", "call_id": "call_missing", "output": "orphan"},
		},
	}
	require.True(t, sanitizeOpenAIResponsesOrphanToolOutputs(orphanBody, orphanBody["input"].([]any), false))
	require.Empty(t, orphanBody["input"].([]any))
}

func TestVideoReadWSLogAndTokenEstimate(t *testing.T) {
	t.Parallel()

	require.True(t, openAIWSMessageLikelyContainsToolCalls([]byte(`{"type":"response.output_item.added","item":{"type":"video_read_call","call_id":"call_vr_1"}}`)))

	summary := summarizeOpenAIWSInput([]any{
		map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_video_reference", "execution": "server", "file_id": "file_vid_123"},
				map[string]any{"type": "input_text", "text": "describe"},
			},
		},
	})
	require.Contains(t, summary, "video_refs=1")

	require.Equal(t, "file_vid_123", estimateOpenAIInputVideoReferenceText(apicompat.ResponsesContentPart{
		Type:      "input_video_reference",
		Execution: "server",
		FileID:    "file_vid_123",
	}))
	require.Equal(t, "vid_local_9", estimateOpenAIInputVideoReferenceText(apicompat.ResponsesContentPart{
		Type:      "input_video_reference",
		Execution: "client",
		VideoID:   "vid_local_9",
	}))
	require.Equal(t, "input_video_reference", estimateOpenAIInputVideoReferenceText(apicompat.ResponsesContentPart{
		Type: "input_video_reference",
	}))
}

func TestGPT63AstraModelIdentityAndPricingFallback(t *testing.T) {
	t.Parallel()

	require.True(t, isOpenAIGPT6AstraModel("gpt-6.3-astra"))
	require.True(t, isOpenAIGPT6AstraModel("openai/gpt-6.3-astra-2026-12-01"))
	require.True(t, isOpenAIGPT6Model("gpt-6.3-astra"))
	require.True(t, isOpenAICodexImageInputModel("gpt-6.3-astra"))
	require.Equal(t, "gpt-6.3-astra", normalizeKnownOpenAICodexModel("gpt-6.3-astra"))
	require.Equal(t, "gpt-6.3-astra", normalizeKnownOpenAICodexModel("openai/gpt-6.3-astra-2026-12-01"))

	pricingSvc := &PricingService{pricingData: map[string]*LiteLLMModelPricing{}}
	pricing := pricingSvc.GetModelPricing("gpt-6.3-astra")
	require.NotNil(t, pricing)
	require.Equal(t, openAIGPT6AstraFallbackPricing.InputCostPerToken, pricing.InputCostPerToken)
	require.Equal(t, openAIGPT6AstraFallbackPricing.OutputCostPerToken, pricing.OutputCostPerToken)
}
