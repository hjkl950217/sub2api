//go:build unit

// FORK: CC SSE 扫描器 pendingData 坏帧恢复与上限用例（无空行时坏行不污染后续正常 chunk）。

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 坏 JSON 行后没有空行分隔，紧跟的正常 chunk 必须被单独解析并 emit。
func TestScanCCStream_BadFrameWithoutBlankLineRecoversOnNextChunk(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"broken",`,
		`data: {"id":"ok","choices":[{"index":0,"delta":{"content":"recovered"}}]}`,
		`data: [DONE]`,
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 1)
	require.Equal(t, "ok", chunks[0].ID)
	require.Equal(t, "recovered", *chunks[0].Choices[0].Delta.Content)
}

// 坏帧后紧跟的是流内 error 帧（无空行）：单独解析后仍按流内错误终止。
func TestScanCCStream_BadFrameWithoutBlankLineThenErrorFrame(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"broken",`,
		`data: {"error":{"message":"boom"}}`,
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.Error(t, st.Err)
	require.Empty(t, chunks)
}

// 持续无法解析的行超过 pendingData 上限后应被丢弃，后续正常 chunk 不被拖死。
func TestScanCCStream_OversizedPendingFrameDroppedAndStreamRecovers(t *testing.T) {
	lines := make([]string, 0, 204)
	for i := 0; i < 200; i++ {
		lines = append(lines, `data: {"broken":`)
	}
	lines = append(lines,
		`data: {"id":"ok","choices":[{"index":0,"delta":{"content":"after-limit"}}]}`,
		`data: [DONE]`,
	)

	st, chunks := runScanCCStream(t, strings.Join(lines, "\n"))

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 1)
	require.Equal(t, "ok", chunks[0].ID)
	require.Equal(t, "after-limit", *chunks[0].Choices[0].Delta.Content)
}

// 字节上限（:474 累积分支）：两行各约 2.1MB 的坏帧累积后超过 ccPendingDataMaxBytes，
// 丢弃后后续行不会被拼成合法 chunk。若上限未生效，line3 会把三行拼成合法 JSON 并 emit poison。
func TestScanCCStream_OversizedPendingAccumulatedBytesDropped(t *testing.T) {
	pad := strings.Repeat("a", 2*1024*1024+1024)
	lines := []string{
		`data: {"id":"poison","pad":"` + pad + `",`,
		`data: "choices":[{"index":0,"delta":{"content":"poison"},"pad":"` + pad + `"}]`,
		`data: }`,
		`data: {"id":"ok","choices":[{"index":0,"delta":{"content":"after-bytes-limit"}}]}`,
		`data: [DONE]`,
	}

	st, chunks := runScanCCStream(t, strings.Join(lines, "\n"))

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 1, "超限坏帧必须被丢弃，不得被后续行拼成 poison chunk")
	require.Equal(t, "ok", chunks[0].ID)
	require.Equal(t, "after-bytes-limit", *chunks[0].Choices[0].Delta.Content)
}

// 字节上限（:490 单行分支）：单行坏帧超过 ccPendingDataMaxBytes 直接丢弃，不常驻 pendingData。
// 若上限未生效，line2 会把它补成合法 JSON 并 emit poison。
func TestScanCCStream_OversizedSingleLineBytesDropped(t *testing.T) {
	pad := strings.Repeat("a", 4*1024*1024+1024)
	lines := []string{
		`data: {"id":"poison","choices":[{"index":0,"delta":{"content":"poison"}}],"pad":"` + pad + `",`,
		`data: "object":"chat.completion.chunk"}`,
		`data: {"id":"ok","choices":[{"index":0,"delta":{"content":"after-single-limit"}}]}`,
		`data: [DONE]`,
	}

	st, chunks := runScanCCStream(t, strings.Join(lines, "\n"))

	require.True(t, st.SawDone)
	require.NoError(t, st.Err)
	require.Len(t, chunks, 1, "超限单行坏帧必须被丢弃，不得被后续行拼成 poison chunk")
	require.Equal(t, "ok", chunks[0].ID)
	require.Equal(t, "after-single-limit", *chunks[0].Choices[0].Delta.Content)
}
