package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestNormalizeCodexInputModalitiesPreservesAudio(t *testing.T) {
	t.Parallel()

	require.Equal(
		t,
		[]string{"text", "image", "audio"},
		normalizeCodexInputModalities([]string{"text", "Image", "AUDIO", "video", "pdf", "audio"}),
	)
	require.Equal(
		t,
		[]string{"text", "image", "audio"},
		ensureCodexInputModalitiesInclude([]string{"text", "image", "audio"}, "text", "image"),
	)
	require.Equal(
		t,
		[]string{"text", "image", "audio"},
		ensureCodexInputModalitiesInclude([]string{"text", "audio"}, "text", "image"),
	)
	require.Equal(
		t,
		[]string{"text", "image"},
		ensureCodexInputModalitiesInclude([]string{"text"}, "text", "image"),
	)
}

func TestCodexAudioInputUsesAccountCapabilities(t *testing.T) {
	t.Parallel()
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	require.True(t, accountCodexModelSupportsAudioInput(account, "gpt-6.3-astra", nil))
	require.False(t, accountCodexModelSupportsAudioInput(account, "gpt-6.3-astra", []string{"text", "image"}))
	require.False(t, accountCodexModelSupportsAudioInput(account, "gpt-6.2-sol", nil))
	require.True(t, accountCodexModelSupportsAudioInput(account, "gpt-6.2-sol", []string{"text", "image", "audio"}))
}

func TestCodexModelsManifestPreservesAudioModality(t *testing.T) {
	t.Parallel()

	const groupID int64 = 785
	account := Account{
		ID:          10,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
	}
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-6-astra": {
				ID:              "gpt-6-astra",
				InputModalities: []string{"text", "image", "audio"},
			},
			"gpt-6.3-astra": {
				ID:              "gpt-6.3-astra",
				InputModalities: []string{"text", "image", "audio"},
			},
		},
	})

	svc := &GatewayService{accountRepo: codexModelsVisibilityAccountRepo{
		byGroup: map[int64][]Account{groupID: {account}},
	}}

	body, err := svc.BuildCodexModelsManifestForGroup(
		context.Background(),
		&Group{ID: groupID, Platform: PlatformOpenAI},
		"",
		[]string{"gpt-6-astra", "gpt-6.3-astra"},
	)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, body)
	require.Len(t, models, 2)
	require.Equal(t, []any{"text", "image", "audio"}, models[0]["input_modalities"])
	require.Equal(t, []any{"text", "image", "audio"}, models[1]["input_modalities"])

	completed, err := completeAPIKeyCodexModelsManifestMetadata(body, true, &account)
	require.NoError(t, err)
	completedModels := decodeCodexManifestModels(t, completed)
	require.Len(t, completedModels, 2)
	require.Equal(t, []any{"text", "image", "audio"}, completedModels[0]["input_modalities"])
	require.Equal(t, true, completedModels[0]["supports_image_detail_original"])
	require.Equal(t, []any{"text", "image", "audio"}, completedModels[1]["input_modalities"])
}

func TestApplyCodexOAuthTransformNormalizesInputAudio(t *testing.T) {
	t.Parallel()

	reqBody := map[string]any{
		"model": "gpt-6.3-astra",
		"input": []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": "listen"},
					map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64,UklGRg=="},
					map[string]any{
						"type": "input_audio",
						"input_audio": map[string]any{
							"data":   "SUQzAw==",
							"format": "mp3",
						},
					},
					map[string]any{"type": "input_audio", "file_id": "file_audio_9"},
				},
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_audio_1",
				"output": []any{
					map[string]any{
						"type": "input_audio",
						"input_audio": map[string]any{
							"data":   "T2dnUw==",
							"format": "ogg",
						},
					},
				},
			},
		},
	}

	applyCodexOAuthTransform(reqBody, true, false)

	encoded, err := json.Marshal(reqBody)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	input := decoded["input"].([]any)
	require.Len(t, input, 2)

	msgContent := input[0].(map[string]any)["content"].([]any)
	require.Len(t, msgContent, 4)

	nativePart := msgContent[1].(map[string]any)
	require.Equal(t, "input_audio", nativePart["type"])
	require.Equal(t, "data:audio/wav;base64,UklGRg==", nativePart["audio_url"])

	convertedPart := msgContent[2].(map[string]any)
	require.Equal(t, "input_audio", convertedPart["type"])
	require.Equal(t, "data:audio/mpeg;base64,SUQzAw==", convertedPart["audio_url"])
	require.NotContains(t, convertedPart, "input_audio")

	filePart := msgContent[3].(map[string]any)
	require.Equal(t, "input_audio", filePart["type"])
	require.Equal(t, "file_audio_9", filePart["file_id"])

	toolOutput := input[1].(map[string]any)["output"].([]any)
	require.Len(t, toolOutput, 1)
	toolAudio := toolOutput[0].(map[string]any)
	require.Equal(t, "input_audio", toolAudio["type"])
	require.Equal(t, "data:audio/ogg;base64,T2dnUw==", toolAudio["audio_url"])
	require.NotContains(t, toolAudio, "input_audio")
}

func TestSanitizeEmptyBase64InputAudioInOpenAIBody(t *testing.T) {
	t.Parallel()

	body, changed, err := sanitizeEmptyBase64InputImagesInOpenAIBody([]byte(`{
		"model":"gpt-6.3-astra",
		"stream":true,
		"input":[
			{"role":"user","content":[
				{"type":"input_text","text":"Listen"},
				{"type":"input_audio","audio_url":"data:audio/wav;base64,   "},
				{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}
			]}
		]
	}`))
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{
		"model":"gpt-6.3-astra",
		"stream":true,
		"input":[
			{"role":"user","content":[
				{"type":"input_text","text":"Listen"},
				{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}
			]}
		]
	}`, string(body))
}

func TestSummarizeOpenAIWSInputIncludesAudio(t *testing.T) {
	t.Parallel()

	textOnly := summarizeOpenAIWSInput([]any{
		map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": "hello"},
			},
		},
	})
	require.Equal(t, "items=1,text_chars=5,image_data_urls=0,image_data_url_chars=0,image_remote_urls=0", textOnly)

	withAudio := summarizeOpenAIWSInput([]any{
		map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": "hi"},
				map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64,UklGRg=="},
				map[string]any{"type": "input_audio", "file_id": "file_audio_1"},
			},
		},
	})
	require.Contains(t, withAudio, "audio_data_urls=1")
	require.Contains(t, withAudio, "audio_file_ids=1")
	require.NotContains(t, withAudio, "UklGRg==")
}

func TestEstimateOpenAIInputAudioTextStripsBase64Payload(t *testing.T) {
	t.Parallel()

	hugePayload := "data:audio/wav;base64," + strings.Repeat("A", 10000)
	got := estimateOpenAIInputAudioText(apicompat.ResponsesContentPart{
		Type:     "input_audio",
		AudioURL: hugePayload,
	})
	require.Equal(t, "data:audio/wav;base64", got)

	require.Equal(t, "file_audio_7", estimateOpenAIInputAudioText(apicompat.ResponsesContentPart{
		Type:   "input_audio",
		FileID: "file_audio_7",
	}))
	require.Equal(t, "input_audio:mp3", estimateOpenAIInputAudioText(apicompat.ResponsesContentPart{
		Type:       "input_audio",
		InputAudio: &apicompat.ChatInputAudio{Data: "SUQzAw==", Format: "mp3"},
	}))
}
