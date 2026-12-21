//go:build unit

// FORK: CC 回退路径（/v1/responses→CC、/v1/messages→CC）非流式响应形态校验、usage 缺失告警与
// 流式 usage 保留/缺失告警用例（二开新增测试文件）。

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const ccFallbackShapeTestUpstreamBody = `{"id":"chatcmpl_ok","object":"chat.completion","model":"gpt-5.4",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

const ccFallbackTestRequestID = "rid-cc-fallback"

// runCCFallbackNonStream 走两条非流式 CC 回退入口（/v1/responses→CC、/v1/messages→CC），
// 上游由离线 recorder 提供。
func runCCFallbackNonStream(t *testing.T, inbound string, upstreamBody string, ctxLogger *zap.Logger) (*httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var body []byte
	var account *Account
	switch inbound {
	case "/v1/responses":
		body = []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
		account = forceChatResponsesFallbackAccount()
	case "/v1/messages":
		body = []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`)
		account = forceChatMessagesFallbackAccount()
	default:
		t.Fatalf("unsupported inbound endpoint: %s", inbound)
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, inbound, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if ctxLogger != nil {
		req = req.WithContext(logger.IntoContext(req.Context(), ctxLogger))
	}
	c.Request = req

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{ccFallbackTestRequestID},
		},
		Body: io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	if inbound == "/v1/responses" {
		result, err := svc.Forward(context.Background(), c, account, body)
		return rec, result, err
	}
	result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	return rec, result, err
}

// runCCFallbackStream 走两条流式 CC 回退入口，上游由离线 recorder 提供。
func runCCFallbackStream(t *testing.T, inbound string, upstreamBody string, ctxLogger *zap.Logger) (*httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var body []byte
	var account *Account
	switch inbound {
	case "/v1/responses":
		body = []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
		account = forceChatResponsesFallbackAccount()
	case "/v1/messages":
		body = []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
		account = forceChatMessagesFallbackAccount()
	default:
		t.Fatalf("unsupported inbound endpoint: %s", inbound)
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, inbound, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if ctxLogger != nil {
		req = req.WithContext(logger.IntoContext(req.Context(), ctxLogger))
	}
	c.Request = req

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{ccFallbackTestRequestID},
		},
		Body: io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	if inbound == "/v1/responses" {
		result, err := svc.Forward(context.Background(), c, account, body)
		return rec, result, err
	}
	result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	return rec, result, err
}

// 两条回退路径的非流式响应缺 choices / choices 非数组或为空 / 首元素缺 message 时，
// 不能按 200 把空内容透传给客户端，必须按各自路径既有错误形态回写 502 api_error。
func TestCCFallbackNonStream_MalformedResponseShapeRejected(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name:         "missing choices",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4"}`,
		},
		{
			name:         "choices not array",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":{"index":0,"message":{"role":"assistant","content":"ok"}}}`,
		},
		{
			name:         "choices empty array",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[]}`,
		},
		{
			name:         "first choice missing message",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"finish_reason":"stop"}]}`,
		},
		{
			name:         "first choice message null",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":null,"finish_reason":"stop"}]}`,
		},
		{
			name:         "choices not array but enveloped",
			upstreamBody: `{"success":true,"data":{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[]}}`,
		},
	}

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		for _, tt := range tests {
			t.Run(inbound+"/"+tt.name, func(t *testing.T) {
				rec, result, err := runCCFallbackNonStream(t, inbound, tt.upstreamBody, nil)

				require.Error(t, err)
				require.Nil(t, result)
				require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
				require.Equal(t, "api_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), rec.Body.String())
				require.Equal(t, "Failed to parse upstream response", gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), rec.Body.String())
				require.NotContains(t, rec.Body.String(), "chatcmpl_bad", "非法上游响应不应透传给客户端")
				if inbound == "/v1/messages" {
					require.Equal(t, "error", gjson.GetBytes(rec.Body.Bytes(), "type").String(), "Anthropic 错误形态应保留 type=error")
				}
			})
		}
	}
}

// 两条回退路径的非流式响应 usage 缺失、形态非法或没有可识别 token 字段时，按 0 计费
// 并记 warn 日志（带 request_id、upstream_model、upstream_endpoint）。
func TestCCFallbackNonStream_MissingUsageLogsWarn(t *testing.T) {
	choices := `"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]`
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name: "usage missing",
			upstreamBody: `{"id":"chatcmpl_nousage","object":"chat.completion","model":"gpt-5.4",` +
				choices + `}`,
		},
		{
			name: "usage malformed",
			upstreamBody: `{"id":"chatcmpl_badusage","object":"chat.completion","model":"gpt-5.4",` +
				choices + `,"usage":"not-an-object"}`,
		},
		{
			name: "usage empty object",
			upstreamBody: `{"id":"chatcmpl_emptyusage","object":"chat.completion","model":"gpt-5.4",` +
				choices + `,"usage":{}}`,
		},
		{
			name: "usage without recognizable token fields",
			upstreamBody: `{"id":"chatcmpl_unrecognizedusage","object":"chat.completion","model":"gpt-5.4",` +
				choices + `,"usage":{"total_tokens":5,"prompt_token":3}}`,
		},
	}

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		for _, tt := range tests {
			t.Run(inbound+"/"+tt.name, func(t *testing.T) {
				core, logs := observer.New(zap.WarnLevel)
				rec, result, err := runCCFallbackNonStream(t, inbound, tt.upstreamBody, zap.New(core))

				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Zero(t, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
				if inbound == "/v1/responses" {
					require.Equal(t, "ok", gjson.Get(rec.Body.String(), "output.0.content.0.text").String(), rec.Body.String())
				} else {
					require.Equal(t, "ok", gjson.Get(rec.Body.String(), "content.0.text").String(), rec.Body.String())
				}

				entries := logs.FilterMessage("openai chat completions fallback: upstream response missing usage").All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				require.Equal(t, ccFallbackTestRequestID, fields["request_id"])
				require.Equal(t, "gpt-5.4", fields["upstream_model"])
				require.Equal(t, "/v1/chat/completions", fields["upstream_endpoint"])
			})
		}
	}
}

// 合法 usage（含全 0 但字段完整）不应误报缺失。
func TestCCFallbackNonStream_ValidUsageDoesNotLogWarn(t *testing.T) {
	tests := []struct {
		name            string
		usageJSON       string
		wantInputToken  int
		wantOutputToken int
	}{
		{
			name:            "valid usage",
			usageJSON:       `{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`,
			wantInputToken:  3,
			wantOutputToken: 2,
		},
		{
			name:            "zero token usage",
			usageJSON:       `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`,
			wantInputToken:  0,
			wantOutputToken: 0,
		},
	}

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		for _, tt := range tests {
			t.Run(inbound+"/"+tt.name, func(t *testing.T) {
				upstreamBody := `{"id":"chatcmpl_ok","object":"chat.completion","model":"gpt-5.4",` +
					`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
					`"usage":` + tt.usageJSON + `}`
				core, logs := observer.New(zap.WarnLevel)
				rec, result, err := runCCFallbackNonStream(t, inbound, upstreamBody, zap.New(core))

				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, tt.wantInputToken, result.Usage.InputTokens)
				require.Equal(t, tt.wantOutputToken, result.Usage.OutputTokens)
				require.Empty(t, logs.FilterMessage("openai chat completions fallback: upstream response missing usage").All())
			})
		}
	}
}

// 锁定共享 helper scanCCStream 的 usage 行为：先出现有效 usage 后出现空 usage 对象或
// 字段未识别的 usage 对象，不得把已收集的有效 usage 清零。
func TestScanCCStream_EmptyUsageDoesNotOverwriteValidUsage(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{}}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{"total_tokens":9,"prompt_token":4}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.NoError(t, st.Err)
	require.True(t, st.SawDone)
	require.Len(t, chunks, 4, "解析成功的 chunk 仍逐个 emit")
	require.Equal(t, 5, st.Usage.InputTokens, "空 usage 对象不得覆盖先前有效 usage")
	require.Equal(t, 2, st.Usage.OutputTokens, "未识别的 usage 对象不得覆盖先前有效 usage")
	require.NotNil(t, chunks[1].Usage, "有效 usage 应随 chunk 交给下游桥接")
	require.Nil(t, chunks[2].Usage, "空 usage 对象不得作为有效 usage 下发给下游桥接")
	require.Nil(t, chunks[3].Usage, "未识别字段的 usage 不得作为有效 usage 下发给下游桥接")
}

// 全程没有有效 usage 时 scanCCStream 保持零值（由调用方按缺失告警），不误把空对象当有效。
func TestScanCCStream_NoValidUsageLeavesZeroUsage(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{}}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{"total_tokens":9,"prompt_token":4}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	st, _ := runScanCCStream(t, body)

	require.NoError(t, st.Err)
	require.True(t, st.SawDone)
	require.Zero(t, st.Usage.InputTokens)
	require.Zero(t, st.Usage.OutputTokens)
}

// captureGlobalWarnLogs 把全局 logger（logger.L()）的输出临时改接到内存管道，
// 返回读取捕获到的 JSON 日志行的函数。scanCCStream 的帧解析失败/丢弃 warn 走
// 全局 logger 而非请求上下文，单测里需要临时替换 zap 在 Init 时持有的 os.Stderr
// 才能捕获；返回的函数读完并恢复全局状态，可安全重复调用。
func captureGlobalWarnLogs(t *testing.T) func() []string {
	t.Helper()
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	initOptions := logger.InitOptions{
		Level:    "warn",
		Format:   "json",
		Output:   logger.OutputOptions{ToStdout: true},
		Sampling: logger.SamplingOptions{Enabled: false},
	}
	require.NoError(t, logger.Init(initOptions))
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	var restored bool
	restore := func() {
		if restored {
			return
		}
		restored = true
		os.Stderr = origStderr
		_ = w.Close()
		<-done
		_ = r.Close()
		// 全局 logger 重新指回真实 stderr，避免后续测试往已关闭的管道写日志。
		_ = logger.Init(initOptions)
	}
	t.Cleanup(restore)
	return func() []string {
		restore()
		var lines []string
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
		return lines
	}
}

// 坏帧（整帧 JSON 语法非法、但 gjson 仍能取出合法 usage 对象）不得污染 scanCCStream
// 的计费状态：st.Usage/UsageSeen 只能来自解析成功并已 emit 的帧；坏帧只记恰好一条
// 解析 warn 并被丢弃，不交给下游。
func TestScanCCStream_BadFrameUsageDoesNotPoisonState(t *testing.T) {
	const badFrame = `{"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":5},"trunc`
	const validUsageFrame = `{"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`
	const contentFrame = `{"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"hi"}}]}`

	tests := []struct {
		name             string
		body             string
		wantInputTokens  int
		wantOutputTokens int
		wantUsageSeen    bool
		wantChunks       int
	}{
		{
			name: "bad frame before valid usage frame",
			body: strings.Join([]string{
				"data: " + badFrame,
				"",
				"data: " + contentFrame,
				"",
				"data: " + validUsageFrame,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
			wantInputTokens:  9,
			wantOutputTokens: 4,
			wantUsageSeen:    true,
			wantChunks:       2,
		},
		{
			name: "bad frame after valid usage frame",
			body: strings.Join([]string{
				"data: " + validUsageFrame,
				"",
				"data: " + badFrame,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
			wantInputTokens:  9,
			wantOutputTokens: 4,
			wantUsageSeen:    true,
			wantChunks:       1,
		},
		{
			name: "only bad frames without valid usage",
			body: strings.Join([]string{
				"data: " + badFrame,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
			wantInputTokens:  0,
			wantOutputTokens: 0,
			wantUsageSeen:    false,
			wantChunks:       0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collectWarns := captureGlobalWarnLogs(t)

			st, chunks := runScanCCStream(t, tt.body)

			require.NoError(t, st.Err)
			require.True(t, st.SawDone)
			require.Equal(t, tt.wantInputTokens, st.Usage.InputTokens, "计费 usage 只能来自解析成功的帧")
			require.Equal(t, tt.wantOutputTokens, st.Usage.OutputTokens, "计费 usage 只能来自解析成功的帧")
			require.Equal(t, tt.wantUsageSeen, st.UsageSeen, "解析失败的帧不得置位 UsageSeen")
			require.Len(t, chunks, tt.wantChunks, "坏帧不得交给下游")

			warnLines := collectWarns()
			require.Len(t, warnLines, 1, "坏帧只记一条解析 warn")
			require.Contains(t, warnLines[0], "failed to parse chat stream chunk")
		})
	}
}

// findCCFallbackSSEData 在 SSE 响应体中查找指定 type 的事件数据 JSON。
func findCCFallbackSSEData(t *testing.T, body, eventType string) gjson.Result {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if payload == "[DONE]" {
			continue
		}
		data := gjson.Parse(payload)
		if data.Get("type").String() == eventType {
			return data
		}
	}
	t.Fatalf("SSE event %q not found in body:\n%s", eventType, body)
	return gjson.Result{}
}

// 两条回退路径流式响应：先有效 usage 后空 usage 对象或字段未识别 usage 时不得覆盖
// 有效 usage，结果用量与客户端终态事件用量都保持有效值，且不报缺失告警。
func TestCCFallbackStream_EmptyUsageDoesNotOverwriteValidUsage(t *testing.T) {
	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(inbound, func(t *testing.T) {
			upstreamBody := strings.Join([]string{
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{}}`,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"total_tokens":9,"prompt_token":4}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n")
			core, logs := observer.New(zap.WarnLevel)

			rec, result, err := runCCFallbackStream(t, inbound, upstreamBody, zap.New(core))

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, rec.Code)
			require.True(t, result.Stream)
			require.Equal(t, 4, result.Usage.InputTokens, "空 usage 对象不得覆盖有效 usage")
			require.Equal(t, 3, result.Usage.OutputTokens, "空 usage 对象不得覆盖有效 usage")
			if inbound == "/v1/responses" {
				completed := findCCFallbackSSEData(t, rec.Body.String(), "response.completed")
				require.EqualValues(t, 4, completed.Get("response.usage.input_tokens").Int(), "终态事件不得被空 usage 清零")
				require.EqualValues(t, 3, completed.Get("response.usage.output_tokens").Int(), "终态事件不得被空 usage 清零")
			} else {
				delta := findCCFallbackSSEData(t, rec.Body.String(), "message_delta")
				require.EqualValues(t, 4, delta.Get("usage.input_tokens").Int(), "终态事件不得被空 usage 清零")
				require.EqualValues(t, 3, delta.Get("usage.output_tokens").Int(), "终态事件不得被空 usage 清零")
			}
			require.Empty(t, logs.FilterMessage("openai responses chat fallback: upstream stream missing usage").All())
			require.Empty(t, logs.FilterMessage("openai messages chat fallback: upstream stream missing usage").All())
		})
	}
}

// 两条回退路径流式响应全程没有有效 usage 时按 0 计费并记 warn 日志。
func TestCCFallbackStream_MissingUsageLogsWarn(t *testing.T) {
	contentChunk := `data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name: "usage missing",
			upstreamBody: strings.Join([]string{
				contentChunk,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
		{
			name: "usage empty object",
			upstreamBody: strings.Join([]string{
				contentChunk,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
		{
			name: "usage without recognizable token fields",
			upstreamBody: strings.Join([]string{
				contentChunk,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"total_tokens":5,"prompt_token":3}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
		{
			name: "usage malformed",
			upstreamBody: strings.Join([]string{
				contentChunk,
				"",
				`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":"not-an-object"}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
	}

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		for _, tt := range tests {
			t.Run(inbound+"/"+tt.name, func(t *testing.T) {
				wantMessage := "openai responses chat fallback: upstream stream missing usage"
				if inbound == "/v1/messages" {
					wantMessage = "openai messages chat fallback: upstream stream missing usage"
				}
				core, logs := observer.New(zap.WarnLevel)

				rec, result, err := runCCFallbackStream(t, inbound, tt.upstreamBody, zap.New(core))

				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, rec.Code)
				require.True(t, result.Stream)
				require.Zero(t, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
				require.Contains(t, rec.Body.String(), "ok")

				entries := logs.FilterMessage(wantMessage).All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				require.Equal(t, ccFallbackTestRequestID, fields["request_id"])
				require.Equal(t, "gpt-5.4", fields["upstream_model"])
				require.Equal(t, "/v1/chat/completions", fields["upstream_endpoint"])
			})
		}
	}
}

// 两条回退路径流式响应存在有效 usage 时不应记缺失告警，并正确采用该值。
func TestCCFallbackStream_ValidUsageDoesNotLogWarn(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(inbound, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)

			rec, result, err := runCCFallbackStream(t, inbound, upstreamBody, zap.New(core))

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, 4, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
			require.Empty(t, logs.FilterMessage("openai responses chat fallback: upstream stream missing usage").All())
			require.Empty(t, logs.FilterMessage("openai messages chat fallback: upstream stream missing usage").All())
		})
	}
}
