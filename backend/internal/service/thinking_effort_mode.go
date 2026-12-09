package service

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// FORK-ANCHOR: ag-hub-thinking-effort-mode
// 聚合中转账号级「思考档位」：控制客户端带来的推理强度怎么发给上游。
//   - 键不存在 = 自动：不改动，沿用 sub2api 现有的按厂商/模型归一化链
//     （NormalizeGLMOpenAIReasoningEffort、DefaultEffortForThinkingEnabled、
//     normalizeOpenAIReasoningEffortForModel 等）
//   - "passthrough" = 原样发送：客户端要哪档发哪档，覆盖转换层的换算结果
//   - "off" = 不发送：删除所有档位字段，交给上游默认
//
// 与 cc-switch 的 claudeReasoningEffort 不同，自动档不再叠一层厂商表：sub2api
// 各协议链路已有一整套归一化，再叠一张表会互相打架。
//
// 改写发生在出站 body 上，不在入站：A→B 转换会重算档位（max 折成 xhigh 等），
// 入站改完还要被转换覆盖，passthrough 就失去意义。
const AccountExtraThinkingEffortMode = "thinking_effort_mode"

const (
	ThinkingEffortModeAuto        = "auto"
	ThinkingEffortModePassthrough = "passthrough"
	ThinkingEffortModeOff         = "off"
)

// reasoningEffortBodyPaths 是三条协议各自的档位字段路径：
// responses → reasoning.effort，chat_completions → reasoning_effort，
// anthropic → output_config.effort。与 ApplyReasoningEffortPolicy 的遍历顺序一致。
var reasoningEffortBodyPaths = []string{"reasoning.effort", "reasoning_effort", "output_config.effort"}

type requestedThinkingEffortContextKey struct{}

// WithRequestedThinkingEffort 记录客户端在原始请求里要的档位，供出站改写使用。
// 入站 body 经转换后就取不到原始档位了，因此在入口处先存进 ctx。
// 没有可记录的档位时原样返回入参（可能为 nil），调用方后续的 nil 判断仍然成立。
func WithRequestedThinkingEffort(ctx context.Context, effort string) context.Context {
	effort = canonicalReasoningEffort(effort)
	if effort == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestedThinkingEffortContextKey{}, effort)
}

// RequestedThinkingEffortFromContext 返回入口处记录的客户端档位。
func RequestedThinkingEffortFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	effort, _ := ctx.Value(requestedThinkingEffortContextKey{}).(string)
	return effort
}

// GetThinkingEffortMode 返回账号的思考档位模式；非聚合中转 API Key 账号或未配置时
// 返回 auto。非法值按 auto 处理，避免脏数据让请求无法转发。
func (a *Account) GetThinkingEffortMode() string {
	if a == nil || a.Platform != PlatformAggregateHub || a.Type != AccountTypeAPIKey {
		return ThinkingEffortModeAuto
	}
	switch strings.ToLower(strings.TrimSpace(a.GetExtraString(AccountExtraThinkingEffortMode))) {
	case ThinkingEffortModePassthrough:
		return ThinkingEffortModePassthrough
	case ThinkingEffortModeOff:
		return ThinkingEffortModeOff
	default:
		return ThinkingEffortModeAuto
	}
}

// ApplyThinkingEffortMode 按账号的思考档位模式改写即将发往上游的请求体。
// requested 是客户端在原始请求里要的档位（由入口存进 ctx 后取出），仅 passthrough 用。
// outboundPath 是这条出站协议的档位字段路径，body 里一条档位字段都没有时写到这里。
//
// 调用位置必须在分组上限裁剪之前：off 先删字段，上限裁剪找不到字段即跳过；
// passthrough 先写，超上限时由分组 ceiling 降级，分组策略仍是硬上限。
func ApplyThinkingEffortMode(account *Account, body []byte, requested, outboundPath string) ([]byte, bool) {
	switch account.GetThinkingEffortMode() {
	case ThinkingEffortModeOff:
		return omitReasoningEffort(body)
	case ThinkingEffortModePassthrough:
		effort := canonicalReasoningEffort(requested)
		if effort == "" {
			// 客户端没开思考或没选档：与不发送一致。
			return omitReasoningEffort(body)
		}
		return setReasoningEffortForOutbound(body, effort, outboundPath)
	default:
		return body, false
	}
}

// ApplyThinkingEffortModeFromContext 是 ApplyThinkingEffortMode 的便捷版本，
// 客户端档位从 ctx 取。
func ApplyThinkingEffortModeFromContext(ctx context.Context, account *Account, body []byte, outboundPath string) ([]byte, bool) {
	return ApplyThinkingEffortMode(account, body, RequestedThinkingEffortFromContext(ctx), outboundPath)
}

// requestedClientReasoningEffort 从客户端原始请求体里取档位，不做任何按厂商的换算。
// 顺序与 cc-switch 的 requested_effort 一致：
//  1. thinking.type == "disabled" → 客户端明确关思考，不发
//  2. output_config.effort / reasoning.effort / reasoning_effort 五档白名单
//  3. thinking.type 为 enabled/adaptive 时按 budget_tokens 折算（adaptive 直接 xhigh）
//
// 注意「thinking 对象缺失」不能当作关思考：Anthropic 入站允许只带
// output_config.effort 而不带 thinking，这仍然是一个有效的档位选择。
func requestedClientReasoningEffort(body []byte) string {
	thinkingType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()))
	if thinkingType == "disabled" {
		return ""
	}
	for _, path := range reasoningEffortBodyPaths {
		if effort := canonicalReasoningEffort(gjson.GetBytes(body, path).String()); effort != "" {
			return effort
		}
	}
	if thinkingType == "adaptive" {
		return "xhigh"
	}
	if thinkingType == "enabled" {
		switch budget := gjson.GetBytes(body, "thinking.budget_tokens").Int(); {
		case budget <= 0:
			return "high"
		case budget < 4000:
			return "low"
		case budget < 16000:
			return "medium"
		default:
			return "high"
		}
	}
	return ""
}

// canonicalReasoningEffort 把档位收敛成规范小写值。只认五档；
// minimal / none 等值不在此列，按「没选档」处理。
func canonicalReasoningEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

// omitReasoningEffort 删除请求体上的全部档位字段。reasoning 对象删空后连壳一起删，
// 与 cc-switch 的 Omit 行为一致，避免留下 {"reasoning":{}} 这种上游可能拒绝的残留。
func omitReasoningEffort(body []byte) ([]byte, bool) {
	result := body
	changed := false
	for _, path := range reasoningEffortBodyPaths {
		if !gjson.GetBytes(result, path).Exists() {
			continue
		}
		updated, err := sjson.DeleteBytes(result, path)
		if err != nil {
			continue
		}
		result = updated
		changed = true
	}
	if !changed {
		return body, false
	}
	if reasoning := gjson.GetBytes(result, "reasoning"); reasoning.Exists() && reasoning.IsObject() && len(reasoning.Map()) == 0 {
		if updated, err := sjson.DeleteBytes(result, "reasoning"); err == nil {
			result = updated
		}
	}
	return result, true
}

// setReasoningEffortForOutbound 把客户端档位写进出站 body。body 已有档位字段时沿用那条
// 路径（说明协议形状已确定），否则写到 outboundPath。
func setReasoningEffortForOutbound(body []byte, effort, outboundPath string) ([]byte, bool) {
	target := ""
	for _, path := range reasoningEffortBodyPaths {
		if gjson.GetBytes(body, path).Exists() {
			target = path
			break
		}
	}
	if target == "" {
		target = outboundPath
	}
	if target == "" {
		return body, false
	}
	if current := strings.TrimSpace(gjson.GetBytes(body, target).String()); current == effort {
		return body, false
	}
	updated, err := sjson.SetBytes(body, target, effort)
	if err != nil {
		return body, false
	}
	return updated, true
}
