//go:build unit

// FORK: R→C 回退首输出判定只认 choice 0、多行 data 帧交互用例（二开新增测试文件）。
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// chatChunkStartsResponsesOutput 必须与桥接层一致，只看 choice.Index==0（缺省按 0），
// 非 0 候选的正文/推理/工具调用不能算作模型输出。
func TestChatChunkStartsResponsesOutputOnlyChoiceZero(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{
			name:    "choice0_content",
			payload: `{"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
			want:    true,
		},
		{
			name:    "choice1_content_only",
			payload: `{"choices":[{"index":1,"delta":{"content":"hi"}}]}`,
			want:    false,
		},
		{
			name:    "choice0_empty_choice1_content",
			payload: `{"choices":[{"index":0,"delta":{}},{"index":1,"delta":{"content":"hi"}}]}`,
			want:    false,
		},
		{
			name:    "omitted_index_treated_as_zero",
			payload: `{"choices":[{"delta":{"content":"hi"}}]}`,
			want:    true,
		},
		{
			name:    "choice1_tool_call_only",
			payload: `{"choices":[{"index":1,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"exec","arguments":"{}"}}]}}]}`,
			want:    false,
		},
		{
			name:    "choice1_reasoning_alias_only",
			payload: `{"choices":[{"index":1,"delta":{"reasoning":"thought"}}]}`,
			want:    false,
		},
		{
			name:    "choice0_reasoning_alias",
			payload: `{"choices":[{"index":0,"delta":{"reasoning":"thought"}}]}`,
			want:    true,
		},
		{
			name:    "choice0_blank_reasoning_content",
			payload: `{"choices":[{"index":0,"delta":{"reasoning_content":"   "}}]}`,
			want:    false,
		},
		{
			name:    "choice0_newline_only_reasoning_content",
			payload: `{"choices":[{"index":0,"delta":{"reasoning_content":"\n\t"}}]}`,
			want:    false,
		},
		{
			name:    "choice0_blank_reasoning_alias",
			payload: `{"choices":[{"index":0,"delta":{"reasoning":"  \n"}}]}`,
			want:    false,
		},
		{
			name:    "choice0_blank_content_still_counts",
			payload: `{"choices":[{"index":0,"delta":{"content":"  "}}]}`,
			want:    true,
		},
		{
			name:    "choice0_refusal",
			payload: `{"choices":[{"index":0,"delta":{"refusal":"I cannot help with that."}}]}`,
			want:    true,
		},
		{
			name:    "choice0_blank_refusal",
			payload: `{"choices":[{"index":0,"delta":{"refusal":"   \n"}}]}`,
			want:    false,
		},
		{
			name:    "choice1_refusal_only",
			payload: `{"choices":[{"index":1,"delta":{"refusal":"I cannot help with that."}}]}`,
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chunk apicompat.ChatCompletionsChunk
			require.NoError(t, json.Unmarshal([]byte(tc.payload), &chunk))
			require.Equal(t, tc.want, chatChunkStartsResponsesOutput(&chunk))
		})
	}
	require.False(t, chatChunkStartsResponsesOutput(nil))
}

// R→C 回退路径通过 scanCCStream 读取上游；被拆成多行 data 的 SSE 帧累积成完整
// JSON 后应照常进入桥接转换并产出文本与 completed 事件。
func TestResponsesChatFallback_MultiLineDataFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ml","object":"chat.completion.chunk","model":"deepseek-reasoner",`,
		`data: "choices":[{"index":0,"delta":{"content":"multi-line hello"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ml","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_multiline_responses_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)

	out := rec.Body.String()
	require.Contains(t, out, "event: response.output_text.delta")
	require.Contains(t, out, `"delta":"multi-line hello"`)
	require.Contains(t, out, "event: response.completed")
	require.Contains(t, out, "multi-line hello")
}

// 只有空白推理的流：桥接层抑制空白 reasoning 项，service 层首输出判定也按
// TrimSpace 非空计算，因此整条流没有任何模型输出，必须走 EMPTY_RESPONSE
// 换号，而不是给客户端一个 output 为空的 completed。
func TestResponsesChatFallback_StreamErrorAfterOutputCommitsSingleFailedEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_err","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`,
		"",
		`data: {"error":{"type":"server_is_overloaded","message":"try again later"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_error_after_output"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	// FORK-ANCHOR: responses-cc-stream-error-after-output-committed-test（二开：已输出后
	// 流内错误只写一帧 response.failed 并标记响应已提交，handler 不再追加第二帧）
	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	require.Error(t, err)
	require.NotNil(t, result)
	require.True(t, IsResponseCommitted(c))
	out := rec.Body.String()
	require.Contains(t, out, "partial")
	require.Equal(t, 1, strings.Count(out, "event: response.failed"))
}

func TestResponsesChatFallback_RefusalOnlyStreamCompletes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_refusal","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","refusal":"I cannot help with that."},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_refusal","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_refusal_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	// FORK-ANCHOR: responses-chat-fallback-refusal-first-output-test（二开：refusal-only
	// 流不得被误判为 EMPTY_RESPONSE 换号）
	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	require.Contains(t, out, "event: response.refusal.delta")
	require.Contains(t, out, `"delta":"I cannot help with that."`)
	require.Contains(t, out, "event: response.completed")
}

func TestResponsesChatFallback_BlankReasoningOnlyStreamBecomesFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_blank","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"   "},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_blank","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"\n\t"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_blank","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_blank_reasoning_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr, "空白推理流必须按空响应换号")
	require.Nil(t, result)
	require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	require.Empty(t, rec.Body.String(), "空白推理流不得向客户端写出 completed 事件")
}
