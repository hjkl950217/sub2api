//go:build unit

package service

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 帧读取器要兼容真实中转上游的常见帧写法：缺 event 行的 data 帧、event 与
// data 之间夹注释/id 行、多行 data、最后一帧没有空行收尾。
func TestAnthropicSSEFrameReader(t *testing.T) {
	raw := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start"}`,
		"",
		`data: {"type":"content_block_delta"}`,
		"",
		"event: message_delta",
		": keepalive",
		"id: abc",
		`data: {"type":"message_delta",`,
		`data: "n":1}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
	}, "\n")
	scanner := bufio.NewScanner(strings.NewReader(raw))
	pump := newAnthropicNativeLinePump(scanner, 5*time.Second)
	defer pump.stop()
	reader := newAnthropicSSEFrameReader(pump)

	type frame struct{ event, data string }
	var got []frame
	for {
		event, data, err := reader.next()
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
		got = append(got, frame{event: event, data: data})
	}

	require.Len(t, got, 4)
	require.Equal(t, "message_start", got[0].event)
	require.JSONEq(t, `{"type":"message_start"}`, got[0].data)
	require.Equal(t, "", got[1].event, "data-only 帧缺 event 行")
	require.JSONEq(t, `{"type":"content_block_delta"}`, got[1].data)
	require.Equal(t, "message_delta", got[2].event)
	require.Equal(t, "{\"type\":\"message_delta\",\n\"n\":1}", got[2].data, "多行 data 应拼接")
	require.Equal(t, "message_stop", got[3].event)
	require.JSONEq(t, `{"type":"message_stop"}`, got[3].data, "帧尾无空行也要交付")
}
