//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func thinkingEffortModeAccount(mode string, platform string) *Account {
	extra := map[string]any{}
	if mode != "" {
		extra[AccountExtraThinkingEffortMode] = mode
	}
	return &Account{
		ID:       1,
		Platform: platform,
		Type:     AccountTypeAPIKey,
		Extra:    extra,
	}
}

// 自动档：不做任何改动，保留 sub2api 现有归一化链的结果。
func TestApplyThinkingEffortMode_AutoLeavesBodyUntouched(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		outboundPath string
	}{
		{"anthropic", `{"output_config":{"effort":"xhigh"},"thinking":{"type":"enabled","budget_tokens":32000}}`, "output_config.effort"},
		{"chat", `{"reasoning_effort":"medium"}`, "reasoning_effort"},
		{"responses", `{"reasoning":{"effort":"high"}}`, "reasoning.effort"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account := thinkingEffortModeAccount("", PlatformAggregateHub)
			out, changed := ApplyThinkingEffortMode(account, []byte(tc.body), "high", tc.outboundPath)
			require.False(t, changed)
			require.JSONEq(t, tc.body, string(out))
		})
	}
}

// 不发送：三条路径的档位字段都删掉；reasoning 删空后连壳一起删。
func TestApplyThinkingEffortMode_OffRemovesEveryEffortField(t *testing.T) {
	account := thinkingEffortModeAccount(ThinkingEffortModeOff, PlatformAggregateHub)
	body := []byte(`{"model":"m","reasoning":{"effort":"high"},"reasoning_effort":"medium","output_config":{"effort":"max"},"messages":[]}`)

	out, changed := ApplyThinkingEffortMode(account, body, "high", "output_config.effort")

	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "reasoning.effort").Exists())
	require.False(t, gjson.GetBytes(out, "reasoning_effort").Exists())
	require.False(t, gjson.GetBytes(out, "output_config.effort").Exists())
	// reasoning 只剩空壳时整个对象删掉。
	require.False(t, gjson.GetBytes(out, "reasoning").Exists())
	// 兄弟字段保留。
	require.Equal(t, "m", gjson.GetBytes(out, "model").String())
}

// responses 的 reasoning 对象里有其他键时只删 effort，不删壳。
func TestApplyThinkingEffortMode_OffKeepsReasoningSiblings(t *testing.T) {
	account := thinkingEffortModeAccount(ThinkingEffortModeOff, PlatformAggregateHub)
	body := []byte(`{"reasoning":{"effort":"high","summary":"auto"}}`)

	out, changed := ApplyThinkingEffortMode(account, body, "high", "reasoning.effort")

	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "reasoning.effort").Exists())
	require.Equal(t, "auto", gjson.GetBytes(out, "reasoning.summary").String())
}

// 不发送对没有档位字段的 body 是幂等的。
func TestApplyThinkingEffortMode_OffNoopWhenNothingToRemove(t *testing.T) {
	account := thinkingEffortModeAccount(ThinkingEffortModeOff, PlatformAggregateHub)
	body := []byte(`{"model":"m","messages":[]}`)

	out, changed := ApplyThinkingEffortMode(account, body, "high", "output_config.effort")

	require.False(t, changed)
	require.JSONEq(t, string(body), string(out))
}

// 原样发送：客户端档位写进当前出站协议已有的那条字段路径。
func TestApplyThinkingEffortMode_PassthroughWritesClientEffort(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		requested    string
		outboundPath string
		readPath     string
		want         string
	}{
		{
			name:         "anthropic",
			body:         `{"output_config":{"effort":"low"}}`,
			requested:    "max",
			outboundPath: "output_config.effort",
			readPath:     "output_config.effort",
			want:         "max",
		},
		{
			name:         "chat",
			body:         `{"reasoning_effort":"low"}`,
			requested:    "xhigh",
			outboundPath: "reasoning_effort",
			readPath:     "reasoning_effort",
			want:         "xhigh",
		},
		{
			name:         "responses",
			body:         `{"reasoning":{"effort":"low"}}`,
			requested:    "medium",
			outboundPath: "reasoning.effort",
			readPath:     "reasoning.effort",
			want:         "medium",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account := thinkingEffortModeAccount(ThinkingEffortModePassthrough, PlatformAggregateHub)
			out, changed := ApplyThinkingEffortMode(account, []byte(tc.body), tc.requested, tc.outboundPath)
			require.True(t, changed)
			require.Equal(t, tc.want, gjson.GetBytes(out, tc.readPath).String())
		})
	}
}

// 原样发送：出站 body 一条档位字段都没有时，按出站协议的路径新建。
func TestApplyThinkingEffortMode_PassthroughCreatesFieldWhenMissing(t *testing.T) {
	cases := []struct {
		name         string
		outboundPath string
	}{
		{"anthropic", "output_config.effort"},
		{"chat", "reasoning_effort"},
		{"responses", "reasoning.effort"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account := thinkingEffortModeAccount(ThinkingEffortModePassthrough, PlatformAggregateHub)
			body := []byte(`{"model":"m"}`)

			out, changed := ApplyThinkingEffortMode(account, body, "max", tc.outboundPath)

			require.True(t, changed)
			require.Equal(t, "max", gjson.GetBytes(out, tc.outboundPath).String())
		})
	}
}

// 原样发送 + 客户端没给档位：当作不发送处理。
func TestApplyThinkingEffortMode_PassthroughWithoutClientEffortOmits(t *testing.T) {
	account := thinkingEffortModeAccount(ThinkingEffortModePassthrough, PlatformAggregateHub)
	body := []byte(`{"reasoning_effort":"high","output_config":{"effort":"medium"}}`)

	out, changed := ApplyThinkingEffortMode(account, body, "", "output_config.effort")

	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "reasoning_effort").Exists())
	require.False(t, gjson.GetBytes(out, "output_config.effort").Exists())
}

// 非聚合中转平台即使写了这个 extra 键也不生效。
func TestApplyThinkingEffortMode_OtherPlatformsUnaffected(t *testing.T) {
	for _, platform := range []string{PlatformDeepseek, PlatformKimi, PlatformOpenAI} {
		t.Run(platform, func(t *testing.T) {
			account := thinkingEffortModeAccount(ThinkingEffortModeOff, platform)
			require.Equal(t, ThinkingEffortModeAuto, account.GetThinkingEffortMode())

			body := []byte(`{"output_config":{"effort":"high"}}`)
			out, changed := ApplyThinkingEffortMode(account, body, "high", "output_config.effort")
			require.False(t, changed)
			require.JSONEq(t, string(body), string(out))
		})
	}
}

// OAuth 账号不适用。
func TestApplyThinkingEffortMode_NonAPIKeyTypeUnaffected(t *testing.T) {
	account := &Account{
		Platform: PlatformAggregateHub,
		Type:     AccountTypeOAuth,
		Extra:    map[string]any{AccountExtraThinkingEffortMode: ThinkingEffortModeOff},
	}
	require.Equal(t, ThinkingEffortModeAuto, account.GetThinkingEffortMode())
}

// 非法档位值按自动处理，不让脏数据卡住转发。
func TestApplyThinkingEffortMode_InvalidModeFallsBackToAuto(t *testing.T) {
	account := thinkingEffortModeAccount("banana", PlatformAggregateHub)
	require.Equal(t, ThinkingEffortModeAuto, account.GetThinkingEffortMode())

	body := []byte(`{"output_config":{"effort":"high"}}`)
	out, changed := ApplyThinkingEffortMode(account, body, "high", "output_config.effort")
	require.False(t, changed)
	require.JSONEq(t, string(body), string(out))
}

// 值大小写与首尾空格不影响判定。
func TestApplyThinkingEffortMode_TrimsAndLowercases(t *testing.T) {
	account := thinkingEffortModeAccount("  PASSTHROUGH  ", PlatformAggregateHub)
	require.Equal(t, ThinkingEffortModePassthrough, account.GetThinkingEffortMode())

	account = thinkingEffortModeAccount(" OFF ", PlatformAggregateHub)
	require.Equal(t, ThinkingEffortModeOff, account.GetThinkingEffortMode())
}

// 客户端档位提取：三种入站形状各自的最短路径。
func TestRequestedClientReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"anthropic explicit effort", `{"thinking":{"type":"enabled","budget_tokens":8000},"output_config":{"effort":"max"}}`, "max"},
		{"anthropic budget low", `{"thinking":{"type":"enabled","budget_tokens":2000}}`, "low"},
		{"anthropic budget medium", `{"thinking":{"type":"enabled","budget_tokens":8000}}`, "medium"},
		{"anthropic budget high", `{"thinking":{"type":"enabled","budget_tokens":32000}}`, "high"},
		{"anthropic adaptive", `{"thinking":{"type":"adaptive"}}`, "xhigh"},
		{"anthropic thinking disabled", `{"thinking":{"type":"disabled"},"output_config":{"effort":"max"}}`, ""},
		// thinking 对象缺 type 不当作关思考：Anthropic 入站允许只带 output_config.effort。
		{"anthropic thinking without type", `{"thinking":{},"output_config":{"effort":"max"}}`, "max"},
		{"chat explicit", `{"reasoning_effort":"xhigh"}`, "xhigh"},
		{"chat nested", `{"reasoning":{"effort":"low"}}`, "low"},
		{"chat no tier", `{"messages":[]}`, ""},
		{"chat non-tier value", `{"reasoning_effort":"minimal"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, requestedClientReasoningEffort([]byte(tc.body)))
		})
	}
}

// ctx 存取只接受五档，其余视为没记录。
func TestRequestedThinkingEffortContext(t *testing.T) {
	ctx := WithRequestedThinkingEffort(nil, "XHIGH ")
	require.Equal(t, "xhigh", RequestedThinkingEffortFromContext(ctx))

	ctx = WithRequestedThinkingEffort(nil, "banana")
	require.Equal(t, "", RequestedThinkingEffortFromContext(ctx))

	require.Equal(t, "", RequestedThinkingEffortFromContext(nil))
}
