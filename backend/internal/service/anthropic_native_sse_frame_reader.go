package service

import (
	"strings"
)

// FORK-ANCHOR: anthropic-native-sse-frame-reader（二开：按完整 SSE 帧读取
// Anthropic 上游流。原先按「event 行 + 紧随的下一行 data」成对读取，缺 event
// 行的 data 帧、event 与 data 之间夹注释/id/retry 行、多行 data 都会整帧丢失。）

// anthropicSSEFrameReader 从行泵读出完整 SSE 事件。
// 事件边界是空行；帧内允许任意顺序的 event/data 行、注释行与其他字段行。
type anthropicSSEFrameReader struct {
	pump       *anthropicNativeLinePump
	pendingErr error
}

func newAnthropicSSEFrameReader(pump *anthropicNativeLinePump) *anthropicSSEFrameReader {
	return &anthropicSSEFrameReader{pump: pump}
}

// next 返回下一个事件的 event 名与拼接后的 data（多行 data 以换行连接）。
// 流结束时返回泵的错误；若结束时还有未以空行收尾的帧，先返回该帧，下次再返回错误。
func (r *anthropicSSEFrameReader) next() (string, string, error) {
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		return "", "", err
	}
	var eventName string
	var dataLines []string
	for {
		line, err := r.pump.next()
		if err != nil {
			if len(dataLines) > 0 || eventName != "" {
				r.pendingErr = err
				return eventName, strings.Join(dataLines, "\n"), nil
			}
			return "", "", err
		}
		trimmed := strings.TrimSpace(line)
		// FORK-ANCHOR: anthropic-native-sse-frame-boundary-cr（二开：只有真正的空行才是 SSE 事件
		// 边界，纯空白行不是；与 ForwardAsResponses 累积器口径一致）
		if strings.TrimRight(line, "\r") == "" {
			if len(dataLines) > 0 || eventName != "" {
				return eventName, strings.Join(dataLines, "\n"), nil
			}
			continue
		}
		if strings.HasPrefix(trimmed, ":") {
			// 注释/心跳行。
			continue
		}
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			dataLines = append(dataLines, payload)
			continue
		}
		if name, ok := extractOpenAISSEEventLine(line); ok {
			eventName = name
			continue
		}
		// id:/retry: 等其他字段与事件负载无关，忽略。
	}
}

// FORK-ANCHOR: cc-native-sse-frame-event-name（二开：识别 data:[DONE] 终止哨兵，避免被当成 stream_incomplete）
// isAnthropicNativeDoneSentinel 报告该帧 data 是否只有 SSE 的 [DONE] 终止哨兵。
func isAnthropicNativeDoneSentinel(payload string) bool {
	return strings.TrimSpace(payload) == "[DONE]"
}
