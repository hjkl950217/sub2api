// FORK: R→C-11 回归测试（Responses→Chat 方向复制 prompt_cache_options 与分片级
// prompt_cache_breakpoint；prompt_cache_key 在 Chat 协议无对应字段，显式丢弃）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

const promptCacheBreakpointJSON = `{"mode":"explicit"}`

// 顶层 prompt_cache_options 要复制进 Chat 请求（与 C→R 方向对偶）。
func TestResponsesToChatCompletionsRequest_CopiesPromptCacheOptions(t *testing.T) {
	out, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{
		Model:              "gpt-5.4",
		Input:              json.RawMessage(`[{"role":"user","content":"hi"}]`),
		PromptCacheOptions: json.RawMessage(`{"mode":"explicit","ttl":"30m"}`),
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"explicit","ttl":"30m"}`, string(out.PromptCacheOptions))

	// 未提供时保持零值，不凭空写键。
	empty, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{
		Model: "gpt-5.4",
		Input: json.RawMessage(`[{"role":"user","content":"hi"}]`),
	})
	require.NoError(t, err)
	require.Empty(t, empty.PromptCacheOptions)

	raw, err := json.Marshal(empty)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "prompt_cache_options")
}

// prompt_cache_key 在 Chat Completions 协议里没有对应字段，显式丢弃。
func TestResponsesToChatCompletionsRequest_DropsPromptCacheKey(t *testing.T) {
	out, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{
		Model:          "gpt-5.4",
		Input:          json.RawMessage(`[{"role":"user","content":"hi"}]`),
		PromptCacheKey: "session-abc",
	})
	require.NoError(t, err)

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "prompt_cache_key")
	require.NotContains(t, string(raw), "session-abc")
}

// 分片级 prompt_cache_breakpoint 要复制到每个 Chat 分片上。
func TestResponsesToChatCompletionsRequest_CopiesPromptCacheBreakpoint(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[{"role":"user","content":[`+
		`{"type":"input_text","text":"prefix","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_image","image_url":"data:image/png;base64,AA==","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_file","file_id":"file_1","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_text","text":"suffix"}`+
		`]}]`)
	require.Len(t, messages, 1)

	var parts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[0].Content, &parts))
	require.Len(t, parts, 4)
	for i, want := range []string{"text", "image_url", "file", "text"} {
		require.Equal(t, want, parts[i].Type)
	}
	require.JSONEq(t, promptCacheBreakpointJSON, string(parts[0].PromptCacheBreakpoint), "text 分片断点必须保留")
	require.JSONEq(t, promptCacheBreakpointJSON, string(parts[1].PromptCacheBreakpoint), "image 分片断点必须保留")
	require.JSONEq(t, promptCacheBreakpointJSON, string(parts[2].PromptCacheBreakpoint), "file 分片断点必须保留")
	require.Empty(t, parts[3].PromptCacheBreakpoint, "无断点的分片不得凭空写入")
}

// 顶层单分片形态（content 是对象而非数组）同样带断点。
func TestResponsesToChatCompletionsRequest_TopLevelPartCarriesBreakpoint(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[`+
		`{"type":"input_image","image_url":"data:image/png;base64,AA==","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_file","file_id":"file_2","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_text","text":"plain","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`}`+
		`]`)
	require.Len(t, messages, 3)

	var imageParts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[0].Content, &imageParts))
	require.Len(t, imageParts, 1)
	require.Equal(t, "image_url", imageParts[0].Type)
	require.JSONEq(t, promptCacheBreakpointJSON, string(imageParts[0].PromptCacheBreakpoint))

	var fileParts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[1].Content, &fileParts))
	require.Len(t, fileParts, 1)
	require.Equal(t, "file", fileParts[0].Type)
	require.JSONEq(t, promptCacheBreakpointJSON, string(fileParts[0].PromptCacheBreakpoint))

	// 文本分片按既有形态返回纯字符串，承载不了分片级断点（已知形态限制）。
	require.JSONEq(t, `"plain"`, string(messages[2].Content))
}

// 全 text 分片拼成纯字符串的既有优化保留：断点在该形态下丢失。
func TestResponsesToChatCompletionsRequest_AllTextPartsJoinWithoutBreakpoint(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[{"role":"user","content":[`+
		`{"type":"input_text","text":"a","prompt_cache_breakpoint":`+promptCacheBreakpointJSON+`},`+
		`{"type":"input_text","text":"b"}`+
		`]}]`)
	require.Len(t, messages, 1)
	require.JSONEq(t, `"a\n\nb"`, string(messages[0].Content))
}
