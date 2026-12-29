// FORK: M→R 方向协议合规修复回归用例（缺 response.created 时补 message_start、
// output_item.done 参数回填与参数修复、refusal 一次性前缀、空 content 数组、
// 请求侧缺 tool id 兜底、终止 output 的 thinking 真签名回填）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func mtrEventTypes(events []AnthropicStreamEvent) []string {
	out := make([]string, 0, len(events))
	for _, evt := range events {
		out = append(out, evt.Type)
	}
	return out
}

func mtrCollectInputJSON(events []AnthropicStreamEvent) string {
	var b strings.Builder
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "input_json_delta" {
			_, _ = b.WriteString(evt.Delta.PartialJSON)
		}
	}
	return b.String()
}

func mtrCollectPassthroughInputDeltas(events []AnthropicStreamEvent) []string {
	var out []string
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "input_json_delta" {
			out = append(out, evt.Delta.PartialJSON)
		}
	}
	return out
}

func mtrSignatureDeltas(events []AnthropicStreamEvent) []AnthropicStreamEvent {
	var out []AnthropicStreamEvent
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "signature_delta" {
			out = append(out, evt)
		}
	}
	return out
}

// #1：上游省略 response.created 时，首个内容事件之前必须补齐 message_start。
func TestMToR_SynthesizesMessageStartWhenCreatedMissing(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{
			Type:        "response.output_item.added",
			OutputIndex: 0,
			Item:        &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "lookup"},
		},
		{Type: "response.output_text.delta", OutputIndex: 1, Delta: "hi"},
		{
			Type: "response.completed",
			Response: &ResponsesResponse{
				ID:     "resp_no_created",
				Status: "completed",
				Usage:  &ResponsesUsage{InputTokens: 11, OutputTokens: 4},
			},
		},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	require.NotEmpty(t, events)
	require.Equal(t, "message_start", events[0].Type)
	msg := events[0].Message
	require.NotNil(t, msg)
	require.Equal(t, "message", msg.Type)
	require.Equal(t, "assistant", msg.Role)
	// FORK-ANCHOR: mtr-low-message-start-id-assert（二开：MR-05 锁定 message_start.message.id 非空）
	require.NotEmpty(t, strings.TrimSpace(msg.ID), "message_start.message.id 必须非空")
	require.True(t, strings.HasPrefix(msg.ID, "resp_"), "合成 id 应与 Responses 侧同源: %q", msg.ID)
	require.Nil(t, msg.StopReason, "message_start 的 stop_reason 必须为 null")
	require.NotNil(t, msg.Content)
	require.Empty(t, msg.Content)
	rawStart, err := json.Marshal(events[0])
	require.NoError(t, err)
	require.Contains(t, string(rawStart), `"cache_creation_input_tokens":0`)
	require.Contains(t, string(rawStart), `"cache_read_input_tokens":0`)
	require.Contains(t, string(rawStart), `"input_tokens":0`)
	require.Contains(t, string(rawStart), `"output_tokens":0`)

	// 只合成一次 message_start，且位于所有内容块事件之前。
	sawContent := false
	messageStarts := 0
	for _, evt := range events {
		switch evt.Type {
		case "message_start":
			messageStarts++
			require.False(t, sawContent, "message_start 必须位于内容事件之前")
		case "content_block_start", "content_block_delta", "content_block_stop":
			sawContent = true
		}
	}
	require.Equal(t, 1, messageStarts)

	types := mtrEventTypes(events)
	require.Contains(t, types, "content_block_start")
	require.Contains(t, types, "content_block_delta")
	require.Contains(t, types, "content_block_stop")
	require.Equal(t, "message_delta", events[len(events)-2].Type)
	require.Equal(t, "message_stop", events[len(events)-1].Type)
	requireAnthropicBlockLifecycle(t, events)

	// 已合成 message_start 后，Finalize 不应再重复补发。
	require.Nil(t, FinalizeResponsesAnthropicStream(state))
}

func TestMToR_SynthesizesMessageStartOnCompletedOnly(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "gpt-4o"

	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type: "response.done",
		Response: &ResponsesResponse{
			Status: "completed",
			Usage:  &ResponsesUsage{InputTokens: 12, OutputTokens: 4},
		},
	}, state)

	require.Len(t, events, 3)
	require.Equal(t, "message_start", events[0].Type)
	require.Equal(t, "message_delta", events[1].Type)
	require.Equal(t, "end_turn", events[1].Delta.StopReason)
	require.Equal(t, 12, events[1].Usage.InputTokens)
	require.Equal(t, 4, events[1].Usage.OutputTokens)
	require.Equal(t, "message_stop", events[2].Type)
	require.Nil(t, FinalizeResponsesAnthropicStream(state))
}

// #2：function_call / custom_tool_call 仅靠 output_item.done 收尾时必须回填参数。
func TestMToR_ToolArgsBackfilledFromOutputItemDone(t *testing.T) {
	t.Run("function_call", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		var events []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{
				Type:     "response.created",
				Response: &ResponsesResponse{ID: "resp_fc_done", Model: "gpt-5.5"},
			},
			{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "get_weather"},
			},
			{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item: &ResponsesOutput{
					Type:      "function_call",
					CallID:    "call_1",
					Name:      "get_weather",
					Arguments: `{"city":"SF"}`,
				},
			},
			{
				Type: "response.completed",
				Response: &ResponsesResponse{
					Status: "completed",
					Usage:  &ResponsesUsage{InputTokens: 5, OutputTokens: 3},
				},
			},
		} {
			events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
		}

		requireAnthropicBlockLifecycle(t, events)
		deltas := mtrCollectPassthroughInputDeltas(events)
		require.NotEmpty(t, deltas, "output_item.done 的 args 必须补发为 input_json_delta")
		joined := strings.Join(deltas, "")
		require.True(t, json.Valid([]byte(joined)), "拼接后的 tool 参数必须是合法 JSON: %q", joined)
		require.JSONEq(t, `{"city":"SF"}`, joined)

		var start, stop *AnthropicStreamEvent
		for i := range events {
			if events[i].Type == "content_block_start" {
				start = &events[i]
			}
			if events[i].Type == "content_block_stop" {
				stop = &events[i]
			}
		}
		require.NotNil(t, start)
		require.NotNil(t, stop)
		require.Equal(t, "tool_use", start.ContentBlock.Type)
		require.Equal(t, *start.Index, *stop.Index)
		for _, evt := range events {
			if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "input_json_delta" {
				require.NotNil(t, evt.Index)
				require.Equal(t, *start.Index, *evt.Index)
			}
		}
		var deltaEvt *AnthropicStreamEvent
		for i := range events {
			if events[i].Type == "message_delta" {
				deltaEvt = &events[i]
			}
		}
		require.NotNil(t, deltaEvt)
		require.Equal(t, "tool_use", deltaEvt.Delta.StopReason)
	})

	t.Run("custom_tool_call", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		var events []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{
				Type:     "response.created",
				Response: &ResponsesResponse{ID: "resp_custom_done", Model: "gpt-5.5"},
			},
			{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "custom_tool_call", CallID: "call_2", Name: "exec"},
			},
			{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item: &ResponsesOutput{
					Type:   "custom_tool_call",
					CallID: "call_2",
					Name:   "exec",
					Input:  "dir",
				},
			},
			{
				Type: "response.completed",
				Response: &ResponsesResponse{
					Status: "completed",
				},
			},
		} {
			events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
		}

		requireAnthropicBlockLifecycle(t, events)
		joined := mtrCollectInputJSON(events)
		require.True(t, json.Valid([]byte(joined)), "custom_tool_call 回填必须是合法 JSON: %q", joined)
		require.JSONEq(t, `{"input":"dir"}`, joined)
	})
}

// #3：流式 refusal 正文按上游 0.2.33 语义原样透传（不加 "Refusal: " 前缀），多增量只开一个 text 块。
func TestMToR_StreamingRefusalPrefixOnce(t *testing.T) {
	t.Run("multi chunk keeps text", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-5"
		var events []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{
				Type:     "response.created",
				Response: &ResponsesResponse{ID: "resp_refusal_multi", Model: "gpt-5.5"},
			},
			{Type: "response.refusal.delta", Delta: "I can't "},
			{Type: "response.refusal.delta", Delta: "help with that."},
			{Type: "response.refusal.done"},
			{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}},
		} {
			events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
		}

		require.Equal(t, "I can't help with that.", collectAnthropicText(events))
		requireAnthropicBlockLifecycle(t, events)
		starts := 0
		for _, evt := range events {
			if evt.Type == "content_block_start" && evt.ContentBlock != nil && evt.ContentBlock.Type == "text" {
				starts++
			}
		}
		require.Equal(t, 1, starts, "多块 refusal 增量只应开启一个 text 块")
	})

	t.Run("leading whitespace-only delta is buffered then emitted", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-5"
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: &ResponsesResponse{ID: "resp_refusal_ws", Model: "gpt-5.5"},
		}, state)
		require.Len(t, events, 1)

		// FORK-ANCHOR: mtr-refusal-upstream-verbatim（二开：refusal 采上游 0.2.33 语义——delta 原样
		// 透传、不 trim 也不加前缀；ccTextGuard 在 Deciding 态把全空白先缓冲，等下一个非空白 delta
		// 一起决定，故此处不发块，后续 " still refused" 到来时合并输出，前导空白保留）
		ws := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:  "response.refusal.delta",
			Delta: "   ",
		}, state)
		require.Empty(t, ws, "Deciding 态的全空白 delta 先缓冲、不开块")

		var all []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{Type: "response.refusal.delta", Delta: " still refused"},
			{Type: "response.refusal.done"},
			{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}},
		} {
			all = append(all, ResponsesEventToAnthropicEvents(evt, state)...)
		}
		require.Equal(t, "    still refused", collectAnthropicText(all))
		requireAnthropicBlockLifecycle(t, all)
	})

	t.Run("empty delta emits no block", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-5"
		ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: &ResponsesResponse{ID: "resp_refusal_empty", Model: "gpt-5.5"},
		}, state)

		empty := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:  "response.refusal.delta",
			Delta: "",
		}, state)
		require.Empty(t, empty, "空 delta 不应开启 text 块")
	})

	t.Run("single delta passes through without prefix", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-5"
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:  "response.refusal.delta",
			Delta: "sanitized refusal reason",
		}, state)
		require.Len(t, events, 3)
		require.Equal(t, "message_start", events[0].Type)
		require.Equal(t, "content_block_start", events[1].Type)
		require.Equal(t, "content_block_delta", events[2].Type)
		require.Equal(t, "text_delta", events[2].Delta.Type)
		require.Equal(t, "sanitized refusal reason", events[2].Delta.Text)
	})
}

// #4：空 Responses output 返回空 content 数组而非空 text 块。
func TestMToR_EmptyOutputContentEmptyArray(t *testing.T) {
	t.Run("completed empty output", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_empty_mtr",
			Model:  "gpt-5.2",
			Status: "completed",
			Output: []ResponsesOutput{},
		}
		anth := ResponsesToAnthropic(resp, "claude-opus-4-6")
		require.NotNil(t, anth.Content)
		require.Empty(t, anth.Content)
		raw, err := json.Marshal(anth)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"content":[]`)
		require.NotContains(t, string(raw), `"text":""`)
	})

	t.Run("failed empty output", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_failed_mtr",
			Model:  "gpt-5.2",
			Status: "failed",
			Error:  &ResponsesError{Code: "server_error", Message: "boom"},
			Output: []ResponsesOutput{},
			Usage:  &ResponsesUsage{InputTokens: 30, OutputTokens: 0},
		}
		anth := ResponsesToAnthropic(resp, "claude-opus-4-6")
		require.Equal(t, "end_turn", AnthropicStopReasonString(anth.StopReason))
		require.NotNil(t, anth.Content)
		require.Empty(t, anth.Content)
		raw, err := json.Marshal(anth)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"content":[]`)
	})
}

// #6：请求侧 Anthropic tool_use / tool_result 缺 id 时兜底非空 call_id。
func TestMToR_RequestMissingToolIDsGetFallback(t *testing.T) {
	t.Run("missing ids", func(t *testing.T) {
		req := &AnthropicRequest{
			Model:     "gpt-5.5",
			MaxTokens: 128,
			Messages: []AnthropicMessage{
				{Role: "user", Content: json.RawMessage(`"run"`)},
				{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","name":"lookup","input":{"q":1}}]`)},
				{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","content":"ok"}]`)},
			},
		}
		out, err := AnthropicToResponses(req)
		require.NoError(t, err)
		var items []ResponsesInputItem
		require.NoError(t, json.Unmarshal(out.Input, &items))
		var fc, fco *ResponsesInputItem
		for i := range items {
			switch items[i].Type {
			case "function_call":
				fc = &items[i]
			case "function_call_output":
				fco = &items[i]
			}
		}
		require.NotNil(t, fc)
		require.NotNil(t, fco)
		require.NotEmpty(t, strings.TrimSpace(fc.CallID), "空 tool_use.id 必须兜底非空 call_id")
		require.True(t, strings.HasPrefix(fc.CallID, "item_"), "兜底 call_id 应与响应侧同源: %q", fc.CallID)
		require.NotEmpty(t, strings.TrimSpace(fco.CallID), "空 tool_result.tool_use_id 必须兜底非空 call_id")
	})

	t.Run("non-empty ids preserved", func(t *testing.T) {
		for _, id := range []string{"call_1", "fc_toolu_abc"} {
			req := &AnthropicRequest{
				Model:     "gpt-5.5",
				MaxTokens: 128,
				Messages: []AnthropicMessage{
					{Role: "user", Content: json.RawMessage(`"run"`)},
					{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"` + id + `","name":"lookup","input":{}}]`)},
					{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"` + id + `","content":"ok"}]`)},
				},
			}
			out, err := AnthropicToResponses(req)
			require.NoError(t, err)
			var items []ResponsesInputItem
			require.NoError(t, json.Unmarshal(out.Input, &items))
			var sawFC, sawFCO bool
			for _, item := range items {
				if item.Type == "function_call" {
					require.Equal(t, id, item.CallID)
					sawFC = true
				}
				if item.Type == "function_call_output" {
					require.Equal(t, id, item.CallID)
					sawFCO = true
				}
			}
			require.True(t, sawFC)
			require.True(t, sawFCO)
		}
	})
}

// #7：非 Read 工具流式参数在关闭块前修复可补缀的非法 JSON；done-only 非法参数
// 也要输出合法 JSON。
func TestMToR_StreamingToolArgsRepairOnClose(t *testing.T) {
	runStream := func(t *testing.T, toolName string, deltas []string, doneArgs string) []AnthropicStreamEvent {
		t.Helper()
		state := NewResponsesEventToAnthropicState()
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: &ResponsesResponse{ID: "resp_repair", Model: "gpt-5.5"},
		}, state)
		events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: 0,
			Item:        &ResponsesOutput{Type: "function_call", CallID: "call_repair", Name: toolName},
		}, state)...)
		for _, delta := range deltas {
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
				Type:        "response.function_call_arguments.delta",
				OutputIndex: 0,
				Delta:       delta,
			}, state)...)
		}
		events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:        "response.function_call_arguments.done",
			OutputIndex: 0,
			Arguments:   doneArgs,
		}, state)...)
		events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type: "response.completed",
			Response: &ResponsesResponse{
				Status: "completed",
			},
		}, state)...)
		return events
	}

	t.Run("truncated json gets closing suffix before block stop", func(t *testing.T) {
		events := runStream(t, "Bash", []string{`{"cmd":"ls`}, "")
		requireAnthropicBlockLifecycle(t, events)
		joined := mtrCollectInputJSON(events)
		require.True(t, json.Valid([]byte(joined)), "streamed tool args must be valid JSON: %q", joined)
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(joined), &obj))
		require.Equal(t, "ls", obj["cmd"])

		// 补发 delta 必须位于 content_block_stop 之前。
		lastDelta, stopIdx := -1, -1
		for i, evt := range events {
			if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "input_json_delta" {
				lastDelta = i
			}
			if evt.Type == "content_block_stop" {
				stopIdx = i
			}
		}
		require.NotEqual(t, -1, lastDelta)
		require.NotEqual(t, -1, stopIdx)
		require.Less(t, lastDelta, stopIdx)
	})

	t.Run("trailing whitespace truncated json repaired", func(t *testing.T) {
		events := runStream(t, "Bash", []string{`{"a":1 `}, "")
		requireAnthropicBlockLifecycle(t, events)
		joined := mtrCollectInputJSON(events)
		require.True(t, json.Valid([]byte(joined)), "trailing-space tool args must be valid JSON: %q", joined)
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(joined), &obj))
		require.Equal(t, float64(1), obj["a"])
	})

	t.Run("valid json emits no extra delta", func(t *testing.T) {
		events := runStream(t, "Bash", []string{`{"x":1}`}, "")
		requireAnthropicBlockLifecycle(t, events)
		deltas := mtrCollectPassthroughInputDeltas(events)
		require.Equal(t, []string{`{"x":1}`}, deltas)
	})

	t.Run("done only truncated json normalized", func(t *testing.T) {
		events := runStream(t, "Bash", nil, `{"a":1`)
		requireAnthropicBlockLifecycle(t, events)
		deltas := mtrCollectPassthroughInputDeltas(events)
		require.NotEmpty(t, deltas)
		require.True(t, json.Valid([]byte(deltas[0])), "done-only args must be valid JSON: %q", deltas[0])
		require.True(t, json.Valid([]byte(strings.Join(deltas, ""))))
	})

	t.Run("done only non json falls back to empty object", func(t *testing.T) {
		events := runStream(t, "Bash", nil, `not json`)
		requireAnthropicBlockLifecycle(t, events)
		deltas := mtrCollectPassthroughInputDeltas(events)
		require.Equal(t, []string{`{}`}, deltas)
	})
}

// #8：终止 response.completed 的 output 里带真实 thinking 签名时必须采用真签名。
func TestMToR_TerminalReasoningSignatureRecovered(t *testing.T) {
	assertRealSignature := func(t *testing.T, events []AnthropicStreamEvent, want string) {
		t.Helper()
		requireAnthropicBlockLifecycle(t, events)
		sigs := mtrSignatureDeltas(events)
		require.Len(t, sigs, 1, "必须且只能发出一次 signature_delta")
		require.Equal(t, want, sigs[0].Delta.Signature)
		for _, evt := range events {
			if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "signature_delta" {
				require.NotEqual(t, responsesBridgeSyntheticThinkingSignature, evt.Delta.Signature)
			}
		}
		sigPos, stopPos := -1, -1
		for i, evt := range events {
			if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "signature_delta" {
				sigPos = i
			}
			if evt.Type == "content_block_stop" {
				stopPos = i
			}
		}
		require.NotEqual(t, -1, sigPos)
		require.NotEqual(t, -1, stopPos)
		require.Less(t, sigPos, stopPos, "signature_delta 必须位于 content_block_stop 之前")
	}

	t.Run("done without signature then terminal output carries real signature", func(t *testing.T) {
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
			&ResponsesStreamEvent{
				Type: "response.completed",
				Response: &ResponsesResponse{
					Status: "completed",
					Output: []ResponsesOutput{
						{Type: "reasoning", EncryptedContent: "real-terminal-sig"},
					},
				},
			},
		)
		assertRealSignature(t, events, "real-terminal-sig")
	})

	t.Run("skip item done and use terminal output signature", func(t *testing.T) {
		events := feedResponsesEvents(
			responsesCreated(),
			&ResponsesStreamEvent{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning", ID: "rs_term"},
			},
			&ResponsesStreamEvent{
				Type:        "response.reasoning_summary_text.delta",
				OutputIndex: 0,
				Delta:       "thinking...",
			},
			&ResponsesStreamEvent{
				Type: "response.completed",
				Response: &ResponsesResponse{
					Status: "completed",
					Output: []ResponsesOutput{
						{Type: "reasoning", ID: "rs_term", EncryptedContent: "real-terminal-sig-2"},
					},
				},
			},
		)
		assertRealSignature(t, events, "real-terminal-sig-2")
	})

	t.Run("terminal without signature keeps synthetic policy", func(t *testing.T) {
		withText := feedResponsesEvents(
			responsesCreated(),
			&ResponsesStreamEvent{
				Type:        "response.output_item.added",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			&ResponsesStreamEvent{
				Type:        "response.reasoning_summary_text.delta",
				OutputIndex: 0,
				Delta:       "useful reasoning",
			},
			&ResponsesStreamEvent{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning"},
			},
			&ResponsesStreamEvent{
				Type:     "response.completed",
				Response: &ResponsesResponse{Status: "completed"},
			},
		)
		requireAnthropicBlockLifecycle(t, withText)
		sigs := mtrSignatureDeltas(withText)
		require.Len(t, sigs, 1)
		require.Equal(t, responsesBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)

		noText := feedResponsesEvents(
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
			&ResponsesStreamEvent{
				Type:     "response.completed",
				Response: &ResponsesResponse{Status: "completed"},
			},
		)
		requireAnthropicBlockLifecycle(t, noText)
		require.Empty(t, mtrSignatureDeltas(noText), "空正文且无真签名不得补合成签名")
	})
}

// M→R 流式标签守卫在工具调用边界必须 finish() 并重置回 Deciding：
// 工具调用后的新文本块行首思考标签仍要改道进 thinking 块，不能泄露到可见正文。
func TestMToR_TagGuardFinishesAtToolCallBoundary(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "hello"},
		{
			Type:        "response.output_item.added",
			OutputIndex: 1,
			Item:        &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "lookup"},
		},
		{Type: "response.output_text.delta", OutputIndex: 2, ContentIndex: 0, Delta: "<thinking>secret</thinking>answer"},
		{
			Type: "response.completed",
			Response: &ResponsesResponse{
				ID:     "resp_tag_guard_boundary",
				Status: "completed",
				Usage:  &ResponsesUsage{InputTokens: 3, OutputTokens: 4},
			},
		},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	var textDeltas, thinkingDeltas strings.Builder
	for _, evt := range events {
		if evt.Type != "content_block_delta" || evt.Delta == nil {
			continue
		}
		switch evt.Delta.Type {
		case "text_delta":
			_, _ = textDeltas.WriteString(evt.Delta.Text)
		case "thinking_delta":
			_, _ = thinkingDeltas.WriteString(evt.Delta.Thinking)
		}
	}
	require.NotContains(t, textDeltas.String(), "secret", "工具调用后的行首思考标签不得进入可见正文")
	require.NotContains(t, textDeltas.String(), "<thinking>", "思考标签本身不得进入可见正文")
	require.Contains(t, thinkingDeltas.String(), "secret", "思考内容应改道进入 thinking 块")
	require.Contains(t, textDeltas.String(), "answer", "标签后的正文仍应输出")
	requireAnthropicBlockLifecycle(t, events)
}
