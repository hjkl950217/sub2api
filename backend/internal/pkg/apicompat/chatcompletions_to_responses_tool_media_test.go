package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// toolResultContent 是 Chat 工具结果里「文本 + 图片」的典型形态，也是
// C→R 转换曾经把图片丢掉、只剩 "(empty)" 的输入。
const toolResultContentWithImage = `[{"type":"text","text":"see image"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`

// outputFieldJSON 取序列化后 item 的 output 字段原始 JSON。
func outputFieldJSON(t *testing.T, item ResponsesInputItem) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(item)
	require.NoError(t, err)

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	output, ok := fields["output"]
	require.True(t, ok, "function_call_output 必须带 output 字段：%s", raw)
	return output
}

func TestChatToolToResponses_PartsWithImageBecomeOutputArray(t *testing.T) {
	items, err := chatToolToResponses(ChatMessage{
		Role:       "tool",
		ToolCallID: "call_1",
		Content:    json.RawMessage(toolResultContentWithImage),
	})
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "function_call_output", items[0].Type)
	require.Equal(t, "call_1", items[0].CallID)
	require.NotEmpty(t, items[0].outputRaw, "带图片的工具结果必须走 outputRaw")

	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(outputFieldJSON(t, items[0]), &parts))
	require.Equal(t, []ResponsesContentPart{
		{Type: "input_text", Text: "see image"},
		{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
	}, parts)
}

func TestChatToolToResponses_ImageOnlyOutputKeepsImage(t *testing.T) {
	items, err := chatToolToResponses(ChatMessage{
		Role:       "tool",
		ToolCallID: "call_1",
		Content:    json.RawMessage(`[{"type":"image_url","image_url":{"url":"https://example.com/chart.png"}}]`),
	})
	require.NoError(t, err)
	require.Len(t, items, 1)

	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(outputFieldJSON(t, items[0]), &parts))
	require.Equal(t, []ResponsesContentPart{
		{Type: "input_image", ImageURL: "https://example.com/chart.png"},
	}, parts)
	require.NotEqual(t, "(empty)", items[0].Output)
}

func TestChatToolToResponses_PlainTextOutputUnchanged(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "string", content: `"plain output"`, want: "plain output"},
		{name: "empty string", content: `""`, want: "(empty)"},
		{name: "text only parts", content: `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, want: "ab"},
		{name: "empty parts", content: `[]`, want: "(empty)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := chatToolToResponses(ChatMessage{
				Role:       "tool",
				ToolCallID: "call_1",
				Content:    json.RawMessage(tt.content),
			})
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Empty(t, items[0].outputRaw, "纯文本工具结果必须保持字符串 output")

			raw, err := json.Marshal(items[0])
			require.NoError(t, err)
			want, err := json.Marshal(map[string]any{
				"type":    "function_call_output",
				"call_id": "call_1",
				"output":  tt.want,
			})
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(raw))
		})
	}
}

func TestChatToolToResponses_PlainTextOutputBytesStable(t *testing.T) {
	items, err := chatToolToResponses(ChatMessage{
		Role:       "tool",
		ToolCallID: "call_1",
		Content:    json.RawMessage(`"plain output"`),
	})
	require.NoError(t, err)
	require.Len(t, items, 1)

	raw, err := json.Marshal(items[0])
	require.NoError(t, err)
	require.Equal(t, `{"type":"function_call_output","call_id":"call_1","output":"plain output"}`, string(raw))
}

func TestChatToolToResponses_UnusableImagePartDropped(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{
			name:    "empty url falls back to text",
			content: `[{"type":"text","text":"see image"},{"type":"image_url","image_url":{"url":""}}]`,
		},
		{
			name:    "empty base64 data falls back to empty",
			content: `[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := chatToolToResponses(ChatMessage{
				Role:       "tool",
				ToolCallID: "call_1",
				Content:    json.RawMessage(tt.content),
			})
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Empty(t, items[0].outputRaw, "没有可用图片时必须保持字符串 output")

			output := outputFieldJSON(t, items[0])
			require.NotEqual(t, byte('['), output[0], "output 不应是数组：%s", output)
			require.True(t, json.Valid(output), "output 必须是合法 JSON：%s", output)
		})
	}
}

func TestChatFunctionToResponses_PartsWithImageBecomeOutputArray(t *testing.T) {
	items, err := chatFunctionToResponses(ChatMessage{
		Role:    "function",
		Name:    "view_image",
		Content: json.RawMessage(toolResultContentWithImage),
	})
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "view_image", items[0].CallID)

	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(outputFieldJSON(t, items[0]), &parts))
	require.Equal(t, []ResponsesContentPart{
		{Type: "input_text", Text: "see image"},
		{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
	}, parts)
}

func TestChatCompletionsToResponses_ToolImageSurvivesRequestJSON(t *testing.T) {
	req := &ChatCompletionsRequest{
		Model: "gpt-4o",
		Messages: []ChatMessage{
			{
				Role: "assistant",
				ToolCalls: []ChatToolCall{{
					ID: "call_1", Type: "function",
					Function: ChatFunctionCall{Name: "view_image", Arguments: `{}`},
				}},
			},
			{Role: "tool", ToolCallID: "call_1", Content: json.RawMessage(toolResultContentWithImage)},
		},
	}

	resp, err := ChatCompletionsToResponses(req)
	require.NoError(t, err)

	var items []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(resp.Input, &items))

	var output json.RawMessage
	for _, item := range items {
		if string(item["type"]) == `"function_call_output"` {
			output = item["output"]
		}
	}
	require.NotNil(t, output)
	require.Equal(t, byte('['), output[0], "function_call_output.output 必须是数组：%s", output)

	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(output, &parts))
	require.Len(t, parts, 2)
	require.Equal(t, "input_image", parts[1].Type)
	require.Equal(t, "data:image/png;base64,AAAA", parts[1].ImageURL)
}

func TestResponsesInputItem_MarshalJSON(t *testing.T) {
	t.Run("string output bytes unchanged", func(t *testing.T) {
		var item ResponsesInputItem
		require.NoError(t, json.Unmarshal([]byte(`{"type":"function_call_output","call_id":"call_1","output":"ok"}`), &item))
		raw, err := json.Marshal(item)
		require.NoError(t, err)
		require.Equal(t, `{"type":"function_call_output","call_id":"call_1","output":"ok"}`, string(raw))
	})

	t.Run("array output round-trips", func(t *testing.T) {
		input := `{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"see image"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}`
		var item ResponsesInputItem
		require.NoError(t, json.Unmarshal([]byte(input), &item))
		require.NotEmpty(t, item.outputRaw)

		raw, err := json.Marshal(item)
		require.NoError(t, err)
		require.JSONEq(t, input, string(raw))
		require.Equal(t, byte('['), outputFieldJSON(t, item)[0])
	})

	t.Run("empty output stays omitted", func(t *testing.T) {
		item := ResponsesInputItem{Type: "function_call_output", CallID: "call_1"}
		raw, err := json.Marshal(item)
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"function_call_output","call_id":"call_1"}`, string(raw))
		require.NotContains(t, string(raw), `"output"`)
	})
}

func TestChatToolImageReachesAnthropicToolResult(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantText   string
		wantSource AnthropicImageSource
	}{
		{
			name:       "data uri with text",
			content:    `[{"type":"text","text":"chart"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`,
			wantText:   "chart",
			wantSource: AnthropicImageSource{Type: "base64", MediaType: "image/png", Data: "AAAA"},
		},
		{
			name:       "https url with text",
			content:    `[{"type":"text","text":"chart"},{"type":"image_url","image_url":{"url":"https://example.com/chart.png"}}]`,
			wantText:   "chart",
			wantSource: AnthropicImageSource{Type: "url", URL: "https://example.com/chart.png"},
		},
		{
			name:       "image only",
			content:    `[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`,
			wantSource: AnthropicImageSource{Type: "base64", MediaType: "image/png", Data: "AAAA"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &ChatCompletionsRequest{
				Model: "gpt-4o",
				Messages: []ChatMessage{
					{
						Role: "assistant",
						ToolCalls: []ChatToolCall{{
							ID: "call_img", Type: "function",
							Function: ChatFunctionCall{Name: "view_image", Arguments: `{}`},
						}},
					},
					{Role: "tool", ToolCallID: "call_img", Content: json.RawMessage(tt.content)},
				},
			}

			responsesReq, err := ChatCompletionsToResponses(req)
			require.NoError(t, err)
			anthropicReq, err := ResponsesToAnthropicRequest(responsesReq)
			require.NoError(t, err)
			requireAnthropicMessagesAreSendable(t, anthropicReq.Messages)

			var toolResult *AnthropicContentBlock
			for i := range anthropicReq.Messages {
				for _, block := range parseContentBlocks(anthropicReq.Messages[i].Content) {
					if block.Type == "tool_result" {
						found := block
						toolResult = &found
					}
				}
			}
			require.NotNil(t, toolResult, "工具结果必须转成 tool_result")
			require.Equal(t, "call_img", toolResult.ToolUseID)

			blocks := parseContentBlocks(toolResult.Content)
			wantParts := 1
			if tt.wantText != "" {
				wantParts = 2
			}
			require.Len(t, blocks, wantParts)
			if tt.wantText != "" {
				require.Equal(t, "text", blocks[0].Type)
				require.Equal(t, tt.wantText, blocks[0].Text)
			}
			image := blocks[wantParts-1]
			require.Equal(t, "image", image.Type)
			require.NotNil(t, image.Source)
			require.Equal(t, tt.wantSource.Type, image.Source.Type)
			require.Equal(t, tt.wantSource.MediaType, image.Source.MediaType)
			require.Equal(t, tt.wantSource.Data, image.Source.Data)
			require.Equal(t, tt.wantSource.URL, image.Source.URL)
		})
	}
}
