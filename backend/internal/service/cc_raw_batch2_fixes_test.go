//go:build unit

// FORK: C→C 流式批次修复回归用例（终止后读错误 flush、确定性流内错误头/事件行、
// 多行帧变换、空 data 行、首输出/静默拒绝谓词、thinking_effort_mode 计费档位）。
package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func ccRawStreamTestService(upstreamBody string, readErr error) (*OpenAIGatewayService, *gin.Context, *httptest.ResponseRecorder, []byte) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	var r io.Reader = strings.NewReader(upstreamBody)
	if readErr != nil {
		r = &streamReadCloser{payload: []byte(upstreamBody), err: readErr}
	}
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(r),
	}}
	return &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}, c, rec, body
}

func TestForwardAsRawChatCompletions_TerminalThenReadErrorFlushesBufferedLines(t *testing.T) {
	upstreamBody := "data: {\"id\":\"chatcmpl_term\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5.4\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	svc, c, rec, body := ccRawStreamTestService(upstreamBody, io.ErrUnexpectedEOF)

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	out := rec.Body.String()
	require.Contains(t, out, `"finish_reason":"stop"`, "终止帧已收到时不得因后续读错误返回空 200")
}

func TestForwardAsRawChatCompletions_DeterministicStreamErrorWritesHeadersAndEventLine(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_pre","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		"",
		"event: error",
		`data: {"error":{"type":"content_policy_violation","message":"content policy violation"}}`,
		"",
	}, "\n")
	svc, c, rec, body := ccRawStreamTestService(upstreamBody, nil)

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.Error(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
	out := rec.Body.String()
	require.Contains(t, out, "event: error")
	require.Contains(t, out, `"content_policy_violation"`)
}

func TestForwardAsRawChatCompletions_MultilineFrameAppliesModelRewrite(t *testing.T) {
	body := []byte(`{"model":"public","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ml","object":"chat.completion.chunk","model":"ZHIPU/GLM-5.3",`,
		`data: "choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"public": "ZHIPU/GLM-5.3"}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	out := rec.Body.String()
	require.Contains(t, out, `"model":"public"`, "多行 data 帧也必须回写客户端模型名")
	require.Contains(t, out, `"content":"hi"`)
}

func TestForwardAsRawChatCompletions_EmptyDataLineIgnored(t *testing.T) {
	upstreamBody := strings.Join([]string{
		"data:",
		"",
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	svc, c, rec, body := ccRawStreamTestService(upstreamBody, nil)

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"content":"ok"`)
}

func TestCCPayloadHasModelOutputAndSilentRefusalPredicates(t *testing.T) {
	require.False(t, ccPayloadHasModelOutput(`{"choices":[{"index":0,"delta":{"function_call":null}}]}`), "显式 null 不算输出")
	require.False(t, ccPayloadHasModelOutput(`{"choices":[{"index":0,"delta":{"tool_calls":null}}]}`), "显式 null 不算输出")
	require.False(t, ccPayloadHasModelOutput(`{"choices":[{"index":0,"delta":{"tool_calls":[]}}]}`), "空数组不算输出")
	require.False(t, ccPayloadHasModelOutput(`{"choices":[{"index":0,"delta":{"reasoning":"   "}}]}`), "空白推理不算输出")
	require.True(t, ccPayloadHasModelOutput(`{"choices":[{"index":0,"delta":{"thinking":"plan"}}]}`), "thinking 别名算输出")

	d := newOpenAIChatSilentRefusalDetector(0)
	d.observeChatChoicesPayload([]byte(`{"choices":[{"index":0,"delta":{"function_call":null,"tool_calls":[]}}]}`))
	require.False(t, d.sawToolCall)
	require.False(t, d.sawFunctionCall)
	d.observeChatChoicesPayload([]byte(`{"choices":[{"index":0,"delta":{"thinking":"plan"}}]}`))
	require.True(t, d.sawReasoning, "thinking 别名算已产出")
}

func TestForwardAsRawChatCompletions_ThinkingEffortModeBillingMatchesOutbound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"m","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chatcmpl_eff","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	ctx := WithRequestedThinkingEffort(context.Background(), "xhigh")
	account := agHubThinkingAccount(ThinkingEffortModeOff)

	result, err := svc.forwardAsRawChatCompletions(ctx, c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, gjson.GetBytes(upstream.lastBody, "reasoning_effort").Exists(), "off 模式上游不应带档位")
	require.Nil(t, result.ReasoningEffort, "off 模式计费档位必须与出站一致（空）")
}
