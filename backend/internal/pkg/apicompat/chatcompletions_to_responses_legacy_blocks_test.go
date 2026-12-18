// FORK: Chat→Responses 请求转换对 legacy Anthropic 内容块、gAAAA 密文与媒体占位降级的回归测试。

package apicompat

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func chatToResponsesInputForTest(t *testing.T, body string) (string, []ResponsesInputItem) {
	t.Helper()
	var req ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	out, err := ChatCompletionsToResponses(&req)
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(out.Input, &items))
	return string(out.Input), items
}

func TestChatCompletionsToResponsesLegacyThinkingCiphertextByTarget(t *testing.T) {
	const rawTemplate = `{"model":%q,"messages":[` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"plan","signature":"gAAAA_cipher"},` +
		`{"type":"text","text":"done"}` +
		`]}]}`

	t.Run("gpt_reasoning_keeps_raw_ciphertext", func(t *testing.T) {
		raw, items := chatToResponsesInputForTest(t, fmt.Sprintf(rawTemplate, "gpt-5.4"))
		require.NotContains(t, raw, "anthropic-thinking-v1:", "GPT 密文不能封进 Anthropic 信封：%s", raw)
		require.NotEmpty(t, items)
		require.Equal(t, "reasoning", items[0].Type)
		require.Equal(t, "gAAAA_cipher", items[0].EncryptedContent)
		require.NotNil(t, items[0].Summary)
		require.Len(t, *items[0].Summary, 1)
		require.Equal(t, "plan", (*items[0].Summary)[0].Text)
	})

	t.Run("non_gpt_target_drops_foreign_ciphertext", func(t *testing.T) {
		raw, items := chatToResponsesInputForTest(t, fmt.Sprintf(rawTemplate, "claude-sonnet-4-6"))
		require.NotContains(t, raw, "gAAAA_cipher", "非 GPT 目标不得带走外来密文：%s", raw)
		require.NotContains(t, raw, "anthropic-thinking-v1:", "%s", raw)
		require.NotEmpty(t, items)
		require.Equal(t, "reasoning", items[0].Type)
		require.Empty(t, items[0].EncryptedContent)
		require.NotNil(t, items[0].Summary)
		require.Len(t, *items[0].Summary, 1)
		require.Equal(t, "plan", (*items[0].Summary)[0].Text)
	})
}

func TestChatCompletionsToResponsesLegacySignedThinkingStillEnveloped(t *testing.T) {
	raw, items := chatToResponsesInputForTest(t, `{"model":"claude-sonnet-4-6","messages":[`+
		`{"role":"assistant","content":[`+
		`{"type":"thinking","thinking":"plan","signature":"sig_abc"},`+
		`{"type":"text","text":"done"}`+
		`]}]}`)
	require.NotEmpty(t, items)
	require.Equal(t, "reasoning", items[0].Type)
	require.NotEmpty(t, items[0].EncryptedContent)
	require.Contains(t, items[0].EncryptedContent, "anthropic-thinking-v1:")
	require.NotContains(t, raw, "sig_abc")
}

func TestChatCompletionsToResponsesLegacyMediaBlocksDegradeWithoutPayload(t *testing.T) {
	const payload = "QUJDREVGRw=="
	raw, items := chatToResponsesInputForTest(t, `{"model":"gpt-5.4","messages":[`+
		`{"role":"assistant","content":[`+
		`{"type":"text","text":"caption"},`+
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,`+payload+`"}},`+
		`{"type":"input_image","file_id":"file_img_1"},`+
		`{"type":"file","file":{"filename":"secret.pdf","file_data":"data:application/pdf;base64,`+payload+`"}},`+
		`{"type":"input_audio","input_audio":{"data":"`+payload+`","format":"wav"}}`+
		`]}]}`)
	require.NotContains(t, raw, payload, "媒体分片不能把 base64/data URI 载荷倒进正文：%s", raw)
	require.NotContains(t, raw, "data:image/png;base64", "%s", raw)
	require.NotContains(t, raw, "data:application/pdf;base64", "%s", raw)
	require.NotEmpty(t, items)
	require.Equal(t, "message", items[0].Type)
	require.Equal(t, "assistant", items[0].Role)
	content := string(items[0].Content)
	require.Contains(t, content, "caption")
	require.Equal(t, 2, strings.Count(content, "[image block]"), "image_url 与 input_image 两个图片分片都要降级保留：%s", content)
	require.Contains(t, content, "[file block: secret.pdf]")
	require.Contains(t, content, "[input_audio block]")
}

func TestChatCompletionsToResponsesLegacyWebSearchCallIDMarker(t *testing.T) {
	_, items := chatToResponsesInputForTest(t, `{"model":"claude-sonnet-4-6","messages":[`+
		`{"role":"assistant","content":[`+
		`{"type":"server_tool_use","id":"srvtoolu_abc","name":"web_search","input":{"query":"q"}},`+
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_abc","content":[{"type":"web_search_result","url":"https://go.dev/doc","title":"Generics"}]},`+
		`{"type":"text","text":"answer"}`+
		`]}]}`)
	require.NotEmpty(t, items)
	require.Equal(t, "web_search_call", items[0].Type)
	require.Equal(t, "ws_legacy_srvtoolu_abc", items[0].ID,
		"legacy 生成的 web_search_call.id 必须带独立前缀并保留原始 ID，避免与 native srvtoolu_ws_ 约定混淆")
	require.NotNil(t, items[0].Action)
	require.Equal(t, "q", items[0].Action.Query)
}
