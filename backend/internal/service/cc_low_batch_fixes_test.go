//go:build unit

// FORK: C→C 直转低危修复回归用例（CC-12 [DONE] 停止读取、CC-17 多行帧保留原始字节、
// CC-18 流式 usage 合并 image_gen、CC-20 pending 上限与坏帧恢复、CC-22 终止判定严格化、
// CC-27 模型回写后的 SSE 前缀规范化）。

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ---------- CC-12：[DONE] 后停止读取 ----------

// [DONE] 后上游挂住不关连接：立即停止读取并按正常收流计费，不等读间隔超时。
func TestForwardAsRawChatCompletions_DoneSentinelStopsReadingBeforeIdleTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	frames := `data: {"id":"chatcmpl_done","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl_done","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}` + "\n\n" +
		"data: [DONE]\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_done_stop"}},
		Body:       newHangingUpstreamBody(t, frames),
	}}
	svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

	var result *OpenAIForwardResult
	var err error
	requireReturnsWithin(t, 900*time.Millisecond, func() {
		result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 4, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}

// [DONE] 事件带 event: 行时同样在首个完整 [DONE] 处停止，事件行与 [DONE] 都写给客户端。
func TestForwardAsRawChatCompletions_DoneWithEventLineStopsReading(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	frames := `data: {"id":"chatcmpl_done_ev","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
		"event: done\n" +
		"data: [DONE]\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_done_event"}},
		Body:       newHangingUpstreamBody(t, frames),
	}}
	svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

	var result *OpenAIForwardResult
	var err error
	requireReturnsWithin(t, 900*time.Millisecond, func() {
		result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	out := rec.Body.String()
	require.Contains(t, out, "event: done")
	require.Contains(t, out, "data: [DONE]")
}

// [DONE] 之后尾随的畸形 data 行：已停止读取，不再把已完成的流按畸形 chunk 处理。
func TestForwardAsRawChatCompletions_TrailingMalformedLineAfterDoneDoesNotFailStream(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_tail","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
		`data: {"id":"chatcmpl_tail","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		"",
		"data: [DONE]",
		"",
		`data: {"trailing":`,
		"",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 2, result.Usage.InputTokens)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}

// ---------- CC-17：多行帧行边界空白保留原始字节 ----------

// 上游在 JSON 字符串值内部的空白处拆行（行尾空白属于上一行字符串值、行首空白属于
// 下一行字符串值）：拼接必须保留原始字节，客户端不得收到被 TrimSpace 吃掉空白的改写版。
func TestForwardAsRawChatCompletions_MultilineFrameBoundaryWhitespacePreserved(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ws","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"foo `,
		`data:  bar"}}]}`,
		"",
		`data: {"id":"chatcmpl_ws","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	rec, _, err := runRawChatStream(t, upstreamBody, nil)
	out := rec.Body.String()
	require.NotContains(t, out, `"content":"foo\nbar"`, "不得交付被 TrimSpace 吃掉行边界空白的改写版")
	if err == nil {
		require.Contains(t, out, `"content":"foo \n bar"`, "拼接应保留行边界原始字节")
	}
}

// ---------- CC-18：流式 usage 合并 tool_usage.image_gen ----------

func TestForwardAsRawChatCompletions_StreamUsageMergesHostedImageGenToolUsage(t *testing.T) {
	tests := []struct {
		name       string
		usageChunk string
	}{
		{
			name:       "top-level tool_usage",
			usageChunk: `{"id":"chatcmpl_img","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":5},"output_tokens_details":{"image_tokens":7}}}}`,
		},
		{
			name:       "response.tool_usage",
			usageChunk: `{"id":"chatcmpl_img","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2},"response":{"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":5},"output_tokens_details":{"image_tokens":7}}}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamBody := strings.Join([]string{"data: " + tt.usageChunk, "", "data: [DONE]", ""}, "\n")
			_, result, err := runRawChatStream(t, upstreamBody, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 3, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.Equal(t, 5, result.Usage.ImageInputTokens)
			require.Equal(t, 7, result.Usage.ImageOutputTokens)
		})
	}
}

// ---------- CC-20：pendingData 上限与坏帧恢复 ----------

// 坏帧后漏发空行、紧跟正常帧：当前行单独能解析时应丢弃坏累积帧并恢复处理正常帧。
func TestForwardAsRawChatCompletions_BadFrameWithoutBlankLineRecoversOnNextChunk(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"broken",`,
		`data: {"id":"chatcmpl_rec","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"recovered"}}]}`,
		"data: [DONE]",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"content":"recovered"`)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}

// 字节上限：两行各约 2MB 的坏帧累积超过 4MB 后丢弃，不得被第三行拼成 poison chunk。
func TestForwardAsRawChatCompletions_OversizedPendingAccumulatedBytesDropped(t *testing.T) {
	pad := strings.Repeat("a", 2*1024*1024+1024)
	upstreamBody := strings.Join([]string{
		`data: {"id":"poison","pad":"` + pad + `",`,
		`data: "choices":[{"index":0,"delta":{"content":"poison"},"pad":"` + pad + `"}]`,
		`data: }`,
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"after-bytes-limit"}}]}`,
		"data: [DONE]",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotContains(t, rec.Body.String(), "poison", "超限坏帧必须被丢弃，不得拼成 poison chunk 交付")
	require.Contains(t, rec.Body.String(), `"content":"after-bytes-limit"`)
}

// 行数上限：持续无法解析的行超过 64 行后丢弃，后续正常 chunk 不被拖死。
func TestForwardAsRawChatCompletions_OversizedPendingLinesDroppedAndStreamRecovers(t *testing.T) {
	lines := make([]string, 0, 204)
	for i := 0; i < 200; i++ {
		lines = append(lines, `data: {"broken":`)
	}
	lines = append(lines,
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"after-limit"}}]}`,
		"data: [DONE]",
	)
	rec, result, err := runRawChatStream(t, strings.Join(lines, "\n"), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"content":"after-limit"`)
}

// ---------- CC-22：终止判定严格化 ----------

// 中途空 usage 帧不得掩盖真实截断：usage:{} 之后 EOF（无 [DONE]/finish/有效 usage）按截断处理。
func TestForwardAsRawChatCompletions_EmptyUsageChunkDoesNotMaskTruncation(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_mask","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"half"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_mask","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{}}`,
		"",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)
	require.Error(t, err)
	require.NotNil(t, result)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "已写出语义字节后不得再 failover")
	code, _, ok := OpenAIUpstreamStreamReadErrorDetails(err)
	require.True(t, ok)
	require.Equal(t, OpenAIUpstreamStreamTruncatedCode, code)
	require.Contains(t, rec.Body.String(), `"content":"half"`)
}

// 末尾全 0 合法 usage（带可识别 token 字段）仍算终止信号，不判截断。
func TestForwardAsRawChatCompletions_ZeroTokenUsageChunkWithoutDoneStillTerminates(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_zero","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_zero","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		"",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"content":"ok"`)
}

// 仅 total_tokens 的非标准 usage 不算终止信号（锁定当前口径：按不终止处理，EOF 判截断）。
func TestForwardAsRawChatCompletions_TotalTokensOnlyUsageDoesNotTerminate(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_tt","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_tt","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"total_tokens":5}}`,
		"",
	}, "\n")
	_, result, err := runRawChatStream(t, upstreamBody, nil)
	require.Error(t, err)
	require.NotNil(t, result)
	code, _, ok := OpenAIUpstreamStreamReadErrorDetails(err)
	require.True(t, ok)
	require.Equal(t, OpenAIUpstreamStreamTruncatedCode, code)
}

// ---------- CC-27：模型回写命中后 SSE 前缀规范化 ----------

// replaceModelInSSELine 命中模型回写时统一返回 "data: " + 内容，
// `data:{...}`（无空格）与 `data:  {...}`（双空格）前缀都规范化为单空格。
func TestForwardAsRawChatCompletions_ModelRewriteNormalizesSSEDataPrefix(t *testing.T) {
	for _, prefix := range []string{"data:", "data:  "} {
		t.Run(strings.ReplaceAll(prefix, " ", "_"), func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			body := []byte(`{"model":"public","messages":[{"role":"user","content":"hello"}],"stream":true}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			chunk := `{"id":"chatcmpl_pfx","object":"chat.completion.chunk","model":"zhipu/glm-5.3","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
			upstreamBody := prefix + chunk + "\n\n" + "data: [DONE]\n\n"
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
			require.Contains(t, out, `data: {"id":"chatcmpl_pfx"`, "模型回写命中后应规范化为单空格 data: 前缀")
			require.Contains(t, out, `"model":"public"`)
			require.NotContains(t, out, prefix+`{"id"`, "不得保留未规范化的原始前缀")
		})
	}
}

// ---------- CC-27：Cline 式信封分片的模型回写 ----------

// 流式信封分片没有顶层 model，模型名在 data.model；顶层缺失时回写信封内字段，
// SSE 前缀保持规范化的 "data: "。
func TestReplaceModelInSSELine_EnvelopedModelRewritten(t *testing.T) {
	svc := &OpenAIGatewayService{}

	t.Run("data.model rewritten when top-level absent", func(t *testing.T) {
		line := `data: {"success":true,"data":{"model":"zhipu/glm-5.3","choices":[]}}`
		out := svc.replaceModelInSSELine(line, "zhipu/glm-5.3", "public")
		require.True(t, strings.HasPrefix(out, "data: "), "前缀必须规范化: %s", out)
		require.Equal(t, "public", gjson.GetBytes([]byte(strings.TrimPrefix(out, "data: ")), "data.model").String(), out)
		require.False(t, gjson.Get(strings.TrimPrefix(out, "data: "), "model").Exists(),
			"顶层原本没有 model 键，不得凭空添加: %s", out)
	})

	t.Run("data.response.model rewritten when top-level absent", func(t *testing.T) {
		line := `data: {"success":true,"data":{"response":{"model":"zhipu/glm-5.3"}}}`
		out := svc.replaceModelInSSELine(line, "zhipu/glm-5.3", "public")
		require.True(t, strings.HasPrefix(out, "data: "), "前缀必须规范化: %s", out)
		require.Equal(t, "public", gjson.GetBytes([]byte(strings.TrimPrefix(out, "data: ")), "data.response.model").String(), out)
	})

	t.Run("top-level model wins", func(t *testing.T) {
		line := `data: {"model":"zhipu/glm-5.3","data":{"model":"inner-alias"}}`
		out := svc.replaceModelInSSELine(line, "zhipu/glm-5.3", "public")
		require.Equal(t, "public", gjson.GetBytes([]byte(strings.TrimPrefix(out, "data: ")), "model").String(), out)
		require.Equal(t, "inner-alias", gjson.GetBytes([]byte(strings.TrimPrefix(out, "data: ")), "data.model").String(),
			"顶层已有 model 时 data.model 不动: %s", out)
	})

	t.Run("fromModel empty leaves line untouched", func(t *testing.T) {
		line := `data: {"success":true,"data":{"model":"zhipu/glm-5.3"}}`
		require.Equal(t, line, svc.replaceModelInSSELine(line, "", "public"))
	})
}

// replaceModelInResponseBody 在顶层 model 缺失时回写信封内 data.model。
func TestReplaceModelInResponseBody_EnvelopedModelRewritten(t *testing.T) {
	svc := &OpenAIGatewayService{}

	body := []byte(`{"success":true,"data":{"model":"zhipu/glm-5.3","choices":[]}}`)
	out := svc.replaceModelInResponseBody(body, "zhipu/glm-5.3", "public")
	require.Equal(t, "public", gjson.GetBytes(out, "data.model").String(), string(out))
	require.False(t, gjson.GetBytes(out, "model").Exists(), "顶层不得凭空添加 model: %s", string(out))

	withTop := []byte(`{"model":"zhipu/glm-5.3","data":{"model":"inner-alias"}}`)
	outTop := svc.replaceModelInResponseBody(withTop, "zhipu/glm-5.3", "public")
	require.Equal(t, "public", gjson.GetBytes(outTop, "model").String(), string(outTop))
	require.Equal(t, "inner-alias", gjson.GetBytes(outTop, "data.model").String(), "顶层已有 model 时 data.model 不动: %s", string(outTop))
}
