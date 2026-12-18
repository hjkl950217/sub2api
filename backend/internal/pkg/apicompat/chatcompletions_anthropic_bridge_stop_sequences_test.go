// FORK: M→C 直桥把 Anthropic stop_sequences 映射为 Chat Completions stop 的用例。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicToChatCompletionsRequest_MapsStopSequencesToStop(t *testing.T) {
	base := func(stop []string) *AnthropicRequest {
		return &AnthropicRequest{
			Model:     "gpt-5.4",
			MaxTokens: 64,
			StopSeqs:  stop,
			Messages:  []AnthropicMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		}
	}

	t.Run("two stop sequences", func(t *testing.T) {
		out, err := AnthropicToChatCompletionsRequest(base([]string{"END", "STOP"}))
		require.NoError(t, err)
		require.Equal(t, `["END","STOP"]`, string(out.Stop))
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, `["END","STOP"]`, gjson.GetBytes(wire, "stop").Raw)
	})

	t.Run("empty strings filtered out", func(t *testing.T) {
		out, err := AnthropicToChatCompletionsRequest(base([]string{"", "END"}))
		require.NoError(t, err)
		require.Equal(t, `["END"]`, string(out.Stop))
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		require.Equal(t, `["END"]`, gjson.GetBytes(wire, "stop").Raw)
	})

	t.Run("only empty strings omits stop", func(t *testing.T) {
		out, err := AnthropicToChatCompletionsRequest(base([]string{"", ""}))
		require.NoError(t, err)
		require.Empty(t, out.Stop)
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(wire, "stop").Exists(), "过滤后为空不得写 stop: %s", string(wire))
	})

	t.Run("absent stop_sequences omits stop", func(t *testing.T) {
		out, err := AnthropicToChatCompletionsRequest(base(nil))
		require.NoError(t, err)
		require.Empty(t, out.Stop)
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(wire, "stop").Exists(), "未带 stop_sequences 不得写 stop: %s", string(wire))
	})
}
