// FORK: R→C 流式 output item id 一致性与空白 reasoning 抑制用例（二开新增测试文件）。
package apicompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// response.completed.output 里每个项的 id 必须与流事件（output_item.added /
// output_item.done）里同一项的 id 一致，不能重新生成。
func TestStream_CompletedOutputItemIDsMatchStreamEvents(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec","arguments":"{\"a\":1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"exec","arguments":"{\"b\":2}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	addedID := map[int]string{}
	doneID := map[int]string{}
	for _, e := range events {
		switch e.Type {
		case "response.output_item.added":
			require.NotNil(t, e.Item)
			addedID[e.OutputIndex] = e.Item.ID
		case "response.output_item.done":
			require.NotNil(t, e.Item)
			doneID[e.OutputIndex] = e.Item.ID
		}
	}

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 4)
	expectedTypes := []string{"reasoning", "message", "function_call", "function_call"}
	for i, item := range completed.Output {
		require.Equal(t, expectedTypes[i], item.Type)
		require.NotEmpty(t, item.ID)
		require.Equal(t, addedID[i], item.ID, "completed.output[%d] 的 id 必须与流式 added 的 id 一致", i)
		require.Equal(t, addedID[i], doneID[i], "completed.output[%d] 的 id 必须与流式 done 的 id 一致", i)
	}
	require.Equal(t, "call_a", completed.Output[2].CallID)
	require.Equal(t, "call_b", completed.Output[3].CallID)
}

// 只有空白字符的 reasoning 流不应打开/关闭 reasoning 项：既不产生
// output_item.added/done，completed.output 也为空。
func TestStream_BlankReasoningProducesNoReasoningItem(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"   "}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"\n\t"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	for _, e := range events {
		switch e.Type {
		case "response.output_item.added", "response.output_item.done":
			if e.Item != nil {
				require.NotEqual(t, "reasoning", e.Item.Type, "空白 reasoning 不应产生 reasoning 项事件")
			}
		case "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta",
			"response.reasoning_summary_part.done", "response.reasoning_summary_text.done":
			t.Fatalf("空白 reasoning 不应产生 %s 事件", e.Type)
		}
	}

	completed := completedResponse(t, events)
	require.Empty(t, completed.Output)
}

// 空白 reasoning 后接正文时同样不应留下已开未进 output 的 reasoning 项。
func TestStream_BlankReasoningBeforeContentProducesOnlyMessage(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"   "}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	for _, e := range events {
		if (e.Type == "response.output_item.added" || e.Type == "response.output_item.done") && e.Item != nil {
			require.NotEqual(t, "reasoning", e.Item.Type, "空白 reasoning 不应产生 reasoning 项事件")
		}
	}

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "message", completed.Output[0].Type)
	require.Equal(t, "answer", completed.Output[0].Content[0].Text)
}

// 空白前缀后出现真实 reasoning 时只开一个 reasoning 项，流式增量、done 文本与
// completed.output 的 summary 文本必须一致。
func TestStream_BlankLeadingReasoningThenVisibleStaysConsistent(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"  "}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"\n"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	var added, done int
	var deltas, doneText string
	for _, e := range events {
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil && e.Item.Type == "reasoning" {
				added++
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "reasoning" {
				done++
			}
		case "response.reasoning_summary_text.delta":
			deltas += e.Delta
		case "response.reasoning_summary_text.done":
			doneText = e.Text
		}
	}
	require.Equal(t, 1, added)
	require.Equal(t, 1, done)
	require.Equal(t, "  \nplan", deltas)
	require.Equal(t, deltas, doneText)

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, strings.TrimSpace(deltas), strings.TrimSpace(completed.Output[0].Summary[0].Text))
}

// custom_tool_call 与 tool_search_call 的 completed.output 项 id 同样必须与流事件一致。
func TestStream_CompletedCustomAndToolSearchItemIDsMatchStreamEvents(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	state.CustomTools = map[string]bool{"exec": true}
	state.ToolSearchDeclared = true
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_custom","type":"function","function":{"name":"exec","arguments":"{\"input\":\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_search","type":"function","function":{"name":"tool_search","arguments":"{\"query\":\"docs\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	addedID := map[int]string{}
	doneID := map[int]string{}
	for _, e := range events {
		switch e.Type {
		case "response.output_item.added":
			require.NotNil(t, e.Item)
			addedID[e.OutputIndex] = e.Item.ID
		case "response.output_item.done":
			require.NotNil(t, e.Item)
			doneID[e.OutputIndex] = e.Item.ID
		}
	}
	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "custom_tool_call", completed.Output[0].Type)
	require.Equal(t, "tool_search_call", completed.Output[1].Type)
	for i, item := range completed.Output {
		require.NotEmpty(t, item.ID)
		require.Equal(t, addedID[i], item.ID, "completed.output[%d] 的 id 必须与流式 added 的 id 一致", i)
		require.Equal(t, addedID[i], doneID[i], "completed.output[%d] 的 id 必须与流式 done 的 id 一致", i)
	}
}

// 正文里只有空白的思考标签片段同样不应产生 reasoning 项事件，标签外正文照常输出。
func TestStream_BlankThinkingTagProducesNoReasoningItem(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"content":"<thinking>   </thinking>answer"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	for _, e := range events {
		if (e.Type == "response.output_item.added" || e.Type == "response.output_item.done") && e.Item != nil {
			require.NotEqual(t, "reasoning", e.Item.Type, "空白思考标签不应产生 reasoning 项事件")
		}
		if strings.HasPrefix(e.Type, "response.reasoning_") {
			t.Fatalf("空白思考标签不应产生 %s 事件", e.Type)
		}
	}

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "message", completed.Output[0].Type)
	require.Equal(t, "answer", completed.Output[0].Content[0].Text)
}
