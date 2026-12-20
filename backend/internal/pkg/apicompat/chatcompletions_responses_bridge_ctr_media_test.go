// FORK: C→R 方向第 2 轮修复回归测试（Responses→Chat 请求方向 input_file 与仅 file_id 的 input_image 不再被静默丢弃）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func ctrChatRequestMessages(t *testing.T, input string) []ChatMessage {
	t.Helper()
	out, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{
		Model: "gpt-4o",
		Input: json.RawMessage(input),
	})
	require.NoError(t, err)
	return out.Messages
}

func TestResponsesToChatCompletionsRequest_InputFileAndFileIDImageParts(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[{"role":"user","content":[`+
		`{"type":"input_text","text":"see files"},`+
		`{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,AA=="},`+
		`{"type":"input_file","file_id":"file_123"},`+
		`{"type":"input_image","file_id":"file_img_1"}`+
		`]}]`)
	require.Len(t, messages, 1)
	require.Equal(t, "user", messages[0].Role)

	var parts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[0].Content, &parts))
	require.Len(t, parts, 4)
	require.Equal(t, "text", parts[0].Type)
	require.Equal(t, "see files", parts[0].Text)

	require.Equal(t, "file", parts[1].Type)
	require.NotNil(t, parts[1].File)
	require.Equal(t, "a.pdf", parts[1].File.Filename)
	require.Equal(t, "data:application/pdf;base64,AA==", parts[1].File.FileData)

	require.Equal(t, "file", parts[2].Type)
	require.NotNil(t, parts[2].File)
	require.Equal(t, "file_123", parts[2].File.FileID)

	require.Equal(t, "image_url", parts[3].Type)
	require.NotNil(t, parts[3].ImageURL)
	require.Equal(t, "", parts[3].ImageURL.URL)
	require.Equal(t, "file_img_1", parts[3].ImageURL.FileID)
}

func TestResponsesToChatCompletionsRequest_TopLevelInputFileItem(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[`+
		`{"type":"input_file","filename":"top.txt","file_data":"data:text/plain;base64,AA=="},`+
		`{"type":"input_image","file_id":"file_img_2"},`+
		`{"type":"input_text","text":"after"}`+
		`]`)
	require.Len(t, messages, 3)
	require.Equal(t, "user", messages[0].Role)
	require.Equal(t, "user", messages[1].Role)
	require.Equal(t, "user", messages[2].Role)

	var fileParts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[0].Content, &fileParts))
	require.Len(t, fileParts, 1)
	require.Equal(t, "file", fileParts[0].Type)
	require.NotNil(t, fileParts[0].File)
	require.Equal(t, "top.txt", fileParts[0].File.Filename)
	require.Equal(t, "data:text/plain;base64,AA==", fileParts[0].File.FileData)

	var imageParts []ChatContentPart
	require.NoError(t, json.Unmarshal(messages[1].Content, &imageParts))
	require.Len(t, imageParts, 1)
	require.Equal(t, "image_url", imageParts[0].Type)
	require.NotNil(t, imageParts[0].ImageURL)
	require.Equal(t, "file_img_2", imageParts[0].ImageURL.FileID)

	require.JSONEq(t, `"after"`, string(messages[2].Content))
}

func TestResponsesToChatCompletionsRequest_EmptyInputFileAndImageSkipped(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[{"role":"user","content":[`+
		`{"type":"input_text","text":"hi"},`+
		`{"type":"input_file","filename":"empty.pdf"},`+
		`{"type":"input_image"}`+
		`]}]`)
	require.Len(t, messages, 1)
	require.JSONEq(t, `"hi"`, string(messages[0].Content))
	require.NotContains(t, string(messages[0].Content), "file")
}

func TestResponsesToChatCompletionsRequest_TopLevelEmptyInputFileAndImageSkipped(t *testing.T) {
	messages := ctrChatRequestMessages(t, `[`+
		`{"type":"input_text","text":"hi"},`+
		`{"type":"input_file","filename":"empty.pdf"},`+
		`{"type":"input_file","file_id":""},`+
		`{"type":"input_image"},`+
		`{"type":"input_image","file_id":""}`+
		`]`)
	require.Len(t, messages, 1, "顶层空 input_file/input_image 不得产出 content:\"\" 的 user 消息")
	require.Equal(t, "user", messages[0].Role)
	require.JSONEq(t, `"hi"`, string(messages[0].Content))
}
