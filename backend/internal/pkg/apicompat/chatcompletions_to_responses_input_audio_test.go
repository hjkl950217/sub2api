package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Responses 协议没有 input_audio，也不接受 data:audio 伪装成的 input_image：
// Chat → Responses 转换应直接丢弃该分片，而不是把它伪装成 input_image。
func TestChatCompletionsToResponsesDropsInputAudio(t *testing.T) {
	var req ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model":"gemini-3.7-flash-high",
		"messages":[{"role":"user","content":[
			{"type":"text","text":"Transcribe this audio:"},
			{"type":"input_audio","input_audio":{"data":"QUJD","format":"ogg"}}
		]}]
	}`), &req))

	out, err := ChatCompletionsToResponses(&req)
	require.NoError(t, err)
	input := string(out.Input)
	require.NotContains(t, input, `"type":"input_image"`)
	require.NotContains(t, input, `data:audio/`)
	require.Contains(t, input, `"text":"Transcribe this audio:"`)
}

func TestChatCompletionsToResponsesSkipsEmptyInputAudio(t *testing.T) {
	var req ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model":"gemini-3.7-flash-high",
		"messages":[{"role":"user","content":[
			{"type":"text","text":"hi"},
			{"type":"input_audio","input_audio":{"data":"","format":"ogg"}}
		]}]
	}`), &req))

	out, err := ChatCompletionsToResponses(&req)
	require.NoError(t, err)
	require.NotContains(t, string(out.Input), "input_image")
	require.NotContains(t, string(out.Input), "input_audio")
	require.NotContains(t, string(out.Input), "data:audio/")
}
