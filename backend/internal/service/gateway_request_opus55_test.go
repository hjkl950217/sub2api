//go:build unit

// FORK: Opus 5.5 采样参数校验回归用例（二开新增文件）。

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Opus 5.5 采样参数与 Haiku 5.5/Fable/Mythos 5.2 同口径：精确 top_p=0.99、
// 禁止 top_k、temperature 与 top_p 互斥；显式默认值 temperature=1 与
// top_p=0.99 放行。校验位置见 gateway_request.go 的 validateClaude55Request。
func TestValidateClaude55Request_Opus55(t *testing.T) {
	const model = "claude-opus-5-5"
	const prefix = `{"model":"claude-opus-5-5","max_tokens":16000,"messages":[{"role":"user","content":"hi"}]`
	cases := []struct {
		name string
		// extra 为追加进最小合法请求的 JSON 片段（含前导逗号）
		extra   string
		wantErr string // 为空表示期望通过
	}{
		{name: "temperature 1 passes", extra: `,"temperature":1`},
		{name: "top_p 0.99 passes", extra: `,"top_p":0.99`},
		{name: "拒绝 top_p=1.0", extra: `,"top_p":1.0`, wantErr: "non-default top_p"},
		{name: "top_k rejected", extra: `,"top_k":5`, wantErr: "does not support top_k"},
		{name: "temperature and top_p together rejected", extra: `,"temperature":1,"top_p":0.99`, wantErr: "does not allow temperature and top_p together"},
		{name: "temperature 0.7 rejected", extra: `,"temperature":0.7`, wantErr: "non-default temperature"},
		{name: "top_p 0.5 rejected", extra: `,"top_p":0.5`, wantErr: "non-default top_p"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(prefix + tc.extra + "}")
			err := validateClaude55Request(body, model)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, strings.Contains(err.Error(), tc.wantErr),
				"error %q should contain %q", err.Error(), tc.wantErr)
		})
	}
}
