//go:build unit

// FORK: Anthropic stop_sequences 映射到 Responses stop 的开关用例。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnthropicToResponsesWithOptions_MapStopSequencesToStop(t *testing.T) {
	newReq := func(stopSeqs ...string) *AnthropicRequest {
		return &AnthropicRequest{
			Model:     "gpt-5.5",
			MaxTokens: 64,
			Messages:  []AnthropicMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			StopSeqs:  stopSeqs,
		}
	}

	t.Run("enabled maps array", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("END", "STOP"), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		require.JSONEq(t, `["END","STOP"]`, string(out.Stop))
	})

	t.Run("enabled maps single element as array", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("END"), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		require.JSONEq(t, `["END"]`, string(out.Stop))
	})

	t.Run("enabled skips empty slice", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq(), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		require.Empty(t, out.Stop)
	})

	t.Run("enabled skips empty strings only", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("", ""), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		require.Empty(t, out.Stop)
	})

	t.Run("enabled drops empty strings", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("", "END"), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		require.JSONEq(t, `["END"]`, string(out.Stop))
	})

	t.Run("enabled serializes stop on wire", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("END", "STOP"), AnthropicToResponsesOptions{
			MapStopSequencesToStop: true,
		})
		require.NoError(t, err)
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		var decoded struct {
			Stop []string `json:"stop"`
		}
		require.NoError(t, json.Unmarshal(wire, &decoded))
		require.Equal(t, []string{"END", "STOP"}, decoded.Stop)
	})

	t.Run("disabled by default does not map", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq("END", "STOP"), AnthropicToResponsesOptions{})
		require.NoError(t, err)
		require.Empty(t, out.Stop)
		wire, err := json.Marshal(out)
		require.NoError(t, err)
		require.NotContains(t, string(wire), `"stop"`)
	})

	t.Run("disabled leaves unset stop untouched", func(t *testing.T) {
		out, err := AnthropicToResponsesWithOptions(newReq(), AnthropicToResponsesOptions{})
		require.NoError(t, err)
		require.Empty(t, out.Stop)
	})
}
