// FORK: R→M 流式空 thinking 块不补合成签名、有正文或真签名才发 signature_delta 的用例。

package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func signatureDeltaEvents(events []AnthropicStreamEvent) []AnthropicStreamEvent {
	var out []AnthropicStreamEvent
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "signature_delta" {
			out = append(out, evt)
		}
	}
	return out
}

func TestResponsesEventToAnthropic_EmptyThinkingNoSyntheticSignature(t *testing.T) {
	completed := &ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}}

	t.Run("no delta and no encrypted_content emits no signature_delta", func(t *testing.T) {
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
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			completed,
		)
		requireAnthropicBlockLifecycle(t, events)
		require.Empty(t, signatureDeltaEvents(events), "空正文且无真签名的 thinking 块不得补合成签名")

		stopSeen := false
		for _, evt := range events {
			if evt.Type == "content_block_stop" {
				stopSeen = true
			}
		}
		require.True(t, stopSeen, "thinking 块仍应按上游事件关闭")
	})

	for _, deltaType := range []string{"response.reasoning_summary_text.delta", "response.reasoning_text.delta"} {
		t.Run("whitespace-only "+deltaType+" emits no signature_delta", func(t *testing.T) {
			events := feedResponsesEvents(
				responsesCreated(),
				&ResponsesStreamEvent{
					Type:        "response.output_item.added",
					OutputIndex: 0,
					Item:        &ResponsesOutput{Type: "reasoning"},
				},
				&ResponsesStreamEvent{
					Type:        deltaType,
					OutputIndex: 0,
					Delta:       "  \n",
				},
				&ResponsesStreamEvent{
					Type:        "response.output_item.done",
					OutputIndex: 0,
					Item:        &ResponsesOutput{Type: "reasoning"},
				},
				completed,
			)
			requireAnthropicBlockLifecycle(t, events)
			require.Empty(t, signatureDeltaEvents(events), "仅空白 thinking 正文不得补合成签名")
		})

		t.Run(deltaType+" non-whitespace emits synthetic signature before stop", func(t *testing.T) {
			events := feedResponsesEvents(
				responsesCreated(),
				&ResponsesStreamEvent{
					Type:        "response.output_item.added",
					OutputIndex: 0,
					Item:        &ResponsesOutput{Type: "reasoning"},
				},
				&ResponsesStreamEvent{
					Type:        deltaType,
					OutputIndex: 0,
					Delta:       "useful reasoning",
				},
				&ResponsesStreamEvent{
					Type:        "response.output_item.done",
					OutputIndex: 0,
					Item:        &ResponsesOutput{Type: "reasoning"},
				},
				completed,
			)
			requireAnthropicBlockLifecycle(t, events)

			sigs := signatureDeltaEvents(events)
			require.Len(t, sigs, 1, "有非空白思考正文时必须补合成签名")
			require.Equal(t, responsesBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)
			require.NotNil(t, sigs[0].Index)
			require.Equal(t, 0, *sigs[0].Index)

			sigPos, stopPos := -1, -1
			for i, evt := range events {
				if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "signature_delta" {
					sigPos = i
				}
				if evt.Type == "content_block_stop" && evt.Index != nil && *evt.Index == 0 {
					stopPos = i
				}
			}
			require.NotEqual(t, -1, sigPos)
			require.NotEqual(t, -1, stopPos)
			require.Less(t, sigPos, stopPos, "signature_delta 必须位于 content_block_stop 之前")
		})
	}

	t.Run("real encrypted_content without body keeps real signature", func(t *testing.T) {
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
			completed,
		)
		requireAnthropicBlockLifecycle(t, events)
		sigs := signatureDeltaEvents(events)
		require.Len(t, sigs, 1, "真实加密签名即使无正文也必须保留")
		require.Equal(t, "real-stream-sig", sigs[0].Delta.Signature)
	})
}
