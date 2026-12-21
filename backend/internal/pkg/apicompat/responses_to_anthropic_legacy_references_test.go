// FORK: Responses→Anthropic 请求转换对 file_id 媒体引用与 web_search_call 历史项的还原回归测试。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func decodeResponsesRequestForTest(t *testing.T, raw string) *ResponsesRequest {
	t.Helper()
	var req ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	return &req
}

func TestResponsesToAnthropicRequestFileIDSourcesBecomeFileSourceBlocks(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[`+
		`{"type":"input_text","text":"read"},`+
		`{"type":"input_image","file_id":"file_img"},`+
		`{"type":"input_file","file_id":"file_doc","filename":"spec.pdf"}`+
		`]}]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)

	blocks := parseContentBlocks(out.Messages[0].Content)
	require.Len(t, blocks, 3)
	require.Equal(t, "text", blocks[0].Type)
	require.Equal(t, "read", blocks[0].Text)

	require.Equal(t, "image", blocks[1].Type)
	require.NotNil(t, blocks[1].Source)
	require.Equal(t, "file", blocks[1].Source.Type)
	require.Equal(t, "file_img", blocks[1].Source.FileID)
	wire, err := json.Marshal(blocks[1].Source)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"file","file_id":"file_img"}`, string(wire),
		"file source 不应夹带空的 media_type/data")

	require.Equal(t, "document", blocks[2].Type)
	require.Equal(t, "spec.pdf", blocks[2].Title)
	require.NotNil(t, blocks[2].Source)
	require.Equal(t, "file", blocks[2].Source.Type)
	require.Equal(t, "file_doc", blocks[2].Source.FileID)
}

func TestResponsesToAnthropicRequestFunctionOutputFileIDSourcesPreserved(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"function_call","call_id":"call_1","name":"view","arguments":"{}"},`+
		`{"type":"function_call_output","call_id":"call_1","output":[`+
		`{"type":"input_text","text":"attached"},`+
		`{"type":"input_image","file_id":"file_img"},`+
		`{"type":"input_file","file_id":"file_doc","filename":"spec.pdf"}`+
		`]}]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	// FORK: 历史以 function_call 起头时，转换层按 Anthropic「首条必须是 user」不变量前置一条
	// user 占位消息；tool_use/tool_result 配对保持不变，从下标 1 起。
	require.Len(t, out.Messages, 3)
	require.Equal(t, "user", out.Messages[0].Role)

	results := parseContentBlocks(out.Messages[2].Content)
	require.Len(t, results, 1)
	require.Equal(t, "tool_result", results[0].Type)

	var inner []AnthropicContentBlock
	require.NoError(t, json.Unmarshal(results[0].Content, &inner))
	require.Len(t, inner, 3, "tool_result 里的 file_id 媒体不能被静默丢弃：%s", results[0].Content)
	require.Equal(t, "text", inner[0].Type)
	require.Equal(t, "attached", inner[0].Text)

	require.Equal(t, "image", inner[1].Type)
	require.NotNil(t, inner[1].Source)
	require.Equal(t, "file", inner[1].Source.Type)
	require.Equal(t, "file_img", inner[1].Source.FileID)

	require.Equal(t, "document", inner[2].Type)
	require.Equal(t, "spec.pdf", inner[2].Title)
	require.NotNil(t, inner[2].Source)
	require.Equal(t, "file", inner[2].Source.Type)
	require.Equal(t, "file_doc", inner[2].Source.FileID)
}

func TestResponsesToAnthropicRequestWebSearchCallInputRestoresServerToolBlocks(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},`+
		`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"golang generics","sources":[{"type":"url","url":"https://go.dev/doc"}]}},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`+
		`]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)

	blocks := parseContentBlocks(out.Messages[1].Content)
	var serverUse, searchResult, answer *AnthropicContentBlock
	for i := range blocks {
		switch blocks[i].Type {
		case "server_tool_use":
			serverUse = &blocks[i]
		case "web_search_tool_result":
			searchResult = &blocks[i]
		case "text":
			if blocks[i].Text == "answer" {
				answer = &blocks[i]
			}
		}
	}
	require.NotNil(t, serverUse, "web_search_call 应还原 server_tool_use：%s", out.Messages[1].Content)
	require.Equal(t, "srvtoolu_ws_1", serverUse.ID, "native web_search_call 必须沿用 srvtoolu_+item.ID 约定，保留 srvtoolu_ws_ 仿真块前缀供过滤器识别")
	require.Equal(t, "web_search", serverUse.Name)
	require.JSONEq(t, `{"query":"golang generics"}`, string(serverUse.Input))

	require.NotNil(t, searchResult, "web_search_call 应还原 web_search_tool_result：%s", out.Messages[1].Content)
	require.Equal(t, serverUse.ID, searchResult.ToolUseID)
	require.Contains(t, string(searchResult.Content), "https://go.dev/doc")

	require.NotNil(t, answer)
}

func TestResponsesToAnthropicRequestLegacyWebSearchCallRestoresOriginalID(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},`+
		`{"type":"web_search_call","id":"ws_legacy_srvtoolu_abc123","status":"completed","action":{"type":"search","query":"q"}},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`+
		`]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)

	blocks := parseContentBlocks(out.Messages[1].Content)
	var serverUse, searchResult *AnthropicContentBlock
	for i := range blocks {
		switch blocks[i].Type {
		case "server_tool_use":
			serverUse = &blocks[i]
		case "web_search_tool_result":
			searchResult = &blocks[i]
		}
	}
	require.NotNil(t, serverUse, "legacy web_search_call 应还原 server_tool_use：%s", out.Messages[1].Content)
	require.Equal(t, "srvtoolu_abc123", serverUse.ID, "legacy 生成的 ws_legacy_ 前缀应还原原始 srvtoolu_ ID，不拼出仿真块前缀")
	require.NotNil(t, searchResult)
	require.Equal(t, "srvtoolu_abc123", searchResult.ToolUseID)
}

func TestResponsesToAnthropicRequestWebSearchCallNonCompletedStaysDropped(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},`+
		`{"type":"web_search_call","id":"ws_1","status":"failed","action":{"type":"search","query":"q"}},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`+
		`]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)
	require.NotContains(t, string(out.Messages[1].Content), "server_tool_use")
}

func TestResponsesToAnthropicRequestWebSearchCallEmptyIDNeverBareSrvtoolu(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},`+
		`{"type":"web_search_call","id":"","status":"completed","action":{"type":"search","query":"q"}},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`+
		`]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)

	blocks := parseContentBlocks(out.Messages[1].Content)
	var serverUse *AnthropicContentBlock
	for i := range blocks {
		if blocks[i].Type == "server_tool_use" {
			serverUse = &blocks[i]
		}
	}
	require.NotNil(t, serverUse, "空 ID 的 web_search_call 仍应还原 server_tool_use：%s", out.Messages[1].Content)
	require.Equal(t, "srvtoolu_ws_index_1", serverUse.ID, "空 ID 应使用确定性非空回退，不得拼出裸 srvtoolu_")
	require.NotEqual(t, "srvtoolu_", serverUse.ID)
}

func TestChatCompletionsToResponsesLegacyWebSearchEmptyIDUsesDeterministicFallback(t *testing.T) {
	_, items := chatToResponsesInputForTest(t, `{"model":"claude-sonnet-4-6","messages":[`+
		`{"role":"assistant","content":[`+
		`{"type":"server_tool_use","id":"","name":"web_search","input":{"query":"q"}},`+
		`{"type":"text","text":"answer"}`+
		`]}]}`)
	require.NotEmpty(t, items)
	require.Equal(t, "web_search_call", items[0].Type)
	require.Equal(t, "ws_legacy_index_0", items[0].ID, "空 ID 应使用确定性非空回退：%#v", items[0])
}
