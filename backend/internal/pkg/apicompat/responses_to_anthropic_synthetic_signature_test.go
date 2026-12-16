// FORK: Responses 桥出站 anthropic 的空 thinking 签名补合成签名用例。

package apicompat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesToAnthropic_SyntheticThinkingSignatureBackfill(t *testing.T) {
	t.Run("empty encrypted_content gets synthetic signature", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_sig_backfill",
			Status: "completed",
			Output: []ResponsesOutput{
				{
					Type:    "reasoning",
					Summary: []ResponsesSummary{{Type: "summary_text", Text: "plan"}},
				},
				{
					Type:    "message",
					Content: []ResponsesContentPart{{Type: "output_text", Text: "answer"}},
				},
			},
		}

		out := ResponsesToAnthropic(resp, "deepseek-v4")
		require.Len(t, out.Content, 2)
		assert.Equal(t, "thinking", out.Content[0].Type)
		assert.Equal(t, "plan", out.Content[0].Thinking)
		assert.Equal(t, responsesBridgeSyntheticThinkingSignature, out.Content[0].Signature)
		assert.Equal(t, "sub2api-native-thought-v1", out.Content[0].Signature)
	})

	t.Run("existing encrypted_content is kept", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_sig_real",
			Status: "completed",
			Output: []ResponsesOutput{
				{
					Type:             "reasoning",
					EncryptedContent: "real-encrypted-content",
					Summary:          []ResponsesSummary{{Type: "summary_text", Text: "plan"}},
				},
				{
					Type:    "message",
					Content: []ResponsesContentPart{{Type: "output_text", Text: "answer"}},
				},
			},
		}

		out := ResponsesToAnthropic(resp, "gpt-5.2")
		require.Len(t, out.Content, 2)
		assert.Equal(t, "thinking", out.Content[0].Type)
		assert.Equal(t, "real-encrypted-content", out.Content[0].Signature)
	})

	t.Run("empty reasoning item produces no thinking block", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_sig_empty",
			Status: "completed",
			Output: []ResponsesOutput{
				{Type: "reasoning"},
				{
					Type:    "message",
					Content: []ResponsesContentPart{{Type: "output_text", Text: "answer"}},
				},
			},
		}

		out := ResponsesToAnthropic(resp, "deepseek-v4")
		require.Len(t, out.Content, 1)
		assert.Equal(t, "text", out.Content[0].Type)
		assert.Equal(t, "answer", out.Content[0].Text)
	})
}

func TestResponsesEventToAnthropicEvents_SyntheticThinkingSignatureBackfill(t *testing.T) {
	t.Run("empty encrypted_content emits synthetic signature_delta before stop", func(t *testing.T) {
		events := feedResponsesEvents(
			responsesCreated(),
			&ResponsesStreamEvent{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			&ResponsesStreamEvent{
				Type:        "response.reasoning_summary_text.delta",
				OutputIndex: 0,
				Delta:       "thinking...",
			},
			&ResponsesStreamEvent{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			&ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}},
		)

		requireAnthropicBlockLifecycle(t, events)

		deltaIdx, stopIdx := -1, -1
		for i, event := range events {
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "signature_delta" {
				deltaIdx = i
				assert.Equal(t, responsesBridgeSyntheticThinkingSignature, event.Delta.Signature)
			}
			if event.Type == "content_block_stop" && stopIdx == -1 {
				stopIdx = i
			}
		}
		require.NotEqual(t, -1, deltaIdx, "thinking block close must emit signature_delta")
		require.NotEqual(t, -1, stopIdx, "thinking block must be stopped")
		assert.Less(t, deltaIdx, stopIdx, "signature_delta must precede content_block_stop")
	})

	t.Run("real encrypted_content keeps real signature", func(t *testing.T) {
		events := feedResponsesEvents(
			responsesCreated(),
			&ResponsesStreamEvent{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			&ResponsesStreamEvent{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning", EncryptedContent: "real-stream-sig"},
			},
			&ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}},
		)

		requireAnthropicBlockLifecycle(t, events)

		var signatures []string
		for _, event := range events {
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "signature_delta" {
				signatures = append(signatures, event.Delta.Signature)
			}
		}
		require.Equal(t, []string{"real-stream-sig"}, signatures)
	})
}
