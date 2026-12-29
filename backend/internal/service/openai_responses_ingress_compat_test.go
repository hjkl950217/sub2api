package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIResponsesLegacyIngressMessagesOnly(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","stream":false,"messages":[{"role":"system","content":"repo policy"},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"hello\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}],"previous_response_id":"resp_stale"}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())
	require.False(t, gjson.GetBytes(normalized, "previous_response_id").Exists())
	require.Equal(t, "system", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "repo policy", gjson.GetBytes(normalized, "input.0.content").String())
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(normalized, "input.1.call_id").String())
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.2.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(normalized, "input.2.call_id").String())
	require.Equal(t, gjson.False, gjson.GetBytes(normalized, "stream").Type)
}

func TestNormalizeOpenAIResponsesLegacyIngressConvertsChatTopLevelFields(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"user","content":"weather?"}],"tools":[{"type":"function","function":{"name":"lookup","description":"Lookup weather","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"lookup"}},"max_tokens":64,"reasoning_effort":"high","service_tier":"flex","temperature":0.2,"top_p":0.7}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "function", gjson.GetBytes(normalized, "tools.0.type").String())
	require.Equal(t, "lookup", gjson.GetBytes(normalized, "tools.0.name").String())
	require.False(t, gjson.GetBytes(normalized, "tools.0.function").Exists())
	require.Equal(t, "function", gjson.GetBytes(normalized, "tool_choice.type").String())
	require.Equal(t, "lookup", gjson.GetBytes(normalized, "tool_choice.name").String())
	require.False(t, gjson.GetBytes(normalized, "tool_choice.function").Exists())
	require.Equal(t, int64(128), gjson.GetBytes(normalized, "max_output_tokens").Int())
	require.Equal(t, "high", gjson.GetBytes(normalized, "reasoning.effort").String())
	require.Equal(t, "auto", gjson.GetBytes(normalized, "reasoning.summary").String())
	require.Equal(t, "flex", gjson.GetBytes(normalized, "service_tier").String())
	require.False(t, gjson.GetBytes(normalized, "max_tokens").Exists())
	require.False(t, gjson.GetBytes(normalized, "reasoning_effort").Exists())
}

// FORK-ANCHOR: legacy-messages-anthropic-blocks-test（二开：legacy messages 里的
// Anthropic 内容块转换、input+历史合并与 Chat 内容分片回归测试；原「保留 input
// 丢弃 messages」用例按合并期望改写）
func TestNormalizeOpenAIResponsesLegacyIngressNativeInputMergesWithMessages(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":[{"id":"msg_native","type":"message","role":"user","content":[{"type":"input_text","text":"keep me"}]}],"messages":[{"role":"user","content":"do not merge"}],"tools":[{"type":"function","function":{"name":"native_shape"}}],"tool_choice":{"type":"function","function":{"name":"native_shape"}},"previous_response_id":"resp_keep"}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int())
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "do not merge", gjson.GetBytes(normalized, "input.0.content").String())
	require.Equal(t, "msg_native", gjson.GetBytes(normalized, "input.1.id").String())
	// 混合分支同样要把 Chat 形态的 tools/tool_choice 转成 Responses 形态，
	// 并删掉 previous_response_id，避免服务端历史与合并进来的 messages 历史重复。
	require.Equal(t, "function", gjson.GetBytes(normalized, "tools.0.type").String())
	require.Equal(t, "native_shape", gjson.GetBytes(normalized, "tools.0.name").String())
	require.False(t, gjson.GetBytes(normalized, "tools.0.function").Exists())
	require.Equal(t, "function", gjson.GetBytes(normalized, "tool_choice.type").String())
	require.Equal(t, "native_shape", gjson.GetBytes(normalized, "tool_choice.name").String())
	require.False(t, gjson.GetBytes(normalized, "tool_choice.function").Exists())
	require.False(t, gjson.GetBytes(normalized, "previous_response_id").Exists())
}

func TestNormalizeOpenAIResponsesLegacyIngressNativeInputMergesAndConvertsChatTopLevelFields(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","input":"latest turn","messages":[{"role":"user","content":"earlier question"}],"instructions":"repo rules","max_tokens":256,"reasoning_effort":"high","temperature":0.3,"top_p":0.8,"service_tier":"flex"}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int())
	require.Equal(t, "earlier question", gjson.GetBytes(normalized, "input.0.content").String())
	require.Equal(t, "latest turn", gjson.GetBytes(normalized, "input.1.content").String())
	require.Equal(t, "repo rules", gjson.GetBytes(normalized, "instructions").String())
	require.Equal(t, int64(256), gjson.GetBytes(normalized, "max_output_tokens").Int())
	require.Equal(t, "high", gjson.GetBytes(normalized, "reasoning.effort").String())
	require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float())
	require.Equal(t, 0.8, gjson.GetBytes(normalized, "top_p").Float())
	require.Equal(t, "flex", gjson.GetBytes(normalized, "service_tier").String())
	require.False(t, gjson.GetBytes(normalized, "max_tokens").Exists())
	require.False(t, gjson.GetBytes(normalized, "reasoning_effort").Exists())
}

func TestNormalizeOpenAIResponsesLegacyIngressMergesStringInputWithMessages(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":"latest turn","messages":[{"role":"user","content":"earlier question"}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int())
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "earlier question", gjson.GetBytes(normalized, "input.0.content").String())
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.1.role").String())
	require.Equal(t, "latest turn", gjson.GetBytes(normalized, "input.1.content").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressConvertsAnthropicMessageBlocks(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[{"type":"text","text":"check the chart"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"looking"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"ownership"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"found it"},{"type":"image","source":{"type":"url","url":"https://example.com/chart.png"}}]}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())

	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.#").Int(), "用户消息、assistant 正文、tool_use、tool_result 都不能丢：%s", normalized)

	// 用户消息：Anthropic image 块 → input_image
	require.Equal(t, "message", gjson.GetBytes(normalized, "input.0.type").String())
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "check the chart", gjson.GetBytes(normalized, "input.0.content.0.text").String())
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.0.content.1.type").String())
	require.Equal(t, "data:image/png;base64,AAAA", gjson.GetBytes(normalized, "input.0.content.1.image_url").String())

	// assistant 正文 + tool_use → message + function_call
	require.Equal(t, "assistant", gjson.GetBytes(normalized, "input.1.role").String())
	require.Equal(t, "looking", gjson.GetBytes(normalized, "input.1.content.0.text").String())
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.2.type").String())
	require.Equal(t, "toolu_1", gjson.GetBytes(normalized, "input.2.call_id").String())
	require.Equal(t, "lookup", gjson.GetBytes(normalized, "input.2.name").String())
	require.JSONEq(t, `{"q":"ownership"}`, gjson.GetBytes(normalized, "input.2.arguments").String())

	// tool_result → function_call_output（文本 + 图片）
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.3.type").String())
	require.Equal(t, "toolu_1", gjson.GetBytes(normalized, "input.3.call_id").String())
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.3.output.#").Int(), "tool_result 里的图片不能丢：%s", gjson.GetBytes(normalized, "input.3.output").Raw)
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.3.output.0.type").String())
	require.Equal(t, "found it", gjson.GetBytes(normalized, "input.3.output.0.text").String())
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.3.output.1.type").String())
	require.Equal(t, "https://example.com/chart.png", gjson.GetBytes(normalized, "input.3.output.1.image_url").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicToolOnlyAssistant(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"run"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"ls","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"a.txt"}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(3), gjson.GetBytes(normalized, "input.#").Int(), "不能多出空的 assistant/user 消息：%s", normalized)
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "toolu_9", gjson.GetBytes(normalized, "input.1.call_id").String())
	require.Equal(t, "ls", gjson.GetBytes(normalized, "input.1.name").String())
	require.Equal(t, "{}", gjson.GetBytes(normalized, "input.1.arguments").String())
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.2.type").String())
	require.Equal(t, "toolu_9", gjson.GetBytes(normalized, "input.2.call_id").String())
	require.Equal(t, "a.txt", gjson.GetBytes(normalized, "input.2.output").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicToolResultWithoutIDPairsByOrder(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_8","name":"ls","input":{"path":"."}}]},` +
		`{"role":"user","content":[{"type":"tool_result","content":"ok"}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.0.type").String())
	require.Equal(t, "toolu_8", gjson.GetBytes(normalized, "input.0.call_id").String())
	require.JSONEq(t, `{"path":"."}`, gjson.GetBytes(normalized, "input.0.arguments").String())
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "toolu_8", gjson.GetBytes(normalized, "input.1.call_id").String())
	require.Equal(t, "ok", gjson.GetBytes(normalized, "input.1.output").String())
}

// FORK-ANCHOR: legacy-messages-anthropic-variants-test（二开：Anthropic 内容块
// 变体——is_error、document、search_result、image file source、无效 base64 与
// 混合显式/缺失 tool_result id——的回归用例）
func TestNormalizeOpenAIResponsesLegacyIngressAnthropicToolResultIsError(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_err","name":"run","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_err","is_error":true,"content":"boom"}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "Error: boom", gjson.GetBytes(normalized, "input.1.output").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicToolResultIsErrorWithMedia(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_err2","name":"shot","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_err2","is_error":true,"content":[` +
		`{"type":"text","text":"failed"},` +
		`{"type":"image","source":{"type":"url","url":"https://example.com/err.png"}}` +
		`]}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.1.output.#").Int(), "%s", gjson.GetBytes(normalized, "input.1.output").Raw)
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.1.output.0.type").String())
	require.Equal(t, "Error: failed", gjson.GetBytes(normalized, "input.1.output.0.text").String())
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.1.output.1.type").String())
	require.Equal(t, "https://example.com/err.png", gjson.GetBytes(normalized, "input.1.output.1.image_url").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicDocumentAndSearchResultBlocks(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"read this"},` +
		`{"type":"document","title":"spec.pdf","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},` +
		`{"type":"document","title":"uploaded.pdf","source":{"type":"file","file_id":"file_456"}},` +
		`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain note"}},` +
		`{"type":"document","source":{"type":"content","content":[{"type":"text","text":"inline doc"}]}},` +
		`{"type":"search_result","source":"https://example.com","title":"Result title","content":[{"type":"text","text":"snippet"}]}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(6), gjson.GetBytes(normalized, "input.0.content.#").Int(), "%s", normalized)

	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "read this", gjson.GetBytes(normalized, "input.0.content.0.text").String())

	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.0.content.1.type").String())
	require.Equal(t, "spec.pdf", gjson.GetBytes(normalized, "input.0.content.1.filename").String())
	require.Equal(t, "data:application/pdf;base64,AAAA", gjson.GetBytes(normalized, "input.0.content.1.file_data").String())

	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.0.content.2.type").String())
	require.Equal(t, "uploaded.pdf", gjson.GetBytes(normalized, "input.0.content.2.filename").String())
	require.Equal(t, "file_456", gjson.GetBytes(normalized, "input.0.content.2.file_id").String())

	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.3.type").String())
	require.Equal(t, "plain note", gjson.GetBytes(normalized, "input.0.content.3.text").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.4.type").String())
	require.Equal(t, "inline doc", gjson.GetBytes(normalized, "input.0.content.4.text").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.5.type").String())
	require.Equal(t, "Result title\nhttps://example.com\nsnippet", gjson.GetBytes(normalized, "input.0.content.5.text").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicToolResultDocumentAndSearchResult(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_doc","name":"fetch","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_doc","content":[` +
		`{"type":"text","text":"header"},` +
		`{"type":"document","title":"doc.pdf","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},` +
		`{"type":"search_result","source":"https://s","title":"T","content":[{"type":"text","text":"body"}]},` +
		`{"type":"image","source":{"type":"file","file_id":"file_out"}}` +
		`]}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.1.output.#").Int(), "%s", gjson.GetBytes(normalized, "input.1.output").Raw)
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.1.output.0.type").String())
	require.Equal(t, "header", gjson.GetBytes(normalized, "input.1.output.0.text").String())
	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.1.output.1.type").String())
	require.Equal(t, "doc.pdf", gjson.GetBytes(normalized, "input.1.output.1.filename").String())
	require.Equal(t, "data:application/pdf;base64,AAAA", gjson.GetBytes(normalized, "input.1.output.1.file_data").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.1.output.2.type").String())
	require.Equal(t, "T\nhttps://s\nbody", gjson.GetBytes(normalized, "input.1.output.2.text").String())
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.1.output.3.type").String())
	require.Equal(t, "file_out", gjson.GetBytes(normalized, "input.1.output.3.file_id").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicImageFileAndInvalidBase64(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[` +
		`{"type":"image","source":{"type":"file","file_id":"file_img"}},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!not-base64!!!"}}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.0.content.#").Int(), "%s", normalized)
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "file_img", gjson.GetBytes(normalized, "input.0.content.0.file_id").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.1.type").String())
	require.Equal(t, "[image omitted: invalid base64 data]", gjson.GetBytes(normalized, "input.0.content.1.text").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressAnthropicMixedToolResultIDs(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[` +
		`{"type":"tool_use","id":"toolu_a","name":"lookup","input":{"id":1}},` +
		`{"type":"tool_use","id":"toolu_b","name":"lookup","input":{"id":2}}` +
		`]},` +
		`{"role":"user","content":[` +
		`{"type":"tool_result","tool_use_id":"toolu_a","content":"first"},` +
		`{"type":"tool_result","content":"second"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "toolu_a", gjson.GetBytes(normalized, "input.0.call_id").String())
	require.Equal(t, "toolu_b", gjson.GetBytes(normalized, "input.1.call_id").String())
	require.Equal(t, "toolu_a", gjson.GetBytes(normalized, "input.2.call_id").String())
	require.Equal(t, "toolu_b", gjson.GetBytes(normalized, "input.3.call_id").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressKeepsChatContentParts(t *testing.T) {
	// FORK: 上游 0.2.33 起非 Gemini 的 Chat→Responses 转换对 input_audio 返回
	// apicompat.ErrUnsupportedInputAudio（legacy ingress 无平台信息，按非 Gemini 口径拒绝），
	// 本用例不再携带 input_audio 分片；下方断言保留对 audio 伪装成 input_image 的守卫。
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},` +
		`{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,AA=="}},` +
		`{"type":"text","text":"hi"}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(3), gjson.GetBytes(normalized, "input.0.content.#").Int(), "%s", normalized)
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "https://example.com/a.png", gjson.GetBytes(normalized, "input.0.content.0.image_url").String())
	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.0.content.1.type").String())
	require.Equal(t, "a.pdf", gjson.GetBytes(normalized, "input.0.content.1.filename").String())
	require.Equal(t, "input_text", gjson.GetBytes(normalized, "input.0.content.2.type").String())
	require.Equal(t, "hi", gjson.GetBytes(normalized, "input.0.content.2.text").String())
	for _, part := range gjson.GetBytes(normalized, "input.0.content").Array() {
		require.NotContains(t, part.Get("image_url").String(), "data:audio/", "input_audio must not be disguised as an input_image")
		require.NotEqual(t, "input_audio", part.Get("type").String())
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressKeepsPromptAliasAndDropsCommands(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","prompt":"hello","commands":[{"name":"legacy"}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "hello", gjson.GetBytes(normalized, "input").String())
	require.False(t, gjson.GetBytes(normalized, "prompt").Exists())
	require.False(t, gjson.GetBytes(normalized, "commands").Exists())
}

func TestNormalizeOpenAIResponsesLegacyIngressPreservesNativePromptTemplate(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","prompt":{"id":"pmpt_abc","version":"7","variables":{"topic":"ownership"}}}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(body), string(normalized))
	require.Equal(t, "pmpt_abc", gjson.GetBytes(normalized, "prompt.id").String())
	require.False(t, gjson.GetBytes(normalized, "input").Exists())
}

func TestNormalizeOpenAIResponsesLegacyIngressPreservesUnknownPromptShapeWhileDroppingCommands(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","prompt":["one","two"],"commands":[{"name":"legacy"}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "prompt.#").Int())
	require.False(t, gjson.GetBytes(normalized, "input").Exists())
	require.False(t, gjson.GetBytes(normalized, "commands").Exists())
}

// FORK-ANCHOR: legacy-messages-role-and-top-level-fields-test（二开：legacy
// messages 的 response_format / web_search_options 顶层字段转换、非 assistant
// 消息里的 tool_use 与 assistant 消息里的 image/document 内容块保留回归用例）
func TestNormalizeOpenAIResponsesLegacyIngressConvertsResponseFormatAndWebSearchOptions(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"latest"}],"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}},"web_search_options":{"search_context_size":"medium"}}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "messages").Exists())
	require.False(t, gjson.GetBytes(normalized, "response_format").Exists(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "web_search_options").Exists(), "%s", normalized)
	require.Equal(t, "json_schema", gjson.GetBytes(normalized, "text.format.type").String(), "%s", normalized)
	require.Equal(t, "answer", gjson.GetBytes(normalized, "text.format.name").String(), "%s", normalized)
	require.Equal(t, "object", gjson.GetBytes(normalized, "text.format.schema.type").String(), "%s", normalized)
	require.Equal(t, false, gjson.GetBytes(normalized, "text.format.strict").Bool(), "%s", normalized)
	require.Equal(t, int64(1), gjson.GetBytes(normalized, "tools.#").Int(), "%s", normalized)
	require.Equal(t, "web_search", gjson.GetBytes(normalized, "tools.0.type").String(), "%s", normalized)
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressMergedInputConvertsResponseFormatAndWebSearchOptions(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":"latest turn","messages":[{"role":"user","content":"earlier question"}],"response_format":{"type":"json_object"},"web_search_options":{}}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "earlier question", gjson.GetBytes(normalized, "input.0.content").String())
	require.Equal(t, "latest turn", gjson.GetBytes(normalized, "input.1.content").String())
	require.False(t, gjson.GetBytes(normalized, "response_format").Exists(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "web_search_options").Exists(), "%s", normalized)
	require.Equal(t, "json_object", gjson.GetBytes(normalized, "text.format.type").String(), "%s", normalized)
	require.Equal(t, "web_search", gjson.GetBytes(normalized, "tools.0.type").String(), "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressConvertsNonAssistantToolUseBlocks(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[{"type":"text","text":"please run"},{"type":"tool_use","id":"toolu_user","name":"lookup","input":{"q":"x"}}]},` +
		`{"role":"system","content":[{"type":"tool_use","id":"toolu_sys","name":"ping","input":{}}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(3), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "please run", gjson.GetBytes(normalized, "input.0.content.0.text").String())
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	require.Equal(t, "toolu_user", gjson.GetBytes(normalized, "input.1.call_id").String())
	require.Equal(t, "lookup", gjson.GetBytes(normalized, "input.1.name").String())
	require.JSONEq(t, `{"q":"x"}`, gjson.GetBytes(normalized, "input.1.arguments").String())
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.2.type").String(), "%s", normalized)
	require.Equal(t, "toolu_sys", gjson.GetBytes(normalized, "input.2.call_id").String())
	require.Equal(t, "ping", gjson.GetBytes(normalized, "input.2.name").String())
	require.Equal(t, "{}", gjson.GetBytes(normalized, "input.2.arguments").String())
}

func TestNormalizeOpenAIResponsesLegacyIngressPreservesAssistantMediaBlocks(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[` +
		`{"type":"text","text":"diagram follows"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},` +
		`{"type":"document","title":"spec.pdf","source":{"type":"base64","media_type":"application/pdf","data":"BBBB"}}` +
		`]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "assistant", gjson.GetBytes(normalized, "input.0.role").String())
	require.Equal(t, "output_text", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "diagram follows", gjson.GetBytes(normalized, "input.0.content.0.text").String())
	require.Equal(t, "user", gjson.GetBytes(normalized, "input.1.role").String(), "%s", normalized)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.1.content.#").Int(), "%s", normalized)
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.1.content.0.type").String())
	require.Equal(t, "data:image/png;base64,AAAA", gjson.GetBytes(normalized, "input.1.content.0.image_url").String())
	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.1.content.1.type").String())
	require.Equal(t, "spec.pdf", gjson.GetBytes(normalized, "input.1.content.1.filename").String())
	require.Equal(t, "data:application/pdf;base64,BBBB", gjson.GetBytes(normalized, "input.1.content.1.file_data").String())
}

// FORK-ANCHOR: legacy-messages-store-include-not-rewritten-test（二开：legacy 入口不回写
// store/include 的现状锁定；客户端未传时 normalized body 不得凭空出现这两个字段）
func TestNormalizeOpenAIResponsesLegacyIngressDoesNotInjectStoreOrInclude(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "store").Exists(), "未传 store 时不得补写: %s", normalized)
	require.False(t, gjson.GetBytes(normalized, "include").Exists(), "未传 include 时不得补写: %s", normalized)
}

// FORK-ANCHOR: legacy-messages-store-include-not-rewritten-test（二开：客户端显式传入的
// store/include 属于原生 Responses 字段，归一化原值保留、不改写不删除）
func TestNormalizeOpenAIResponsesLegacyIngressKeepsExplicitStoreAndInclude(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"store":true,"include":["code_interpreter_file"]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, gjson.True, gjson.GetBytes(normalized, "store").Type, "%s", normalized)
	require.Equal(t, "code_interpreter_file", gjson.GetBytes(normalized, "include.0").String(), "%s", normalized)
}
