// FORK: Anthropic file_id/document 与 Responses input_file filename/title 双向转换回归测试。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnthropicToResponses_FileAndDocumentContentParts(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-5.4",
		MaxTokens: 128,
		Messages: []AnthropicMessage{{
			Role: "user",
			Content: json.RawMessage(`[
				{"type":"text","text":"read"},
				{"type":"image","source":{"type":"file","file_id":"file_img"}},
				{"type":"document","title":"spec.pdf","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},
				{"type":"document","title":"uploaded.pdf","source":{"type":"file","file_id":"file_doc"}},
				{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain note"}},
				{"type":"document","title":"linked.pdf","source":{"type":"url","url":"https://example.com/a.pdf"}},
				{"type":"document","source":{"type":"content","content":[{"type":"text","text":"inline doc"}]}}
			]`),
		}},
	}

	out, err := AnthropicToResponses(req)
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(out.Input, &items))
	require.Len(t, items, 1)
	require.Equal(t, "user", items[0].Role)

	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(items[0].Content, &parts))
	require.Len(t, parts, 7)

	require.Equal(t, "input_text", parts[0].Type)
	require.Equal(t, "read", parts[0].Text)

	require.Equal(t, "input_image", parts[1].Type)
	require.Equal(t, "file_img", parts[1].FileID, "image source file 必须映射为 input_image.file_id")

	require.Equal(t, "input_file", parts[2].Type)
	require.Equal(t, "spec.pdf", parts[2].Filename)
	require.Equal(t, "data:application/pdf;base64,AAAA", parts[2].FileData)

	require.Equal(t, "input_file", parts[3].Type)
	require.Equal(t, "uploaded.pdf", parts[3].Filename)
	require.Equal(t, "file_doc", parts[3].FileID)

	require.Equal(t, "input_text", parts[4].Type)
	require.Equal(t, "plain note", parts[4].Text)

	require.Equal(t, "input_text", parts[5].Type)
	require.Equal(t, "linked.pdf\nhttps://example.com/a.pdf", parts[5].Text)

	require.Equal(t, "input_text", parts[6].Type)
	require.Equal(t, "inline doc", parts[6].Text)
}

func TestAnthropicToResponses_ToolResultDocumentBecomesInputFileParts(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-5.4",
		MaxTokens: 128,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"Inspect the files"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_doc","name":"Read","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[
				{"type":"tool_result","tool_use_id":"toolu_doc","content":[
					{"type":"text","text":"File metadata"},
					{"type":"image","source":{"type":"file","file_id":"file_img"}},
					{"type":"document","title":"doc.pdf","source":{"type":"file","file_id":"file_doc"}},
					{"type":"document","title":"spec.pdf","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}
				]}
			]`)},
		},
	}

	out, err := AnthropicToResponses(req)
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(out.Input, &items))
	require.Len(t, items, 4)
	require.Equal(t, "function_call_output", items[2].Type)
	require.Equal(t, "toolu_doc", items[2].CallID)
	require.Equal(t, "File metadata", items[2].Output)

	require.Equal(t, "user", items[3].Role)
	var parts []ResponsesContentPart
	require.NoError(t, json.Unmarshal(items[3].Content, &parts))
	require.Len(t, parts, 3, "tool_result 内 image/document 必须按出现顺序附到后续 user 消息：%s", items[3].Content)

	require.Equal(t, "input_image", parts[0].Type)
	require.Equal(t, "file_img", parts[0].FileID)

	require.Equal(t, "input_file", parts[1].Type)
	require.Equal(t, "doc.pdf", parts[1].Filename)
	require.Equal(t, "file_doc", parts[1].FileID)

	require.Equal(t, "input_file", parts[2].Type)
	require.Equal(t, "spec.pdf", parts[2].Filename)
	require.Equal(t, "data:application/pdf;base64,AAAA", parts[2].FileData)
}

func TestResponsesToAnthropic_InputFileDataURIPreservesFilenameAsTitle(t *testing.T) {
	req := decodeResponsesRequestForTest(t, `{"model":"claude-sonnet-4-6","input":[`+
		`{"type":"message","role":"user","content":[`+
		`{"type":"input_text","text":"read"},`+
		`{"type":"input_file","file_data":"data:application/pdf;base64,AAAA","filename":"report.pdf"}`+
		`]},`+
		`{"type":"function_call","call_id":"call_1","name":"view","arguments":"{}"},`+
		`{"type":"function_call_output","call_id":"call_1","output":[`+
		`{"type":"input_text","text":"attached"},`+
		`{"type":"input_file","file_data":"data:application/pdf;base64,BBBB","filename":"tool.pdf"}`+
		`]}]}`)

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)

	var userDocs, toolDocs []AnthropicContentBlock
	for _, msg := range out.Messages {
		for _, block := range parseContentBlocks(msg.Content) {
			switch block.Type {
			case "document":
				userDocs = append(userDocs, block)
			case "tool_result":
				var inner []AnthropicContentBlock
				require.NoError(t, json.Unmarshal(block.Content, &inner))
				for _, ib := range inner {
					if ib.Type == "document" {
						toolDocs = append(toolDocs, ib)
					}
				}
			}
		}
	}

	require.Len(t, userDocs, 1)
	require.Equal(t, "report.pdf", userDocs[0].Title, "user input_file data URI 必须保留 filename 为 title")
	require.NotNil(t, userDocs[0].Source)
	require.Equal(t, "base64", userDocs[0].Source.Type)
	require.Equal(t, "application/pdf", userDocs[0].Source.MediaType)
	require.Equal(t, "AAAA", userDocs[0].Source.Data)

	require.Len(t, toolDocs, 1)
	require.Equal(t, "tool.pdf", toolDocs[0].Title, "function_call_output input_file data URI 必须保留 filename 为 title")
	require.NotNil(t, toolDocs[0].Source)
	require.Equal(t, "base64", toolDocs[0].Source.Type)
	require.Equal(t, "BBBB", toolDocs[0].Source.Data)
}
