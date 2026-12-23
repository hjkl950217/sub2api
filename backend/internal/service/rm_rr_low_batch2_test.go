//go:build unit

// FORK: R→M 与 R→R 方向低危项第 2 批回归用例（R→M-04 原生流式 idle 超时补写
// response.failed、R→R-06 混合 tools 按项合并、R→R-08 媒体与字符串载荷降级、
// R→R-11 effort 写出小写、R→R-04 prompt 分支预校验识别）。

package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ---------------------------------------------------------------------------
// R→M-04：原生流式路径 idle 超时时，客户端在线则补写 response.failed，
// 与 ForwardAsResponses 路径的 stream_timeout 口径一致。
// ---------------------------------------------------------------------------

func TestResponsesStreamingFromNativeAnthropic_IdleTimeoutWritesResponseFailed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newNativeAnthropicHangTestService(1)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	resp, pr, pw := newHangingUpstreamResponse()
	// 先送一个合法帧，让 state 拿到 response id，再挂住上游触发 idle。
	go func() {
		_, _ = pw.Write([]byte("event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"glm-4.7","usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n"))
	}()

	start := time.Now()
	result, err := svc.handleResponsesStreamingFromNativeAnthropic(resp, c, "glm-4.7", "glm-4.7", "glm-4.7", nil, start, apicompat.ResponsesClientToolMapping{})
	_ = pw.Close()
	_ = pr.Close()

	require.Error(t, err)
	require.Contains(t, err.Error(), "stream data interval timeout")
	require.NotNil(t, result)

	body := rec.Body.String()
	require.Contains(t, body, "event: response.failed", "idle 超时必须向客户端写出终止事件：%s", body)
	require.Contains(t, body, `"code":"stream_timeout"`, "终止事件须带 stream_timeout 错误码：%s", body)
	require.Contains(t, body, `"status":"failed"`)

	var failed struct {
		Type     string `json:"type"`
		Response struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if !gjson.Valid(payload) {
			continue
		}
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(payload), &probe) != nil || probe.Type != "response.failed" {
			continue
		}
		require.NoError(t, json.Unmarshal([]byte(payload), &failed))
		break
	}
	require.Equal(t, "response.failed", failed.Type)
	require.Equal(t, "stream_timeout", failed.Response.Error.Code)
	require.Contains(t, failed.Response.Error.Message, "upstream stream idle for")
}

// ---------------------------------------------------------------------------
// R→R-06：混合 tools 按项合并——Chat 形状项替换，原生 custom/namespace/file_search
// 等项原位保留，不再被整段覆盖。
// ---------------------------------------------------------------------------

func TestNormalizeOpenAIResponsesLegacyIngress_MixedToolsKeepNativeEntries(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","prompt":"hi","tools":[` +
		`{"type":"function","function":{"name":"chat_tool","parameters":{"type":"object"}}},` +
		`{"type":"custom","name":"native_custom"},` +
		`{"type":"file_search"}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)

	tools := gjson.GetBytes(normalized, "tools").Array()
	require.Len(t, tools, 3, "混合 tools 必须逐项保留：%s", normalized)
	require.Equal(t, "function", tools[0].Get("type").String())
	require.Equal(t, "chat_tool", tools[0].Get("name").String())
	require.Equal(t, "custom", tools[1].Get("type").String())
	require.Equal(t, "native_custom", tools[1].Get("name").String())
	require.Equal(t, "file_search", tools[2].Get("type").String())
}

// 纯 Chat tools 仍整表转换（既有行为不回归）。
func TestNormalizeOpenAIResponsesLegacyIngress_ChatToolsStillConverted(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","prompt":"hi","tools":[` +
		`{"type":"function","function":{"name":"chat_tool","parameters":{"type":"object"}}}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)

	tools := gjson.GetBytes(normalized, "tools").Array()
	require.Len(t, tools, 1)
	require.Equal(t, "function", tools[0].Get("type").String())
	require.Equal(t, "chat_tool", tools[0].Get("name").String())
}

// messages 分支同样按项合并。
func TestNormalizeOpenAIResponsesLegacyIngress_MessagesBranchMixedTools(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"type":"function","function":{"name":"chat_tool","parameters":{"type":"object"}}},` +
		`{"type":"namespace","tools":[{"type":"custom","name":"child"}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)

	tools := gjson.GetBytes(normalized, "tools").Array()
	require.Len(t, tools, 2, "messages 分支的混合 tools 同样逐项保留：%s", normalized)
	require.Equal(t, "function", tools[0].Get("type").String())
	require.Equal(t, "chat_tool", tools[0].Get("name").String())
	require.Equal(t, "namespace", tools[1].Get("type").String())
}

// web_search_options 与混合 tools 并存时 web_search 仍被补齐且不重复。
func TestNormalizeOpenAIResponsesLegacyIngress_MixedToolsWithWebSearchOptions(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","prompt":"hi","web_search_options":{},"tools":[` +
		`{"type":"function","function":{"name":"chat_tool","parameters":{"type":"object"}}},` +
		`{"type":"file_search"}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)

	tools := gjson.GetBytes(normalized, "tools").Array()
	require.Len(t, tools, 3, "web_search 应在混合 tools 之后补齐：%s", normalized)
	require.Equal(t, "web_search", tools[2].Get("type").String())
}

// ---------------------------------------------------------------------------
// R→R-08：媒体与字符串载荷降级。
// ---------------------------------------------------------------------------

func TestLegacyResponsesSanitizeAnthropicMediaValue_Base64StringPayload(t *testing.T) {
	longPayload := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 20)

	t.Run("data uri replaced", func(t *testing.T) {
		require.Equal(t, "[base64 payload omitted]",
			legacyResponsesSanitizeAnthropicMediaValue("data:image/png;base64,"+longPayload))
	})

	t.Run("bare base64 over threshold replaced", func(t *testing.T) {
		require.Equal(t, "[base64 payload omitted]", legacyResponsesSanitizeAnthropicMediaValue(longPayload))
	})

	t.Run("unknown type block payload replaced", func(t *testing.T) {
		value := legacyResponsesSanitizeAnthropicMediaValue(map[string]any{
			"type": "custom_x",
			"data": "data:application/octet-stream;base64," + longPayload,
		})
		require.Equal(t, "[base64 payload omitted]", value.(map[string]any)["data"])
	})

	t.Run("short text untouched", func(t *testing.T) {
		require.Equal(t, "base64 is an encoding scheme", legacyResponsesSanitizeAnthropicMediaValue("base64 is an encoding scheme"))
	})

	t.Run("data uri without base64 marker untouched", func(t *testing.T) {
		require.Equal(t, "data:text/plain,hello", legacyResponsesSanitizeAnthropicMediaValue("data:text/plain,hello"))
	})
}

// 对象形态的 tool_result 载荷先降级再序列化，内嵌媒体不进 function_call_output。
func TestLegacyResponsesAnthropicToolResultContent_ObjectPayloadSanitized(t *testing.T) {
	longPayload := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 20)

	result := legacyResponsesAnthropicToolResultContent(map[string]any{
		"content": map[string]any{
			"type": "custom_x",
			"data": "data:application/octet-stream;base64," + longPayload,
		},
	}, false)

	text, ok := result.(string)
	require.True(t, ok, "对象形态载荷应序列化为文本：%#v", result)
	require.NotContains(t, text, longPayload, "base64 原文不得进入输出文本：%s", text)
	require.Contains(t, text, "[base64 payload omitted]")
}

// 正常短文本不被误伤。
func TestLegacyResponsesAnthropicToolResultContent_ShortTextUntouched(t *testing.T) {
	result := legacyResponsesAnthropicToolResultContent(map[string]any{
		"note": "base64 is an encoding scheme",
	}, false)

	text, ok := result.(string)
	require.True(t, ok)
	require.Equal(t, `{"note":"base64 is an encoding scheme"}`, text)
}

// 上游转发链路：legacy messages 里带未知类型块的 user 消息不会把 base64 倒进提示词。
func TestNormalizeOpenAIResponsesLegacyIngress_UnknownBlockBase64NotLeaked(t *testing.T) {
	longPayload := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 20)
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[` +
		`{"role":"user","content":[` +
		`{"type":"custom_x","data":"data:application/octet-stream;base64,` + longPayload + `"},` +
		`{"type":"text","text":"keep me"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(normalized), longPayload, "base64 原文不得进入归一化结果：%s", normalized)
	require.Contains(t, string(normalized), "keep me")
}

// ---------------------------------------------------------------------------
// R→R-11 残留：effort 写出前统一小写，与 EqualFold 校验口径一致。
// ---------------------------------------------------------------------------

func TestNormalizeOpenAIResponsesLegacyIngress_EffortLowercasedOnWrite(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{
			name:  "top-level reasoning_effort upper case",
			body:  `{"model":"gpt-5.4","prompt":"hi","reasoning_effort":"HIGH"}`,
			field: "reasoning.effort",
		},
		{
			name:  "top-level reasoning_effort mixed case",
			body:  `{"model":"gpt-5.4","prompt":"hi","reasoning_effort":"Medium"}`,
			field: "reasoning.effort",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			effort := gjson.GetBytes(normalized, tc.field).String()
			require.Equal(t, strings.ToLower(effort), effort, "effort 写出必须小写：%s", normalized)
			require.NotContains(t, string(normalized), `"HIGH"`)
			require.NotContains(t, string(normalized), `"Medium"`)
		})
	}
}

// messages 分支同样走共享的写出函数。
func TestNormalizeOpenAIResponsesLegacyIngress_MessagesBranchEffortLowercased(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"XHIGH"}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "xhigh", gjson.GetBytes(normalized, "reasoning.effort").String(), "%s", normalized)
}

// ---------------------------------------------------------------------------
// R→R-04 残留：prompt 字符串分支与 messages 分支同口径识别为 legacy 入口，
// 归一化会删除 previous_response_id，handler 据此跳过归属强校验。
// ---------------------------------------------------------------------------

func TestOpenAIResponsesLegacyMessagesRequest_PromptStringRecognized(t *testing.T) {
	require.True(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","prompt":"hi"}`)))
	require.True(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","prompt":"hi","previous_response_id":"resp_1"}`)))
	require.True(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","prompt":"hi","input":[{"type":"message","role":"user","content":"x"}]}`)))

	// prompt 为对象（原生可复用模板）时归一化保留 previous_response_id，不识别。
	require.False(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","prompt":{"text":"tpl"},"previous_response_id":"resp_1"}`)))
	// 无 prompt 无 messages 的原生请求不识别。
	require.False(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","input":"hi"}`)))
	// 空 messages 数组不识别（既有行为）。
	require.False(t, OpenAIResponsesLegacyMessagesRequest([]byte(`{"model":"gpt-5.4","messages":[],"prompt":{"text":"tpl"}}`)))
}

// prompt 字符串分支的归一化确实删除 previous_response_id。
func TestNormalizeOpenAIResponsesLegacyIngress_PromptBranchDropsPreviousResponseID(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","prompt":"hi","previous_response_id":"resp_expired"}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "previous_response_id").Exists(), "%s", normalized)
	require.Equal(t, "hi", gjson.GetBytes(normalized, "input").String())
}
