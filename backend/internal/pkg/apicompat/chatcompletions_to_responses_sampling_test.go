// FORK: Chat→Responses 转换对带供应商前缀模型名的 temperature/top_p 推理门控回归测试。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsToResponses_PrefixedReasoningModelStripsSampling(t *testing.T) {
	temperature, topP := 0.4, 0.8
	for _, model := range []string{"openai/gpt-5.4", "openai/gpt-6-astra", "  OpenAI/GPT-5.4  "} {
		t.Run(model, func(t *testing.T) {
			out, err := ChatCompletionsToResponses(&ChatCompletionsRequest{
				Model:       model,
				Messages:    []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
				Temperature: &temperature,
				TopP:        &topP,
			})
			require.NoError(t, err)
			require.Nil(t, out.Temperature, "带前缀推理模型必须剥离 temperature：%s", model)
			require.Nil(t, out.TopP, "带前缀推理模型必须剥离 top_p：%s", model)
			raw, err := json.Marshal(out)
			require.NoError(t, err)
			require.NotContains(t, string(raw), `"temperature"`)
			require.NotContains(t, string(raw), `"top_p"`)
		})
	}
}

func TestChatCompletionsToResponses_PrefixedSamplingAllowedModelsKeepSampling(t *testing.T) {
	temperature, topP := 0.4, 0.8
	for _, tc := range []struct {
		model  string
		effort string
	}{
		{model: "openai/gpt-6-sol", effort: "none"},
		{model: "openai/gpt-6-luna", effort: "none"},
		{model: "openai/gpt-4.1"},
		{model: "anthropic/claude-sonnet-4-6"},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			out, err := ChatCompletionsToResponses(&ChatCompletionsRequest{
				Model:           tc.model,
				ReasoningEffort: tc.effort,
				Messages:        []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
				Temperature:     &temperature,
				TopP:            &topP,
			})
			require.NoError(t, err)
			require.NotNil(t, out.Temperature, "应保留 temperature：%s", tc.model)
			require.InDelta(t, temperature, *out.Temperature, 1e-9)
			require.NotNil(t, out.TopP, "应保留 top_p：%s", tc.model)
			require.InDelta(t, topP, *out.TopP, 1e-9)
		})
	}
}

func TestGPT6ChatSamplingParamsAllowedHandlesProviderPrefix(t *testing.T) {
	for _, tc := range []struct {
		model  string
		effort string
		want   bool
	}{
		{model: "openai/gpt-5.4", effort: "high", want: false},
		{model: "openai/gpt-6-astra", want: false},
		{model: "openai/gpt-6-sol", effort: "none", want: true},
		{model: "openai/gpt-6-sol", effort: "high", want: false},
		{model: "openai/gpt-4.1", want: true},
		{model: "gpt-5.4", want: false},
		{model: "gpt-4.1", want: true},
	} {
		if got := ChatSamplingParamsAllowed(tc.model, tc.effort); got != tc.want {
			t.Errorf("ChatSamplingParamsAllowed(%q, %q) = %v, want %v", tc.model, tc.effort, got, tc.want)
		}
	}
}
