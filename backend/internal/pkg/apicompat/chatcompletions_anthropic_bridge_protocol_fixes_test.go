// FORK: M→C 直桥协议合规修复用例（非流式/流式 tool_use 输入与命名、refusal、
// file_id 图片与 document 块、多候选选择、stop_sequence 与 msg_ 前缀、参数归一化、
// late reasoning 与重复推理守卫边界、DeepSeek usage 缓存字段）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// M→C#1：非流式 tool_use.input 必须是合法 JSON 对象，非法/非对象 arguments 回退 {}。
func TestChatCompletionsResponseToAnthropic_ToolUseInputObjectValidation(t *testing.T) {
	cases := []struct {
		name      string
		arguments string
	}{
		{"invalid_truncated_json", `{"city":`},
		{"json_array", `[1,2]`},
		{"json_string", `"str"`},
		{"json_null", `null`},
		{"blank", "   "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &ChatCompletionsResponse{
				ID:    "chatcmpl_input",
				Model: "m",
				Choices: []ChatChoice{{
					Index: 0,
					Message: ChatMessage{
						Role: "assistant",
						ToolCalls: []ChatToolCall{{
							ID:       "call_1",
							Type:     "function",
							Function: ChatFunctionCall{Name: "get_weather", Arguments: tc.arguments},
						}},
					},
					FinishReason: "tool_calls",
				}},
			}
			out := ChatCompletionsResponseToAnthropic(resp, "m")
			require.Len(t, out.Content, 1)
			require.Equal(t, "tool_use", out.Content[0].Type)
			require.JSONEq(t, `{}`, string(out.Content[0].Input))
			raw, err := json.Marshal(out)
			require.NoError(t, err, "非法 arguments 不得让 AnthropicResponse 序列化失败")
			require.Contains(t, string(raw), `"input":{}`)
		})
	}

	t.Run("valid_object_preserved", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			ID:    "chatcmpl_input_ok",
			Model: "m",
			Choices: []ChatChoice{{
				Index: 0,
				Message: ChatMessage{
					Role: "assistant",
					ToolCalls: []ChatToolCall{{
						ID:       "call_1",
						Type:     "function",
						Function: ChatFunctionCall{Name: "get_weather", Arguments: `{"city":"SF"}`},
					}},
				},
				FinishReason: "tool_calls",
			}},
		}
		out := ChatCompletionsResponseToAnthropic(resp, "m")
		require.Len(t, out.Content, 1)
		require.JSONEq(t, `{"city":"SF"}`, string(out.Content[0].Input))
	})
}

// M→C#4：非流式 message.refusal 作为可见文本输出；content_filter 映射为 refusal。
func TestChatCompletionsResponseToAnthropic_RefusalBecomesVisibleText(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_refusal",
		Model: "m",
		Choices: []ChatChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Refusal: "I can't help with that."},
			FinishReason: "stop",
		}},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "m")
	require.Len(t, out.Content, 1)
	require.Equal(t, "text", out.Content[0].Type)
	require.Equal(t, "Refusal: I can't help with that.", out.Content[0].Text)
	require.Equal(t, "end_turn", AnthropicStopReasonString(out.StopReason))

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"text":"Refusal: I can't help with that."`)
}

func TestChatCompletionsResponseToAnthropic_ContentFilterMapsRefusal(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_cf2",
		Model: "m",
		Choices: []ChatChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Content: json.RawMessage(`"partial"`)},
			FinishReason: "content_filter",
		}},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "m")
	require.Equal(t, "refusal", AnthropicStopReasonString(out.StopReason))
}

// M→C#4：流式 delta.refusal 输出为 text_delta，content_filter 映射为 refusal。
func TestChatCompletionsChunkToAnthropicEvents_RefusalDeltaBecomesTextDelta(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"refusal":"I can't "}}]}`,
		`{"choices":[{"index":0,"delta":{"refusal":"help"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
	})
	assertStrictAnthropicBlockLifecycle(t, events)

	var visible string
	var stopReason string
	foundDelta := false
	for _, e := range events {
		if e.Type == "content_block_delta" && e.Delta != nil && e.Delta.Type == "text_delta" {
			visible += e.Delta.Text
		}
		if e.Type == "message_delta" {
			foundDelta = true
			stopReason = e.Delta.StopReason
		}
	}
	require.Equal(t, "I can't help", visible)
	require.True(t, foundDelta)
	require.Equal(t, "refusal", stopReason)
}

// R1-4：流式纯空白 refusal 与非流式 visibleOpenAIRefusal / 检测器一致，按空忽略，
// 不得产出 text 块或 text_delta。
func TestChatCompletionsChunkToAnthropicEvents_WhitespaceRefusalIgnored(t *testing.T) {
	t.Run("only_whitespace_refusal", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"refusal":"   "}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		assertStrictAnthropicBlockLifecycle(t, events)

		for _, e := range events {
			require.NotEqual(t, "content_block_start", e.Type, "纯空白 refusal 不得开启 content 块")
			if e.Type == "content_block_delta" && e.Delta != nil {
				require.NotEqual(t, "text_delta", e.Delta.Type, "纯空白 refusal 不得产出 text_delta")
			}
			if e.Type == "message_delta" {
				require.Equal(t, "end_turn", e.Delta.StopReason)
			}
		}
	})

	t.Run("whitespace_refusal_then_content", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"refusal":"  "}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"real"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		assertStrictAnthropicBlockLifecycle(t, events)

		var blockTypes []string
		var text string
		for _, e := range events {
			if e.Type == "content_block_start" && e.ContentBlock != nil {
				blockTypes = append(blockTypes, e.ContentBlock.Type)
			}
			if e.Type == "content_block_delta" && e.Delta != nil && e.Delta.Type == "text_delta" {
				text += e.Delta.Text
			}
		}
		require.Equal(t, []string{"text"}, blockTypes)
		require.Equal(t, "real", text, "只输出真实正文，空白 refusal 不得混入")
	})
}

// M→C#5：顶层 user 块的 image source.type=file(file_id) 与 document 块保留。
func TestAnthropicToChatCompletionsRequest_FileIDImageAndDocumentBlocks(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-4o",
		MaxTokens: 100,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"describe"},
				{"type":"image","source":{"type":"file","file_id":"f1"}},
				{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="},"title":"report.pdf"},
				{"type":"document","source":{"type":"file","file_id":"f2"},"title":"notes.pdf"}
			]`)},
		},
	}
	out, err := AnthropicToChatCompletionsRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	require.Equal(t, "user", out.Messages[0].Role)

	var parts []ChatContentPart
	require.NoError(t, json.Unmarshal(out.Messages[0].Content, &parts))
	require.Len(t, parts, 4)
	require.Equal(t, "text", parts[0].Type)
	require.Equal(t, "describe", parts[0].Text)
	require.Equal(t, "image_url", parts[1].Type)
	require.NotNil(t, parts[1].ImageURL)
	require.Equal(t, "f1", parts[1].ImageURL.FileID)
	require.Equal(t, "file", parts[2].Type)
	require.NotNil(t, parts[2].File)
	require.Equal(t, "data:application/pdf;base64,JVBERi0=", parts[2].File.FileData)
	require.Equal(t, "report.pdf", parts[2].File.Filename)
	require.Equal(t, "file", parts[3].Type)
	require.NotNil(t, parts[3].File)
	require.Equal(t, "f2", parts[3].File.FileID)
	require.Equal(t, "notes.pdf", parts[3].File.Filename)

	wire, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(wire), `"file_id":"f1"`)
	require.Contains(t, string(wire), `"file_data":"data:application/pdf;base64,JVBERi0="`)
}

// M→C#5：tool_result 内的 image file_id 与 document 块保留为媒体分片。
func TestAnthropicToChatCompletionsRequest_ToolResultFileIDImageAndDocument(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-4o",
		MaxTokens: 100,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"inspect"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"inspect","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"result"},{"type":"image","source":{"type":"file","file_id":"f_img"}},{"type":"document","source":{"type":"file","file_id":"f_doc"},"title":"spec.pdf"}]}]`)},
		},
	}
	out, err := AnthropicToChatCompletionsRequest(req)
	require.NoError(t, err)

	var gotImageFileIDs, gotFileIDs, gotFilenames []string
	var toolText string
	for _, m := range out.Messages {
		if m.Role == "tool" {
			require.Equal(t, "toolu_1", m.ToolCallID)
			toolText = string(m.Content)
		}
		if m.Role != "user" {
			continue
		}
		var parts []ChatContentPart
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			continue
		}
		for _, p := range parts {
			switch p.Type {
			case "image_url":
				if p.ImageURL != nil && p.ImageURL.FileID != "" {
					gotImageFileIDs = append(gotImageFileIDs, p.ImageURL.FileID)
				}
			case "file":
				if p.File != nil {
					gotFileIDs = append(gotFileIDs, p.File.FileID)
					gotFilenames = append(gotFilenames, p.File.Filename)
				}
			}
		}
	}
	require.Equal(t, `"result"`, toolText)
	require.Equal(t, []string{"f_img"}, gotImageFileIDs)
	require.Equal(t, []string{"f_doc"}, gotFileIDs)
	require.Equal(t, []string{"spec.pdf"}, gotFilenames)
}

// M→C#5：不支持的 document source 不静默丢弃，保留可读说明文本。
func TestAnthropicToChatCompletionsRequest_UnsupportedDocumentSourceKeepsText(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-4o",
		MaxTokens: 100,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`[{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"},"title":"a.pdf"}]`)},
		},
	}
	out, err := AnthropicToChatCompletionsRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	require.Equal(t, `"[document: a.pdf]"`, string(out.Messages[0].Content))
}

// M→C#8：tool_result 缺/空 tool_use_id 直接报错，不产出非法 role=tool 消息。
func TestAnthropicToChatCompletionsRequest_ToolResultRequiresToolUseID(t *testing.T) {
	cases := []struct {
		name       string
		toolResult string
	}{
		{"empty_id", `[{"type":"tool_result","tool_use_id":"","content":"sunny"}]`},
		{"missing_id", `[{"type":"tool_result","content":"sunny"}]`},
		{"whitespace_id", `[{"type":"tool_result","tool_use_id":"   ","content":"sunny"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &AnthropicRequest{
				Model:     "m",
				MaxTokens: 100,
				Messages: []AnthropicMessage{
					{Role: "user", Content: json.RawMessage(`"check weather"`)},
					{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"SF"}}]`)},
					{Role: "user", Content: json.RawMessage(tc.toolResult)},
				},
			}
			out, err := AnthropicToChatCompletionsRequest(req)
			require.Error(t, err)
			require.Nil(t, out)
			require.Contains(t, err.Error(), "tool_use_id")
		})
	}

	t.Run("valid_tool_use_id_unchanged", func(t *testing.T) {
		req := &AnthropicRequest{
			Model:     "m",
			MaxTokens: 100,
			Messages: []AnthropicMessage{
				{Role: "user", Content: json.RawMessage(`"check weather"`)},
				{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"SF"}}]`)},
				{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"sunny"}]`)},
			},
		}
		out, err := AnthropicToChatCompletionsRequest(req)
		require.NoError(t, err)
		var found bool
		for _, m := range out.Messages {
			if m.Role == "tool" {
				found = true
				require.Equal(t, "toolu_1", m.ToolCallID)
			}
		}
		require.True(t, found)
	})
}

// M→C#9：流式 nameless 工具调用不产出空 name 的 tool_use 块，stop_reason 不报 tool_use。
func TestChatCompletionsChunkToAnthropicEvents_NamelessToolCallDropped(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_anon","function":{"arguments":"{\"a\":1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	})
	assertStrictAnthropicBlockLifecycle(t, events)

	require.Empty(t, assembleToolUseBlocks(events))
	for _, e := range events {
		if e.Type == "content_block_start" && e.ContentBlock != nil {
			require.NotEqual(t, "tool_use", e.ContentBlock.Type, "nameless tool 不得产出 tool_use 块")
		}
		if e.Type == "message_delta" {
			require.Equal(t, "end_turn", e.Delta.StopReason)
		}
	}
}

// M→C#9：非流式 nameless tool_call 被丢弃，stop_reason 不为 tool_use。
func TestChatCompletionsResponseToAnthropic_NamelessToolCallDropped(t *testing.T) {
	for _, name := range []string{"", "   "} {
		t.Run("name_"+strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			resp := &ChatCompletionsResponse{
				ID:    "chatcmpl_anon",
				Model: "m",
				Choices: []ChatChoice{{
					Index: 0,
					Message: ChatMessage{
						Role:    "assistant",
						Content: json.RawMessage(`"ok"`),
						ToolCalls: []ChatToolCall{{
							ID:       "call_anon",
							Type:     "function",
							Function: ChatFunctionCall{Name: name, Arguments: `{"a":1}`},
						}},
					},
					FinishReason: "tool_calls",
				}},
			}
			out := ChatCompletionsResponseToAnthropic(resp, "m")
			for _, block := range out.Content {
				require.NotEqual(t, "tool_use", block.Type, "nameless tool_call 不得产出 tool_use 块")
			}
			require.Equal(t, "end_turn", AnthropicStopReasonString(out.StopReason))
		})
	}
}

// M→C#10：非流式按 choice.Index==0 选择候选；全部非 0 时回退首元素。
func TestChatCompletionsResponseToAnthropic_ChoiceIndexZero(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_multi",
		Model: "m",
		Choices: []ChatChoice{
			{Index: 1, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"B"`)}, FinishReason: "stop"},
			{Index: 0, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"A"`)}, FinishReason: "stop"},
		},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "m")
	require.Len(t, out.Content, 1)
	require.Equal(t, "A", out.Content[0].Text)

	t.Run("all_non_zero_falls_back_to_first", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			ID:    "chatcmpl_multi2",
			Model: "m",
			Choices: []ChatChoice{
				{Index: 1, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"B"`)}, FinishReason: "stop"},
				{Index: 2, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"C"`)}, FinishReason: "stop"},
			},
		}
		out := ChatCompletionsResponseToAnthropic(resp, "m")
		require.Len(t, out.Content, 1)
		require.Equal(t, "B", out.Content[0].Text)
	})
}

// M→C#11：stop_sequence 键（null）必须存在；message id 统一 msg_ 前缀；其它方向不变。
func TestChatCompletionsResponseToAnthropic_StopSequenceAndMessageIDFormat(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl-abc",
		Model: "m",
		Choices: []ChatChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Content: json.RawMessage(`"hi"`)},
			FinishReason: "stop",
		}},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "m")
	require.True(t, strings.HasPrefix(out.ID, "msg_"), "message id 必须 msg_ 前缀: %q", out.ID)

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"stop_sequence":null`)
	require.Contains(t, string(raw), `"id":"`+out.ID+`"`)

	t.Run("msg_prefix_preserved", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			ID:      "msg_existing",
			Choices: []ChatChoice{{Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"hi"`)}, FinishReason: "stop"}},
		}
		require.Equal(t, "msg_existing", ChatCompletionsResponseToAnthropic(resp, "m").ID)
	})

	t.Run("empty_id_generates_msg_prefix", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			Choices: []ChatChoice{{Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"hi"`)}, FinishReason: "stop"}},
		}
		out := ChatCompletionsResponseToAnthropic(resp, "m")
		require.True(t, strings.HasPrefix(out.ID, "msg_"), "空 id 兜底必须 msg_ 前缀: %q", out.ID)
	})

	t.Run("stream_message_delta_has_stop_sequence_null", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"id":"chatcmpl-stream","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		var sawStart, sawDelta bool
		for _, e := range events {
			raw, err := json.Marshal(e)
			require.NoError(t, err)
			switch e.Type {
			case "message_start":
				sawStart = true
				require.NotNil(t, e.Message)
				require.True(t, strings.HasPrefix(e.Message.ID, "msg_"), "流式 message_start id 必须 msg_ 前缀: %q", e.Message.ID)
			case "message_delta":
				sawDelta = true
				require.Contains(t, string(raw), `"stop_sequence":null`)
			}
		}
		require.True(t, sawStart)
		require.True(t, sawDelta)
	})

	t.Run("other_directions_keep_compact_json", func(t *testing.T) {
		// 未置位 Present 时（M→M/R→M 等其它方向）保持原省略形态。
		rawResp, err := json.Marshal(&AnthropicResponse{ID: "msg_x", Type: "message", Role: "assistant", Content: []AnthropicContentBlock{{Type: "text", Text: "hi"}}})
		require.NoError(t, err)
		require.NotContains(t, string(rawResp), "stop_sequence")
		rawDelta, err := json.Marshal(&AnthropicDelta{Type: "text_delta", Text: "hi"})
		require.NoError(t, err)
		require.NotContains(t, string(rawDelta), "stop_sequence")
	})
}

// M→C#12：请求侧 assistant tool_use.input 为 null/数组/字符串/空白时写 "{}"。
func TestAnthropicToChatCompletionsRequest_ToolUseInputNonObjectArguments(t *testing.T) {
	cases := []struct {
		name      string
		toolInput string
	}{
		{"null", `null`},
		{"array", `[1,2]`},
		{"string", `"str"`},
		{"empty_string", `""`},
		{"whitespace_string", `"   "`},
		{"absent", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inputField := `,` + `"input":` + tc.toolInput
			if tc.toolInput == "" {
				inputField = ""
			}
			assistant := `[{"type":"tool_use","id":"toolu_1","name":"get_weather"` + inputField + `}]`
			req := &AnthropicRequest{
				Model:     "m",
				MaxTokens: 100,
				Messages: []AnthropicMessage{
					{Role: "user", Content: json.RawMessage(`"hi"`)},
					{Role: "assistant", Content: json.RawMessage(assistant)},
					{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]`)},
				},
			}
			out, err := AnthropicToChatCompletionsRequest(req)
			require.NoError(t, err)
			var assistantMsg *ChatMessage
			for i := range out.Messages {
				if out.Messages[i].Role == "assistant" {
					assistantMsg = &out.Messages[i]
					break
				}
			}
			require.NotNil(t, assistantMsg)
			require.Len(t, assistantMsg.ToolCalls, 1)
			require.Equal(t, "{}", assistantMsg.ToolCalls[0].Function.Arguments)
		})
	}

	t.Run("valid_object_preserved", func(t *testing.T) {
		req := &AnthropicRequest{
			Model:     "m",
			MaxTokens: 100,
			Messages: []AnthropicMessage{
				{Role: "user", Content: json.RawMessage(`"hi"`)},
				{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"a": 1}}]`)},
				{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]`)},
			},
		}
		out, err := AnthropicToChatCompletionsRequest(req)
		require.NoError(t, err)
		var assistantMsg *ChatMessage
		for i := range out.Messages {
			if out.Messages[i].Role == "assistant" {
				assistantMsg = &out.Messages[i]
				break
			}
		}
		require.NotNil(t, assistantMsg)
		require.Len(t, assistantMsg.ToolCalls, 1)
		require.Equal(t, `{"a": 1}`, assistantMsg.ToolCalls[0].Function.Arguments)
	})
}

// M→C#14a：text 块之后到达的 late reasoning 丢弃，不关闭 text 再开 thinking。
func TestChatCompletionsChunkToAnthropicEvents_LateReasoningAfterTextDropped(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"late thought"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})
	assertStrictAnthropicBlockLifecycle(t, events)

	var blockTypes []string
	var text, thinking string
	for _, e := range events {
		if e.Type == "content_block_start" && e.ContentBlock != nil {
			blockTypes = append(blockTypes, e.ContentBlock.Type)
		}
		if e.Type == "content_block_delta" && e.Delta != nil {
			if e.Delta.Type == "text_delta" {
				text += e.Delta.Text
			}
			if e.Delta.Type == "thinking_delta" {
				thinking += e.Delta.Thinking
			}
		}
	}
	require.Equal(t, []string{"text"}, blockTypes, "text 之后不得再开 thinking 块")
	require.Equal(t, "answer", text)
	require.Empty(t, thinking)
}

// M→C#14a：tool_use 块之后到达的 late reasoning 同样丢弃。
func TestChatCompletionsChunkToAnthropicEvents_LateReasoningAfterToolCallDropped(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"late"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	assertStrictAnthropicBlockLifecycle(t, events)

	require.Len(t, assembleToolUseBlocks(events), 1)
	for _, e := range events {
		if e.Type == "content_block_start" && e.ContentBlock != nil {
			require.NotEqual(t, "thinking", e.ContentBlock.Type, "tool_use 之后不得再开 thinking 块")
		}
		if e.Type == "message_delta" {
			require.Equal(t, "tool_use", e.Delta.StopReason)
		}
	}
}

// M→C#14b：重复推理整段匹配后 reasoning 继续增长，收尾不得把已判重复缓冲当正文吐出。
func TestChatCompletionsChunkToAnthropicEvents_DuplicateReasoningContinuesAfterMatch(t *testing.T) {
	t.Run("growing_reasoning_without_new_content", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"step1 step2"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"step1 step2"}}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":" step3"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		assertStrictAnthropicBlockLifecycle(t, events)

		var blockTypes []string
		var text, thinking string
		for _, e := range events {
			if e.Type == "content_block_start" && e.ContentBlock != nil {
				blockTypes = append(blockTypes, e.ContentBlock.Type)
			}
			if e.Type == "content_block_delta" && e.Delta != nil {
				if e.Delta.Type == "text_delta" {
					text += e.Delta.Text
				}
				if e.Delta.Type == "thinking_delta" {
					thinking += e.Delta.Thinking
				}
			}
		}
		require.NotContains(t, blockTypes, "text", "已判重复的缓冲不得在收尾时当可见正文吐出")
		require.Equal(t, "", text)
		require.Equal(t, "step1 step2 step3", thinking)
	})

	t.Run("matching_continuation_still_dropped", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"step1 step2"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"step1 step2"}}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":" step3"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":" step3"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		assertStrictAnthropicBlockLifecycle(t, events)

		var blockTypes []string
		var text string
		for _, e := range events {
			if e.Type == "content_block_start" && e.ContentBlock != nil {
				blockTypes = append(blockTypes, e.ContentBlock.Type)
			}
			if e.Type == "content_block_delta" && e.Delta != nil && e.Delta.Type == "text_delta" {
				text += e.Delta.Text
			}
		}
		require.NotContains(t, blockTypes, "text")
		require.Equal(t, "", text)
	})
}

// M→C#scene-1：DeepSeek prompt_cache_hit_tokens/miss_tokens 回退为 Anthropic cache 计数。
func TestChatUsageToAnthropicUsage_DeepSeekPromptCacheFields(t *testing.T) {
	t.Run("non_stream", func(t *testing.T) {
		var resp ChatCompletionsResponse
		payload := `{"id":"chatcmpl_ds","object":"chat.completion","model":"deepseek-v4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}}`
		require.NoError(t, json.Unmarshal([]byte(payload), &resp))
		out := ChatCompletionsResponseToAnthropic(&resp, "m")
		require.Equal(t, 40, out.Usage.InputTokens)
		require.Equal(t, 60, out.Usage.CacheReadInputTokens)
		require.Equal(t, 5, out.Usage.OutputTokens)
	})

	t.Run("stream", func(t *testing.T) {
		state := NewChatCompletionsToAnthropicStreamState("m")
		var chunk ChatCompletionsChunk
		payload := `{"id":"chatcmpl_ds","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}}`
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events := ChatCompletionsChunkToAnthropicEvents(&chunk, state)
		events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)
		var found bool
		for _, e := range events {
			if e.Type == "message_delta" {
				found = true
				require.NotNil(t, e.Usage)
				require.Equal(t, 40, e.Usage.InputTokens)
				require.Equal(t, 60, e.Usage.CacheReadInputTokens)
				require.Equal(t, 5, e.Usage.OutputTokens)
			}
		}
		require.True(t, found)
	})

	t.Run("standard_cached_tokens_still_wins", func(t *testing.T) {
		var usage ChatUsage
		require.NoError(t, json.Unmarshal([]byte(`{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":30},"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}`), &usage))
		out := chatUsageToAnthropicUsage(&usage)
		require.Equal(t, 70, out.InputTokens)
		require.Equal(t, 30, out.CacheReadInputTokens)
	})
}
