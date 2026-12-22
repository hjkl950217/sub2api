package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// ccStreamUpstreamError preserves an error carried inside HTTP 200 SSE.
// Comments, role-only chunks and DONE are transport metadata, not model output.
type ccStreamUpstreamError struct {
	Payload []byte
	Message string
}

func (e *ccStreamUpstreamError) Error() string { return e.Message }

func parseCCStreamUpstreamError(payload string) *ccStreamUpstreamError {
	if !gjson.Valid(payload) {
		return nil
	}
	root := gjson.Parse(payload)
	typ := root.Get("type").String()
	err := root.Get("error")
	if (!err.Exists() || err.Type == gjson.Null) && typ != "response.failed" && typ != "error" {
		return nil
	}
	message := extractOpenAISSEErrorMessage([]byte(payload))
	if strings.TrimSpace(message) == "" {
		message = "Upstream returned an error inside HTTP 200"
	}
	return &ccStreamUpstreamError{Payload: []byte(payload), Message: message}
}

// ccStreamErrorIsDeterministic 判断流内错误是不是「换个账号也一样」的那种：
// 请求形状错误、上下文超限、内容策略拒绝。这类错误换号只会把同一个请求
// 在整池账号上重放一遍，所以即使还没给客户端任何内容也不换号。
func ccStreamErrorIsDeterministic(payload []byte, message string) bool {
	// FORK-ANCHOR: cc-raw-stream-error-classification-consistent（二开：与
	// isOpenAIStreamDeterministicClientError 复用同一判定，覆盖 content_policy_violation、
	// invalid_prompt、非账号级 403 等不可跨账号重放的确定性错误）
	return isOpenAIStreamDeterministicClientError(payload, message)
}

func ccPayloadHasModelOutput(payload string) bool {
	for _, choice := range gjson.Get(payload, "choices").Array() {
		delta := choice.Get("delta")
		// FORK-ANCHOR: cc-thinking-only-stream-output（二开：首输出/静默拒绝判定同时识别
		// thinking / reasoning_summary 别名，并按 TrimSpace 非空口径与 observeChatChoicesPayload 一致）
		for _, field := range []string{"content", "reasoning_content", "reasoning", "reasoning_summary", "thinking", "refusal"} {
			if strings.TrimSpace(delta.Get(field).String()) != "" {
				return true
			}
		}
		if delta.Get("tool_calls").IsArray() && len(delta.Get("tool_calls").Array()) > 0 {
			return true
		}
		// FORK-ANCHOR: cc-function-call-null-not-output（二开：显式 null 的 function_call 不算模型输出）
		if fc := delta.Get("function_call"); fc.IsObject() {
			return true
		}
	}
	return false
}
