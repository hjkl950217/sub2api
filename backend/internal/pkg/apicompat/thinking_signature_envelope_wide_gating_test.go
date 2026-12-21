package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 非 adaptive 的 Claude 模型返回的真签名也要经 anthropic-thinking-v1: 信封往返，
// 解码侧不能再限定 5 个 adaptive 模型。
func TestThinkingSignatureEnvelopeWideGating_NonAdaptiveSignedRoundTrip(t *testing.T) {
	models := []string{
		"claude-opus-4-6",
		"claude-opus-4-7",
		"claude-opus-4-8",
		"claude-sonnet-4-6",
		"claude-sonnet-5",
		"claude-haiku-4-5",
	}
	blocks := []AnthropicContentBlock{
		{Type: "thinking", Thinking: "plan", Signature: "real-upstream-signature"},
		{Type: "redacted_thinking", Data: "real-redacted-data"},
	}
	for _, model := range models {
		for _, block := range blocks {
			t.Run(model+"/"+block.Type, func(t *testing.T) {
				response := AnthropicToResponsesResponse(&AnthropicResponse{
					Model: model,
					Content: []AnthropicContentBlock{
						block,
						{Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: json.RawMessage(`{}`)},
					},
				})
				require.Len(t, response.Output, 2)
				require.Contains(t, response.Output[0].EncryptedContent, anthropicThinkingEnvelopePrefix)

				raw, err := json.Marshal(response.Output)
				require.NoError(t, err)
				var items []ResponsesInputItem
				require.NoError(t, json.Unmarshal(raw, &items))
				items = append(items, ResponsesInputItem{Type: "function_call_output", CallID: response.Output[1].CallID, Output: "ok"})
				raw, err = json.Marshal(items)
				require.NoError(t, err)

				converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: model, Input: raw})
				require.NoError(t, err)
				// 历史从 assistant/function_call 起头时，ResponsesToAnthropicRequest 按 Anthropic
				// 首条必须为 user 的不变量前置一条 user 占位消息。
				require.Len(t, converted.Messages, 3)
				require.Equal(t, "user", converted.Messages[0].Role)
				var got []AnthropicContentBlock
				require.NoError(t, json.Unmarshal(converted.Messages[1].Content, &got))
				require.Len(t, got, 2)
				require.Equal(t, block, got[0])
				require.Equal(t, "tool_use", got[1].Type)
			})
		}
	}
}

// 空签名 thinking 块（国产上游无真签名）不封信封，非流式只出 summary。
func TestThinkingSignatureEnvelopeWideGating_EmptySignatureNotEnveloped(t *testing.T) {
	for _, model := range []string{"claude-opus-4-6", "glm-4.6"} {
		t.Run(model, func(t *testing.T) {
			response := AnthropicToResponsesResponse(&AnthropicResponse{
				Model:   model,
				Content: []AnthropicContentBlock{{Type: "thinking", Thinking: "visible summary"}},
			})
			require.Len(t, response.Output, 1)
			require.Equal(t, "reasoning", response.Output[0].Type)
			require.Empty(t, response.Output[0].EncryptedContent)
			require.Equal(t, []ResponsesSummary{{Type: "summary_text", Text: "visible summary"}}, response.Output[0].Summary)
		})
	}
}

// 流式非 adaptive 模型：签名 delta 仍进信封，往返还原出原始 thinking 块。
func TestThinkingSignatureEnvelopeWideGating_NonAdaptiveStreamRoundTrip(t *testing.T) {
	for _, model := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-8", "claude-sonnet-5"} {
		t.Run(model, func(t *testing.T) {
			state := NewAnthropicEventToResponsesState()
			index := 0
			var doneItem *ResponsesOutput
			for _, step := range []*AnthropicStreamEvent{
				{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: model}},
				{Type: "content_block_start", Index: &index, ContentBlock: &AnthropicContentBlock{Type: "thinking"}},
				{Type: "content_block_delta", Index: &index, Delta: &AnthropicDelta{Type: "thinking_delta", Thinking: "plan"}},
				{Type: "content_block_delta", Index: &index, Delta: &AnthropicDelta{Type: "signature_delta", Signature: "real-"}},
				{Type: "content_block_delta", Index: &index, Delta: &AnthropicDelta{Type: "signature_delta", Signature: "stream-sig"}},
				{Type: "content_block_stop", Index: &index},
				{Type: "message_stop"},
			} {
				for _, event := range AnthropicEventToResponsesEvents(step, state) {
					if event.Type == "response.output_item.done" && event.Item != nil && event.Item.Type == "reasoning" {
						item := *event.Item
						doneItem = &item
					}
				}
			}
			require.True(t, state.PreserveThinkingSignatures)
			require.NotNil(t, doneItem)
			require.Contains(t, doneItem.EncryptedContent, anthropicThinkingEnvelopePrefix)

			raw, err := json.Marshal([]ResponsesOutput{*doneItem})
			require.NoError(t, err)
			var items []ResponsesInputItem
			require.NoError(t, json.Unmarshal(raw, &items))
			raw, err = json.Marshal(items)
			require.NoError(t, err)

			converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: model, Input: raw})
			require.NoError(t, err)
			// 历史只有 assistant 时前置一条 user 占位消息。
			require.Len(t, converted.Messages, 2)
			require.Equal(t, "user", converted.Messages[0].Role)
			var blocks []AnthropicContentBlock
			require.NoError(t, json.Unmarshal(converted.Messages[1].Content, &blocks))
			require.Len(t, blocks, 1)
			require.Equal(t, AnthropicContentBlock{Type: "thinking", Thinking: "plan", Signature: "real-stream-sig"}, blocks[0])
		})
	}
}

// 流式非 adaptive 模型：空签名 thinking 块不封信封。
func TestThinkingSignatureEnvelopeWideGating_UnsignedStreamNotEnveloped(t *testing.T) {
	for _, model := range []string{"claude-opus-4-6", "glm-4.6"} {
		t.Run(model, func(t *testing.T) {
			state := NewAnthropicEventToResponsesState()
			index := 0
			var doneItem *ResponsesOutput
			for _, step := range []*AnthropicStreamEvent{
				{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: model}},
				{Type: "content_block_start", Index: &index, ContentBlock: &AnthropicContentBlock{Type: "thinking"}},
				{Type: "content_block_delta", Index: &index, Delta: &AnthropicDelta{Type: "thinking_delta", Thinking: "国产思考"}},
				{Type: "content_block_stop", Index: &index},
				{Type: "message_stop"},
			} {
				for _, event := range AnthropicEventToResponsesEvents(step, state) {
					if event.Type == "response.output_item.done" && event.Item != nil && event.Item.Type == "reasoning" {
						item := *event.Item
						doneItem = &item
					}
				}
			}
			require.NotNil(t, doneItem)
			require.Empty(t, doneItem.EncryptedContent)
			require.Equal(t, []ResponsesSummary{{Type: "summary_text", Text: "国产思考"}}, doneItem.Summary)
		})
	}
}

// 原 5 个 adaptive 模型行为不变（签名信封发出与解码回原块）。
func TestThinkingSignatureEnvelopeWideGating_AdaptiveModelsUnchanged(t *testing.T) {
	models := []string{
		"claude-opus-5-5",
		"claude-sonnet-5-5",
		"claude-haiku-5-5",
		"claude-fable-5-2",
		"claude-mythos-5-2",
	}
	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			block := AnthropicContentBlock{Type: "thinking", Thinking: "plan", Signature: "adaptive-sig"}
			response := AnthropicToResponsesResponse(&AnthropicResponse{
				Model:   model,
				Content: []AnthropicContentBlock{block},
			})
			require.Len(t, response.Output, 1)
			require.Contains(t, response.Output[0].EncryptedContent, anthropicThinkingEnvelopePrefix)

			raw, err := json.Marshal(response.Output)
			require.NoError(t, err)
			var items []ResponsesInputItem
			require.NoError(t, json.Unmarshal(raw, &items))
			raw, err = json.Marshal(items)
			require.NoError(t, err)

			converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: model, Input: raw})
			require.NoError(t, err)
			// 历史只有 assistant 时前置一条 user 占位消息。
			require.Len(t, converted.Messages, 2)
			require.Equal(t, "user", converted.Messages[0].Role)
			var blocks []AnthropicContentBlock
			require.NoError(t, json.Unmarshal(converted.Messages[1].Content, &blocks))
			require.Len(t, blocks, 1)
			require.Equal(t, block, blocks[0])

			state := NewAnthropicEventToResponsesState()
			index := 0
			var doneItem *ResponsesOutput
			for _, step := range []*AnthropicStreamEvent{
				{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: model}},
				{Type: "content_block_start", Index: &index, ContentBlock: &AnthropicContentBlock{Type: "thinking"}},
				{Type: "content_block_delta", Index: &index, Delta: &AnthropicDelta{Type: "signature_delta", Signature: "adaptive-stream-sig"}},
				{Type: "content_block_stop", Index: &index},
			} {
				for _, event := range AnthropicEventToResponsesEvents(step, state) {
					if event.Type == "response.output_item.done" && event.Item != nil && event.Item.Type == "reasoning" {
						item := *event.Item
						doneItem = &item
					}
				}
			}
			require.True(t, state.PreserveThinkingSignatures)
			require.NotNil(t, doneItem)
			require.Contains(t, doneItem.EncryptedContent, anthropicThinkingEnvelopePrefix)
		})
	}
}
