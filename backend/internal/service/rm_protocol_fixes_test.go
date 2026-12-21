//go:build unit

// FORK: R→M 方向协议合规修复回归用例（缓冲组装工具参数种子/delta 二选一、缺 index 回退、
// 帧累积器容错 data-only 帧与帧 event 名回填、帧尾无空行收尾、错误体 error.type）。

package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// rmSeedPlusDeltaStream 上游在 content_block_start 内联完整 input，随后又发同值 input_json_delta。
func rmSeedPlusDeltaStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_seed","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":"","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_seed","name":"read","input":{"a":1}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
	}, "\n")
}

// rmSeedOnlyStream 只在内联 input 给参数，没有 input_json_delta。
func rmSeedOnlyStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_seedonly","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":"","usage":{"input_tokens":8}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_seedonly","name":"read","input":{"thread_id":"7"}}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
	}, "\n")
}

// rmMissingIndexDeltaStream content_block_delta 不带 index，只有唯一在开块可回退。
func rmMissingIndexDeltaStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_noidx","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":"","usage":{"input_tokens":6}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_noidx","name":"read","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"q\":1}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
	}, "\n")
}

func rmBufferedArguments(t *testing.T, stream string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(stream))}
	_, err := (&GatewayService{}).handleResponsesBufferedStreamingResponse(
		resp, c, "claude-sonnet-4-5", "claude-sonnet-4-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)

	var body struct {
		Output []struct {
			Type      string `json:"type"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Output, 1)
	require.Equal(t, "function_call", body.Output[0].Type)
	return body.Output[0].Arguments
}

// R→M#3：start 内联 input 与 input_json_delta 不得字符串拼接成 {"a":1}{"a":1}。
func TestRMBufferedToolInputDeltasBeatSeed(t *testing.T) {
	t.Parallel()
	args := rmBufferedArguments(t, rmSeedPlusDeltaStream())
	require.JSONEq(t, `{"a":1}`, args)
}

// R→M#3：只有内联种子（无 delta）时用种子，且结算为合法 JSON。
func TestRMBufferedToolInputSeedUsedWithoutDeltas(t *testing.T) {
	t.Parallel()
	args := rmBufferedArguments(t, rmSeedOnlyStream())
	require.JSONEq(t, `{"thread_id":"7"}`, args)
}

// R→M#3/scene-11：缺 index 的 input_json_delta 回退应用到唯一在开块，不整条丢弃。
func TestRMBufferedToolInputMissingIndexFallback(t *testing.T) {
	t.Parallel()
	args := rmBufferedArguments(t, rmMissingIndexDeltaStream())
	require.JSONEq(t, `{"q":1}`, args)
}

// R→M#4：data-only 帧（无 event 行）与帧尾没有空行收尾的 message_stop 都要被处理。
func TestRMStreamingDataOnlyAndUnterminatedFinalFrame(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	// 全部帧都没有 event 行；最后一帧后没有空行收尾。
	stream := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_dataonly","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":"","usage":{"input_tokens":3}}}`,
		``,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`data: {"type":"message_stop"}`,
	}, "\n")
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(stream))}

	_, err := (&GatewayService{}).handleResponsesStreamingResponse(
		resp, c, "claude-sonnet-4-5", "claude-sonnet-4-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)

	body := rec.Body.String()
	require.Contains(t, body, `event: response.created`)
	require.Contains(t, body, `event: response.completed`)
	require.Contains(t, body, `"text":"hi"`)
	require.NotContains(t, body, `response.failed`)
}

// R→M#4：帧 event 名在 data 之前给出且 payload 缺 type 时用帧名回填。
func TestRMStreamingFrameEventNameBackfillsType(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"message":{"id":"msg_backfill","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":"","usage":{"input_tokens":3}}}`,
		``,
		`event: content_block_start`,
		`data: {"index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"index":0}`,
		``,
		`event: message_stop`,
		`data: {}`,
		``,
	}, "\n")
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(stream))}

	_, err := (&GatewayService{}).handleResponsesStreamingResponse(
		resp, c, "claude-sonnet-4-5", "claude-sonnet-4-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), `event: response.completed`)
	require.Contains(t, rec.Body.String(), `"text":"ok"`)
}

// R→M#8：错误体按 {type, code, param, message} 输出，4xx 用 invalid_request_error。
func TestWriteResponsesErrorBodyCarriesType(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		status   int
		wantType string
	}{
		{http.StatusBadRequest, "invalid_request_error"},
		{http.StatusTooManyRequests, "rate_limit_error"},
		{http.StatusBadGateway, "server_error"},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		writeResponsesError(c, tc.status, "server_error", "boom")
		require.Equal(t, tc.status, rec.Code)
		require.Equal(t, tc.wantType, gjsonType(rec.Body.Bytes()))
	}
}

func gjsonType(body []byte) string {
	var v struct {
		Error struct {
			Type  string `json:"type"`
			Code  any    `json:"code"`
			Param any    `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Error.Type
}
