package service

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

// runScanCCStream 用固定的 SSE 文本驱动 scanCCStream，返回读取状态与 emit 的 chunk。
func runScanCCStream(t *testing.T, body string) (ccStreamScanState, []apicompat.ChatCompletionsChunk) {
	t.Helper()
	svc := &OpenAIGatewayService{}
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(body))}
	var chunks []apicompat.ChatCompletionsChunk
	st := svc.scanCCStream(nil, resp, nil, "", "test", "req-test", time.Now(), func(chunk *apicompat.ChatCompletionsChunk) {
		chunks = append(chunks, *chunk)
	})
	return st, chunks
}

// TestScanCCStream_SingleLineDataUnchanged 是单行 data 的对照用例：行为必须与
// 累积改造前完全一致——逐 chunk emit、[DONE] 停止、usage 保留。
func TestScanCCStream_SingleLineDataUnchanged(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}`,
		`data: {"id":"c2","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	st, chunks := runScanCCStream(t, body)

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 3)
	require.Equal(t, "hello", *chunks[0].Choices[0].Delta.Content)
	require.Equal(t, " world", *chunks[1].Choices[0].Delta.Content)
	require.Equal(t, 5, st.Usage.InputTokens)
	require.Equal(t, 2, st.Usage.OutputTokens)
}

// TestScanCCStream_MultiLineDataFrameParsedAndEmitted 验证被拆成多行 data 的
// JSON 按 SSE 规范以 \n 拼接后能被解析并 emit。
func TestScanCCStream_MultiLineDataFrameParsedAndEmitted(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1",`,
		`data: "choices":[{"index":0,"delta":{"content":"multi"}}]}`,
		``,
		`data: {"id":"c2","choices":[{"index":0,"delta":{"content":"line"},`,
		`data: "finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 2, "both multi-line frames must be emitted")
	require.Equal(t, "c1", chunks[0].ID)
	require.Equal(t, "multi", *chunks[0].Choices[0].Delta.Content)
	require.Equal(t, "c2", chunks[1].ID)
	require.Equal(t, "line", *chunks[1].Choices[0].Delta.Content)
	require.NotNil(t, chunks[1].Choices[0].FinishReason)
	require.Equal(t, "stop", *chunks[1].Choices[0].FinishReason)
}

// TestScanCCStream_DoneSentinelRecognized 覆盖 [DONE] 单独成行、与数据同帧、
// 以及跟在未闭合多行帧之后三种形态；SawDone 语义不变。
func TestScanCCStream_DoneSentinelRecognized(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		body := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n"
		st, chunks := runScanCCStream(t, body)
		require.True(t, st.SawDone)
		require.NoError(t, st.Err)
		require.Len(t, chunks, 1)
	})

	t.Run("inside_multi_line_frame", func(t *testing.T) {
		body := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\ndata: [DONE]\n\n"
		st, chunks := runScanCCStream(t, body)
		require.True(t, st.SawDone)
		require.NoError(t, st.Err)
		require.Len(t, chunks, 1)
	})

	t.Run("after_incomplete_frame", func(t *testing.T) {
		body := "data: {\"id\":\"broken\",\ndata: [DONE]\n\n"
		st, chunks := runScanCCStream(t, body)
		require.True(t, st.SawDone)
		require.NoError(t, st.Err)
		require.Empty(t, chunks)
	})

	t.Run("missing_done", func(t *testing.T) {
		body := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"
		st, chunks := runScanCCStream(t, body)
		require.False(t, st.SawDone)
		require.NoError(t, st.Err)
		require.Len(t, chunks, 1)
	})
}

// TestScanCCStream_BrokenFrameDoesNotPoisonNextFrame 验证空行边界处解析失败的
// 帧被丢弃（记 warn），后续正常帧照常处理。
func TestScanCCStream_BrokenFrameDoesNotPoisonNextFrame(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"broken",`,
		``,
		`data: {"id":"ok","choices":[{"index":0,"delta":{"content":"recovered"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 1)
	require.Equal(t, "ok", chunks[0].ID)
	require.Equal(t, "recovered", *chunks[0].Choices[0].Delta.Content)
}
