package service

// 国产供应商（kimi/zhipu/deepseek）原生 Anthropic 端点直通路径。
//
// 当账号 credentials["api_protocol"] = "anthropic" 时，入站 /v1/messages 请求
// 不再做 Anthropic→CC→Anthropic 双重转换，而是零转换直通供应商的官方
// Anthropic 兼容端点（如 https://open.bigmodel.cn/api/anthropic/v1/messages），
// 适配 Claude Code 等原生 Anthropic 客户端。转发骨架以
// gateway_anthropic_passthrough.go 的 APIKey 透传为模板（字节级 SSE 中继 +
// usage 解析），错误/failover 语义对齐 OpenAI 网关其他路径
// （failoverOpenAIUpstreamHTTPError / handleAnthropicErrorResponse）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// FORK-ANCHOR: native-anthropic-thinking-signature-backfill（二开：空签名 thinking 块补合成签名）
//
// 国产上游（kimi/zhipu/deepseek/minimax 及聚合中转）的 Anthropic 兼容端点不实现
// Anthropic 的 thinking 签名机制，返回的 thinking 块 signature 为空串且不发
// signature_delta。严格校验签名的客户端（如 dsh 的 pi-ai anthropic-messages
// 适配器，allowEmptySignature 默认 false）回放历史时会把空签名 thinking 块改标成
// text 块，模型看到自己上一轮的推理出现在正文里就会继续模仿，形成思考块泄露。
//
// 本锚点在直通响应里给「整块都没有签名」的 thinking 块补一个带标记前缀的合成
// 签名：流式在 content_block_stop 前补发 signature_delta，非流式直接填 signature
// 字段。只补空、绝不覆盖上游已有的真签名；redacted_thinking 不参与；空正文的
// thinking 块也不补（避免造出尾部空 thinking 块）。
// 合成值与请求侧剔除标记见 synthetic_thinking_signature.go 的
// syntheticThinkingSignature（跨包共享，apicompat 的转换链同样引用）。
const nativeAnthropicSyntheticThinkingSignature = syntheticThinkingSignature

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot（二开：按块 index 独立跟踪签名状态）
// nativeAnthropicBlockSigState 跟踪单个 thinking 块的签名状态。
type nativeAnthropicBlockSigState struct {
	signed  bool // 该块是否已收到真签名（content_block_start 自带或 signature_delta）
	hasText bool // 该块是否收到过非空 thinking 正文（thinking_delta 或 content_block_start 自带，空块不补签）
}

// nativeAnthropicThinkingSigGuard 跟踪直通流式响应里 thinking 块的签名状态。
// 同一帧缓冲里可能一次读入多个块的事件，按块 index 独立保存状态，避免后一个块
// 覆盖前一个块。
type nativeAnthropicThinkingSigGuard struct {
	blocks map[int]*nativeAnthropicBlockSigState
}

// observeData 喂入一条 SSE data 行的 JSON 载荷，更新签名状态。
// 返回 (index, true) 表示该载荷是关闭一个「无签名 thinking 块」的
// content_block_stop，调用方必须在写出该 stop 行之前补发合成 signature_delta。
// 不含 thinking / signature_delta / content_block_stop / content_block_start 的
// 载荷走子串预筛直接跳过；普通文本块的 content_block_start 虽不含 thinking，
// 也会进入 JSON 解析，并在非 thinking 分支清空未正常 stop 的块状态。
func (g *nativeAnthropicThinkingSigGuard) observeData(payload string) (int, bool) {
	if !strings.Contains(payload, "thinking") &&
		!strings.Contains(payload, "signature_delta") &&
		!strings.Contains(payload, "content_block_stop") &&
		!strings.Contains(payload, "content_block_start") {
		return 0, false
	}
	var probe struct {
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
			Thinking  string `json:"thinking"`
		} `json:"content_block"`
		Delta struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		} `json:"delta"`
	}
	if err := json.Unmarshal([]byte(payload), &probe); err != nil {
		return 0, false
	}
	switch probe.Type {
	case "content_block_start":
		if probe.ContentBlock.Type == "thinking" {
			if g.blocks == nil {
				g.blocks = make(map[int]*nativeAnthropicBlockSigState)
			}
			g.blocks[probe.Index] = &nativeAnthropicBlockSigState{
				signed: strings.TrimSpace(probe.ContentBlock.Signature) != "",
				// 与非流式 fillNativeAnthropicThinkingSignatures 对齐：上游把整段
				// 思考放在 content_block_start、不发 thinking_delta 时也算有正文。
				hasText: strings.TrimSpace(probe.ContentBlock.Thinking) != "",
			}
		} else {
			// 其它类型的块开始：放弃尚未正常 stop 的 thinking 块（畸形流），
			// 保持保守。子串预筛放行了 content_block_start，此分支才真正可达。
			g.blocks = nil
		}
	case "content_block_delta":
		if state := g.blocks[probe.Index]; state != nil {
			switch probe.Delta.Type {
			case "signature_delta":
				// 空值 signature_delta 不算真签名：上游发
				// {"type":"signature_delta","signature":""} 时仍需补签。
				if strings.TrimSpace(probe.Delta.Signature) != "" {
					state.signed = true
				}
			case "thinking_delta":
				// 与非流式 fillNativeAnthropicThinkingSignatures 保持一致：
				// 只有空格的占位块不算有正文，避免尾部空 thinking。
				if strings.TrimSpace(probe.Delta.Thinking) != "" {
					state.hasText = true
				}
			}
		}
	case "content_block_stop":
		if state := g.blocks[probe.Index]; state != nil {
			delete(g.blocks, probe.Index)
			// 只给有正文的块补签：空 thinking 块补签会造出尾部空 thinking，
			// 部分客户端把最后一个块当结果，会得到空结果。
			if !state.signed && state.hasText {
				return probe.Index, true
			}
		}
	}
	return 0, false
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot（二开：按块记录补签槽位）
// nativeAnthropicThinkingSigSlot 记录一个待补签 thinking 块的补签位置与 index。
// linePos 指向 pendingFrame 中对应 content_block_stop 事件的起始行之前，保证
// 同一帧缓冲里有多个无签名 thinking 块时，每个签名都紧贴自己的 stop 事件。
type nativeAnthropicThinkingSigSlot struct {
	linePos int
	index   int
}

// nativeAnthropicSSEEventFieldLine 判断一行是否属于当前 SSE 事件的字段行
// （event/id/retry），用于把补签帧定位到对应事件的最前面。
func nativeAnthropicSSEEventFieldLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "event:") ||
		strings.HasPrefix(trimmed, "id:") ||
		strings.HasPrefix(trimmed, "retry:")
}

// nativeAnthropicSSEEventNameLine 取出 event 行的名字；非 event 行返回 false。
func nativeAnthropicSSEEventNameLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "event:") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, "event:")), true
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos（二开：按帧内行序配对 data/event，连续同类型事件不串位）
// nativeAnthropicThinkingSigInsertPos 返回补签帧在 pendingFrame 中的插入下标，
// currentType 是当前 data 行的事件类型（补签场景下恒为 content_block_stop）。
// 先按帧内行序给 event 行与 data 行配对：若某 event 行前面已有未归属的 data 行，
// 说明上游采用「data 在前、event 在后」的顺序，该 event 行属于前一个事件。
// 再从尾部向前找最近的 event 行：
//   - 若它属于当前事件（名字一致且不是已被前一条 data 用掉的 event 行），插入到它
//     （连同紧贴它之前的 id/retry 字段行）之前，使签名帧紧邻该 stop 事件的起始位置；
//   - 若它属于上一个事件（data 先于 event 或事件类型不同），不能回退越过它，否则会把
//     上一事件的 data 与 event 拆开，此时插在当前 data 行之前。
func nativeAnthropicThinkingSigInsertPos(pendingFrame []string, currentType string) int {
	// dataBeforeEvent 标记被前一条 data 行用掉的 event 行下标；连续同类型的
	// stop 事件紧挨着出现时，靠它区分尾部 event 行到底属于上一事件还是当前事件。
	dataBeforeEvent := make(map[int]bool)
	hasPendingEvent := false
	hasUnlabeledData := false
	for i, line := range pendingFrame {
		if _, ok := nativeAnthropicSSEEventNameLine(line); ok {
			if hasUnlabeledData {
				dataBeforeEvent[i] = true
				hasUnlabeledData = false
				hasPendingEvent = false
				continue
			}
			hasPendingEvent = true
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "data:") {
			if !hasPendingEvent {
				hasUnlabeledData = true
			}
		}
	}
	pos := len(pendingFrame)
	for pos > 0 {
		// 注释/心跳行（":..."）可以夹在 event 行与 data 行之间；它不属于事件字段，
		// 回溯时直接跨过，否则尾部会停在注释行并把补签帧插进 event 与 data 之间。
		if nativeAnthropicSSECommentLine(pendingFrame[pos-1]) {
			pos--
			continue
		}
		if !nativeAnthropicSSEEventFieldLine(pendingFrame[pos-1]) {
			break
		}
		pos--
		if name, ok := nativeAnthropicSSEEventNameLine(pendingFrame[pos]); ok {
			if name != currentType || dataBeforeEvent[pos] {
				return len(pendingFrame)
			}
			// 跳过紧贴该 event 行之前的 id/retry 字段行（仍属同一事件）。
			for pos > 0 && nativeAnthropicSSEEventFieldLine(pendingFrame[pos-1]) {
				if _, isEvent := nativeAnthropicSSEEventNameLine(pendingFrame[pos-1]); isEvent {
					break
				}
				pos--
			}
			return pos
		}
	}
	return len(pendingFrame)
}

// nativeAnthropicSSECommentLine 判断一行是否是 SSE 注释/心跳行（以 ":" 开头）。
func nativeAnthropicSSECommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), ":")
}

// nativeAnthropicSyntheticSigSSE 构造补发合成签名用的 SSE 事件对。
func nativeAnthropicSyntheticSigSSE(index int) string {
	return "event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":" + fmt.Sprintf("%d", index) +
		",\"delta\":{\"type\":\"signature_delta\",\"signature\":\"" + nativeAnthropicSyntheticThinkingSignature + "\"}}\n\n"
}

// fillNativeAnthropicThinkingSignatures 给非流式 Anthropic 响应里签名为空的
// thinking 块填合成签名。只处理顶层 content 数组中 type=="thinking" 的块；
// redacted_thinking、缺签名的其它块、非法 JSON 一律原样返回。
func fillNativeAnthropicThinkingSignatures(body []byte) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	content := gjson.GetBytes(body, "content")
	if !content.IsArray() {
		return body
	}
	updated := body
	changed := false
	for i, block := range content.Array() {
		if block.Get("type").String() != "thinking" {
			continue
		}
		if strings.TrimSpace(block.Get("signature").String()) != "" {
			continue
		}
		// 只给有正文的块补签：空 thinking 块补签会造出尾部空 thinking，
		// 部分客户端把最后一个块当结果，会得到空结果。
		if strings.TrimSpace(block.Get("thinking").String()) == "" {
			continue
		}
		next, err := sjson.SetBytes(updated, "content."+fmt.Sprintf("%d", i)+".signature", nativeAnthropicSyntheticThinkingSignature)
		if err != nil {
			return body
		}
		updated = next
		changed = true
	}
	if !changed {
		return body
	}
	return updated
}

// forwardAnthropicViaNativeAnthropicEndpoint 将 Anthropic Messages 请求零转换
// 直通到国产供应商的原生 Anthropic 端点。仅做模型名映射与少量 body 清洗
// （空文本块 / web-search 历史块），协议本身不转换。对 DeepSeek 官方账号补齐
// tool_use 历史的单个空格占位 thinking 块（thinking 模式下缺 thinking 会被上游 400）。
func (s *OpenAIGatewayService) forwardAnthropicViaNativeAnthropicEndpoint(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()
	SetActualOpenAIUpstreamEndpoint(c, "/v1/messages")

	originalModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if originalModel == "" {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := gjson.GetBytes(body, "stream").Bool()
	requestedReasoningEffort := RequestedReasoningEffortFromContext(ctx)
	if requestedReasoningEffort == nil {
		requestedReasoningEffort = NormalizeClaudeOutputEffort(gjson.GetBytes(body, "output_config.effort").String())
	}
	if IsCNProvider(account.Platform) {
		policyBody, _, policyErr := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, body)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
			}
			return nil, policyErr
		}
		body = policyBody
	}

	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if upstreamModel != originalModel {
		rewritten, err := sjson.SetBytes(body, "model", upstreamModel)
		if err != nil {
			return nil, fmt.Errorf("rewrite model: %w", err)
		}
		body = rewritten
	}
	if normalized, changed := NormalizeGLM53AnthropicThinking(body, upstreamModel); changed {
		body = normalized
		if ctx != nil {
			if policy, bound := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); bound && IsCNProvider(account.Platform) {
				// Final pass is cap-only: nil mappings avoid remapping the original client effort already mapped above.
				capped, _, policyErr := ApplyOpenAIReasoningEffortPolicy(body, policy.maxEffort, nil, policy.overLimit)
				if policyErr == nil {
					// low/high/max are the existing NormalizeGLM53AnthropicThinking contract.
					switch effort := gjson.GetBytes(capped, "output_config.effort").String(); effort {
					case "low", "high", "max":
						body = capped
					default:
						policyErr = fmt.Errorf("GLM-5.3 does not support capped reasoning effort %q (supported: low, high, max): %w", effort,
							&ReasoningEffortOverLimitError{Requested: gjson.GetBytes(body, "output_config.effort").String(), Max: NormalizeMaxReasoningEffort(policy.maxEffort)})
					}
				}
				if policyErr != nil {
					if IsReasoningEffortPolicyDenied(policyErr) {
						MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
						writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
					}
					return nil, policyErr
				}
			}
		}
	}

	// 记录客户端请求的推理强度：优先 Claude 协议的 output_config.effort；
	// 缺失且 thinking 已启用时，按国产 passback-required 模型兜底为 high
	// （对齐 Anthropic 网关 gateway_handler 的记录语义，避免该路径长期落 NULL）。
	reasoningEffort := ApplyThinkingEnabledFallback(
		NormalizeClaudeOutputEffort(gjson.GetBytes(body, "output_config.effort").String()),
		body,
		billingModel,
	)

	// 与 Anthropic 平台 passthrough 相同的 pre-filter：剥离空文本块与上游
	// 无法接受的 web-search 历史块（GLM/Kimi/DeepSeek 对 server_tool_use 400）。
	body = StripEmptyTextBlocks(body)
	body = FilterWebSearchHistoryBlocks(body, upstreamModel)
	// FORK-ANCHOR: synthetic-thinking-signature-request-strip（二开：与官方
	// Anthropic passthrough 一致的签名预过滤。mappedModel 落在 anthropic-strict
	// 协议族时剔除无效签名/空签名的历史 thinking 块，避免上游 400；国产
	// passback-required 上游由 ShouldPreFilterThinkingBlocks 门控直接放行。）
	body = FilterThinkingBlocks(body, upstreamModel)

	// thinking 模式下 DeepSeek 要求工具续接历史回传 thinking 块；缺失时上游
	// 自动恢复失败会返回 400。仅对 DeepSeek 官方账号、thinking 启用时生效。
	if shouldRepairDeepSeekAnthropicThinking(account, body) {
		body = ensureDeepSeekAnthropicThinkingBlocks(body)
	}

	logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] account=%d(%s) platform=%s model=%s upstream=%s stream=%v",
		account.ID, account.Name, account.Platform, originalModel, upstreamModel, clientStream)

	apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return nil, fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err := s.nativeAnthropicTargetURL(account)
	if err != nil {
		return nil, err
	}

	proxyURL := AccountProxyURLFailClosed(account)

	upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, clientStream)
	upstreamReq, _, err := s.buildNativeAnthropicUpstreamRequest(upstreamCtx, c, account, body, apiKey, targetURL)
	releaseUpstreamCtx()
	if err != nil {
		return nil, err
	}

	// adaptive/anthropic 协议账号的真实出站端点是供应商原生 /v1/messages（非
	// Responses）。发送前记录实际端点与最终映射模型，404/500 等失败没有
	// OpenAIForwardResult 时错误日志仍能报告真实值。
	SetOpsUpstreamEndpoint(c, "/v1/messages")
	SetOpsUpstreamModel(c, upstreamModel)

	// FORK-ANCHOR: upstream-wait-keepalive (二开：等上游响应头期间给客户端发心跳)
	resp, err := s.doOpenAIUpstreamWithClientKeepalive(c, clientStream, anthropicUpstreamWaitPing, upstreamReq, proxyURL, account)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, true)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if !isClaudeSafeguardForAccount(account, resp.StatusCode, respBody, originalModel, billingModel, upstreamModel) {
			if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
				return nil, foErr
			}
		}
		// 非 failover 错误：经共享 compat handler 以 Anthropic 格式回写
		// （透传规则、ops 记录、cyber_policy 与 CC 回退路径一致）。
		return s.handleAnthropicErrorResponse(resp, c, account, originalModel, billingModel, upstreamModel)
	}

	var result *OpenAIForwardResult
	if clientStream {
		result, err = s.handleNativeAnthropicStreamingResponse(ctx, resp, c, account, originalModel, billingModel, upstreamModel, reasoningEffort, startTime)
	} else {
		result, err = s.handleNativeAnthropicBufferedResponse(ctx, resp, c, account, originalModel, billingModel, upstreamModel, reasoningEffort, startTime)
	}
	if result != nil {
		result.RequestedReasoningEffort = requestedReasoningEffort
	}
	return result, err
}

// nativeAnthropicTargetURL 组装国产供应商原生 Anthropic messages 端点。
// 第三方端点保持朴素路径，不附加 ?beta=true。
func (s *OpenAIGatewayService) nativeAnthropicTargetURL(account *Account) (string, error) {
	baseURL := strings.TrimSpace(account.GetAnthropicProtocolBaseURL())
	if baseURL == "" {
		return "", fmt.Errorf("account %d has no anthropic protocol base url", account.ID)
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return nativeAnthropicMessagesURL(account, validatedURL), nil
}

// nativeAnthropicMessagesURL 由已校验的 Anthropic 协议基址拼出 messages 端点，转发与
// 连接测试共用。按模型分流的聚合平台（OpenCode、Command Code 等）的基址可能沿用带 /v1
// 的 Chat Completions 基址，用版本感知拼接避免 /v1/v1/messages；其余供应商朴素拼接。
func nativeAnthropicMessagesURL(account *Account, validatedBaseURL string) string {
	return anthropicProtocolEndpointURL(account, validatedBaseURL, "/v1/messages")
}

// anthropicProtocolEndpointURL 由已校验的 Anthropic 协议基址拼出端点（endpoint 以 "/v1"
// 开头），OpenAI 族原生 Anthropic 链与 generic 链共用。版本感知拼接：base 已带 /v1 时
// 不再追加，避免拼出 /v1/v1/messages（按模型分流平台的 Chat Completions base 带 /v1；
// Ollama Cloud 的 anthropic 默认 base 不带，自定义可能带）；其余供应商朴素拼接。
// 端点从不附加 ?beta=true：第三方端点不接受该参数，Cloudflare 账号 REST 端点还会直接
// 拒绝（其 messages 端点的判定见 buildAnthropicMessagesURL，两处语义保持一致）。
func anthropicProtocolEndpointURL(account *Account, validatedBaseURL, endpoint string) string {
	if account.routesByModel() || account.IsOllamaCloud() || isOllamaCloudOutboundBaseURL(validatedBaseURL) {
		return buildOpenAIEndpointURL(validatedBaseURL, endpoint)
	}
	return strings.TrimRight(validatedBaseURL, "/") + endpoint
}

func resolveMappedUpstreamModel(account *Account, body []byte, defaultMappedModel string) string {
	original := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	billing := resolveOpenAIForwardModel(account, original, defaultMappedModel)
	return normalizeOpenAIModelForUpstream(account, billing)
}

func (s *OpenAIGatewayService) buildNativeAnthropicUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	apiKey string,
	targetURL string,
	sessionBodies ...[]byte,
) (*http.Request, []byte, error) {
	guardedBody, guardErr := guardAnthropicImages(ctx, c, s.cfg, body)
	if guardErr != nil {
		return nil, nil, guardErr
	}
	body = guardedBody
	// 能力维度 body sanitize：与 Anthropic 平台 passthrough 相同，按 beta
	// header 决定是否保留 body 中的 beta 能力字段，避免客户端"body 带字段但
	// header 忘带 token"的 bug 让第三方上游 400。
	clientBeta := ""
	if c != nil && c.Request != nil {
		clientBeta = getHeaderRaw(c.Request.Header, "anthropic-beta")
	}
	if beta, ok := account.HeaderOverrideValue("anthropic-beta"); ok {
		clientBeta = beta
	}
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokens(body, clientBeta); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与 nativeAnthropicTargetURL
	// 的 base 取值同源（GetAnthropicProtocolBaseURL，adaptive 时是 Anthropic 协议
	// 地址而非 CC/Responses 地址），详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, account.GetAnthropicProtocolBaseURL(), body)

	// FORK-ANCHOR: ag-hub-thinking-effort-mode
	// 聚合中转账号的思考档位：messages→anthropic、cc→anthropic、responses→anthropic
	// 三条转换链最终都从这里出站。
	if rewritten, changed := ApplyThinkingEffortModeFromContext(ctx, account, body, "output_config.effort"); changed {
		body = rewritten
	}

	// Ollama Cloud 请求期定价预检（api_protocol=anthropic 的独立构造器，覆盖
	// messages / responses / chat_completions 三条 anthropic 原生直通入站）：未定价
	// 模型在任何上游 I/O 之前显式 400，且 400 已由 helper 写出。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !allowedHeaders[lowerKey] {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，注入上游认证（默认 x-api-key；可经 extra
	// anthropic_apikey_auth_scheme 切换 Authorization: Bearer；Ollama Cloud
	// 上游按实际 base_url 强制 Bearer，与 nativeAnthropicTargetURL 同源）。
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	setAnthropicAPIKeyAuthHeader(req.Header, account, apiKey, account.GetAnthropicProtocolBaseURL())

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	if getHeaderRaw(req.Header, "anthropic-version") == "" {
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
	}

	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, req.Header)

	// 账号级请求头覆写（最终生效，覆盖上面所有来源的同名头）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())
	payloads := append([][]byte{body}, sessionBodies...)
	applyOpenCodeSessionHeader(c, account, targetURL, req.Header, payloads...)

	return req, body, nil
}

// handleNativeAnthropicBufferedResponse 处理非流式原生 Anthropic 响应：
// 校验 JSON、解析 usage、透传响应头后原样回写（仅工具名反向还原）。
func (s *OpenAIGatewayService) handleNativeAnthropicBufferedResponse(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	var raw json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, err, billingModel)
	}

	usage := parseClaudeUsageFromResponseBody(body)
	MarkNativeAnthropicRefusalOrSafety(c, claudeAccountPlatform(account), body, usage, originalModel, billingModel, upstreamModel)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	body = reverseToolNamesIfPresent(c, body)
	// FORK-ANCHOR: native-anthropic-thinking-signature-backfill（非流式：给空签名 thinking 块补合成签名）
	body = fillNativeAnthropicThinkingSignatures(body)
	c.Data(resp.StatusCode, contentType, body)

	return &OpenAIForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         claudeUsageToOpenAIUsage(usage),
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		UpstreamEndpoint:              "/v1/messages",
		Stream:                        false,
		ReasoningEffort:               reasoningEffort,
		Duration:                      time.Since(startTime),
	}, nil
}

// handleNativeAnthropicStreamingResponse 处理流式原生 Anthropic 响应：
// 字节级 SSE 中继（逐行透传、按事件边界 flush），同时解析 usage。
// 骨架与 handleStreamingResponseAnthropicAPIKeyPassthrough 一致。
func (s *OpenAIGatewayService) handleNativeAnthropicStreamingResponse(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "text/event-stream"
	}
	c.Header("Content-Type", contentType)
	if c.Writer.Header().Get("Cache-Control") == "" {
		c.Header("Cache-Control", "no-cache")
	}
	if c.Writer.Header().Get("Connection") == "" {
		c.Header("Connection", "keep-alive")
	}
	c.Header("X-Accel-Buffering", "no")
	if v := resp.Header.Get("x-request-id"); v != "" {
		c.Header("x-request-id", v)
	}

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	sawTerminalEvent := false
	// FORK-ANCHOR: mm-low-native-empty-stream-failover-eof（二开：跟踪是否收到过非 ping 的
	// data 事件。ping 会让 c.Writer.Written() 恒 true，只看 Written() 无法区分
	// 「已输出内容」与「只收到 keepalive」，空流判定必须单独排除 ping。）
	sawNonPingData := false
	// FORK-ANCHOR: native-anthropic-thinking-signature-backfill（流式：空签名 thinking 块在 stop 前补合成签名）
	// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot（按块独立的补签槽位）
	var sigGuard nativeAnthropicThinkingSigGuard
	var pendingFrame []string
	var sigSlots []nativeAnthropicThinkingSigSlot
	// FORK-ANCHOR: native-anthropic-sse-multiline-data（二开：流内按帧聚合多行 data 行后再观测 usage/终止/补签）
	var frameDataLines []string
	frameDataStart := 0

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func(scanBuf *sseScannerBuf64K) {
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			line := scanner.Text()
			// 心跳行不刷新数据间隔计时：只发心跳的上游挂流必须能被
			// StreamDataIntervalTimeout 熔断（issue #7955）。
			if !anthropicSSELineIsHeartbeat(line) {
				atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			}
			if !sendEvent(scanEvent{line: line}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	defer close(done)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}
	inPartialEvent := false
	// FORK-ANCHOR: native-anthropic-synthetic-frame-boundary（二开：在帧中间插入补签帧前先写空行边界，保证合成帧是独立 SSE 事件）
	// atFrameBoundary 表示输出流当前位置是否位于 SSE 事件边界（流首或上一行刚写出空行）。
	// 标准空行分帧下补签帧本就位于事件边界，不追加任何字节；只有畸形无空行上游导致
	// 补签帧落在帧中间（linePos>0）时才需要先补空行终止前一事件。
	atFrameBoundary := true
	// FORK-ANCHOR: native-anthropic-sse-frame-buffering（二开：按完整 SSE 帧缓冲写出，
	// 补签帧必须整体插在 stop 帧之前，不能拆开 event 行与其 data 行）
	// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot（二开：按记录的位置逐块插入补签帧）
	flushSSEFrame := func() {
		if len(pendingFrame) > 0 && !clientDisconnected {
			writeSigSlot := func(slot nativeAnthropicThinkingSigSlot) {
				if clientDisconnected {
					return
				}
				if !atFrameBoundary {
					if _, err := io.WriteString(w, "\n"); err != nil {
						clientDisconnected = true
						logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
						return
					}
				}
				if _, err := io.WriteString(w, nativeAnthropicSyntheticSigSSE(slot.index)); err != nil {
					clientDisconnected = true
					logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
					return
				}
				atFrameBoundary = true
			}
			slotIdx := 0
			for i, frameLine := range pendingFrame {
				for slotIdx < len(sigSlots) && sigSlots[slotIdx].linePos <= i {
					writeSigSlot(sigSlots[slotIdx])
					slotIdx++
				}
				if clientDisconnected {
					break
				}
				restored := reverseToolNamesIfPresentString(c, frameLine)
				if _, err := io.WriteString(w, restored); err != nil {
					clientDisconnected = true
					logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
				} else if _, err := io.WriteString(w, "\n"); err != nil {
					clientDisconnected = true
					logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
				} else {
					atFrameBoundary = frameLine == ""
				}
			}
			for ; slotIdx < len(sigSlots); slotIdx++ {
				writeSigSlot(sigSlots[slotIdx])
			}
			if !clientDisconnected {
				flusher.Flush()
				lastDataAt = time.Now()
				resetKeepaliveTimer()
				inPartialEvent = false
			}
		}
		pendingFrame = pendingFrame[:0]
		sigSlots = sigSlots[:0]
		// 帧结束即事件边界：丢弃未闭合的残缺 data 残片，恢复正常分帧读取。
		frameDataLines = frameDataLines[:0]
	}

	// FORK-ANCHOR: native-anthropic-stream-interruption-error-event（二开：已输出后流中断补 Anthropic
	// 标准 event: error，与 M→R 的 writeInterruptionError 对齐；未输出时不写，交给上层 failover）
	// FORK-ANCHOR: mm-low-native-empty-stream-failover-eof（二开：只收到 ping 时
	// c.Writer.Written() 已为 true 但客户端没收到任何语义内容，不应写中断 error 帧，
	// 交给上层 failover 换号；判定改用 sawNonPingData。）
	writeInterruptionError := func() {
		if clientDisconnected || !sawNonPingData {
			return
		}
		writeAnthropicError(c, http.StatusBadGateway, "api_error", "Upstream stream interrupted")
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				flushSSEFrame()
				if !clientDisconnected {
					flusher.Flush()
				}
				if !sawTerminalEvent {
					// FORK-ANCHOR: mm-low-native-empty-stream-failover-eof（二开：空流/缺终止且
					// 未输出任何内容（含只收到 ping）时返回 502 UpstreamFailoverError 换号，
					// 对齐 API 透传（gateway_anthropic_passthrough.go）；已输出则保持普通 error。）
					if !clientDisconnected && !sawNonPingData && !usage.hasObservedTokens() {
						return nil, &UpstreamFailoverError{
							StatusCode:             http.StatusBadGateway,
							ResponseBody:           []byte(anthropicEmptyStreamErrorJSON),
							RetryableOnSameAccount: account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
						}
					}
					writeInterruptionError()
					return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
						fmt.Errorf("stream usage incomplete: missing terminal event")
				}
				return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime), nil
			}
			if ev.err != nil {
				flushSSEFrame()
				if sawTerminalEvent {
					return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime), nil
				}
				if clientDisconnected {
					return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
						fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err)
				}
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
						fmt.Errorf("stream usage incomplete: %w", ev.err)
				}
				writeInterruptionError()
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime), ev.err
				}
				return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
					fmt.Errorf("stream read error: %w", ev.err)
			}

			line := ev.line
			if data, ok := extractAnthropicSSEDataLine(line); ok {
				// FORK-ANCHOR: native-anthropic-sse-multiline-data（二开：多行 data 帧按规范以换行拼接后再解析）
				// 前面积累了拼不成合法 JSON 的残片时，若当前行自身是完整 JSON/[DONE]，
				// 丢弃残片并按单行事件处理，避免坏行长期占据缓冲。
				if len(frameDataLines) > 0 {
					prevJoined := strings.TrimSpace(strings.Join(frameDataLines, "\n"))
					currentTrimmed := strings.TrimSpace(data)
					if !anthropicSSEDataPayloadComplete(prevJoined) && anthropicSSEDataPayloadComplete(currentTrimmed) {
						frameDataLines = frameDataLines[:0]
					}
				}
				if len(frameDataLines) == 0 {
					frameDataStart = len(pendingFrame)
				}
				frameDataLines = append(frameDataLines, data)
				joined := strings.Join(frameDataLines, "\n")
				trimmed := strings.TrimSpace(joined)
				if anthropicSSEDataPayloadComplete(trimmed) {
					// FORK-ANCHOR: mm-low-native-empty-stream-failover-eof（二开：与 API 透传同口径，
					// ping 之外的完整 data 事件才算输出过内容）
					if !strings.EqualFold(strings.TrimSpace(gjson.Get(trimmed, "type").String()), "ping") {
						sawNonPingData = true
					}
					observer.ObserveAnthropic([]byte(trimmed))
					if anthropicStreamEventIsTerminal("", trimmed) {
						sawTerminalEvent = true
					}
					// Anthropic 标准的 error 事件也是流的终止：上游报错后不会再发
					// message_stop。不识别时会误报 missing terminal event 并按账号
					// 调度失败上报，导致错误分类失真。
					if trimmed != "" && gjson.Get(trimmed, "type").String() == "error" {
						sawTerminalEvent = true
					}
					// FORK-ANCHOR: native-anthropic-first-token-exclude-ping（吸收上游 0.2.32 ca0a0e7b8：ping 不计首 token）
					if firstTokenMs == nil && trimmed != "" && trimmed != "[DONE]" && !anthropicStreamDataIsPing(trimmed) {
						ms := int(time.Since(startTime).Milliseconds())
						firstTokenMs = &ms
					}
					parseSSEUsagePassthrough(joined, usage)
					// FORK-ANCHOR: native-anthropic-thinking-signature-backfill
					// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot
					// 跟踪 thinking 块签名状态；发现无签名块即将 stop 时按块追加补签槽位。
					// 插入点按事件首条 data 行之前（frameDataStart）计算：单行时等同于
					// 旧行为，多行时跳过本事件的 data 行，落点仍在 event 行/首条 data 行之前。
					if idx, need := sigGuard.observeData(trimmed); need {
						sigSlots = append(sigSlots, nativeAnthropicThinkingSigSlot{
							linePos: nativeAnthropicThinkingSigInsertPos(pendingFrame[:frameDataStart], gjson.Get(trimmed, "type").String()),
							index:   idx,
						})
					}
					frameDataLines = frameDataLines[:0]
				}
				trimmedBytes := []byte(trimmed)
				if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(trimmedBytes, "type").String()), "error") {
					if !MarkClaudeSafeguardErrorForAccount(c, account, http.StatusOK, trimmedBytes, usage, originalModel, billingModel, upstreamModel) {
						MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, trimmedBytes, resp.Header.Get("x-request-id"))
					}
				} else if MarkNativeAnthropicRefusalOrSafety(c, claudeAccountPlatform(account), trimmedBytes, usage, originalModel, billingModel, upstreamModel) {
					UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
				}
			} else {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "event:") {
					eventName := strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
					if anthropicStreamEventIsTerminal(eventName, "") || strings.EqualFold(eventName, "error") {
						sawTerminalEvent = true
					}
				}
			}

			pendingFrame = append(pendingFrame, line)
			if line == "" {
				flushSSEFrame()
			} else if !clientDisconnected {
				inPartialEvent = true
			}

		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
					fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, upstreamModel, streamInterval)
			// FORK-ANCHOR: mm-low-native-empty-stream-failover-timeout（二开：与 EOF 分支同款——
			// 未输出任何内容（含只收到 ping）时返回 502 UpstreamFailoverError 换号；
			// 已输出则保持普通 error。）
			if !sawNonPingData && !usage.hasObservedTokens() {
				return nil, &UpstreamFailoverError{
					StatusCode:             http.StatusBadGateway,
					ResponseBody:           []byte(anthropicEmptyStreamErrorJSON),
					RetryableOnSameAccount: account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
				}
			}
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, upstreamModel)
			}
			writeInterruptionError()
			return s.nativeAnthropicStreamResult(c, resp, usage, firstTokenMs, clientDisconnected, originalModel, billingModel, upstreamModel, reasoningEffort, startTime),
				fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if inPartialEvent {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[CN Anthropic 直通] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

// nativeAnthropicStreamResult 组装流式直通结果；流中断时同样返回已观测到的
// usage 与错误一起带出，避免上游已计量的请求漏记漏计费（对齐 issue #5148 语义）。
func (s *OpenAIGatewayService) nativeAnthropicStreamResult(
	c *gin.Context,
	resp *http.Response,
	usage *ClaudeUsage,
	firstTokenMs *int,
	clientDisconnect bool,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
) *OpenAIForwardResult {
	if usage == nil {
		usage = &ClaudeUsage{}
	}
	return &OpenAIForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         claudeUsageToOpenAIUsage(usage),
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		UpstreamEndpoint:              "/v1/messages",
		Stream:                        true,
		ReasoningEffort:               reasoningEffort,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}
}

// claudeUsageToOpenAIUsage 把 Anthropic 格式 usage 映射到 OpenAI 网关统一的
// 用量结构。Anthropic 的 input_tokens 不含缓存读写，而 OpenAI 网关内部
// 约定 InputTokens 是包含缓存明细的总输入；这里必须先合并，RecordUsage
// 才能准确拆回互斥的计费桶。
func claudeUsageToOpenAIUsage(u *ClaudeUsage) OpenAIUsage {
	if u == nil {
		return OpenAIUsage{}
	}
	return OpenAIUsage{
		InputTokens:                     u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens,
		OutputTokens:                    u.OutputTokens,
		CacheCreationInputTokens:        u.CacheCreationInputTokens,
		CacheCreation5mTokens:           u.CacheCreation5mTokens,
		CacheCreation1hTokens:           u.CacheCreation1hTokens,
		CacheReadInputTokens:            u.CacheReadInputTokens,
		cacheCreationInputTokensPresent: u.cacheCreationInputTokensPresent,
	}
}
