package service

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
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// 本文件收敛三个 CC（Chat Completions）forwarder 之间重复的 HTTP 管线与 SSE
// 循环骨架（PR #3802 遗留项）：
//
//   - forwardAsRawChatCompletions          （原生 CC 直转）
//   - forwardResponsesViaRawChatCompletions（/v1/responses → CC 回退）
//   - forwardAnthropicViaRawChatCompletions（/v1/messages → CC 回退）
//
// 以及 messages / chat_completions 两条 Responses 主路径中逐字相同的错误处理块。
// 骨架是对既有内联代码的等价提取；在此骨架之上，本文件还承载了两条 CC 回退路径
// 的二开行为：非流式响应形态校验（502 api_error）、严格 usage 提取与缺失告警、
// 畸形 usage 剥离重试、流式 usage 在 chunk 解析成功后采集。各改动点见紧邻的
// FORK-ANCHOR 标记。各路径的差异（GLM effort 归一化、fast policy、Grok 分支、
// ClientDisconnect 语义等）仍留在调用方，属于有意保留的行为差异，不在此强行统一。
// FORK-ANCHOR: cc-fallback-file-header-fork-behaviors（二开：文件头说明本文件在等价提取骨架之上承载回退路径二开行为）

// flushBeforeUpstreamRead 在扫描器向上游读取新数据之前调用 flush。
//
// bufio.Scanner 只在缓冲里没有完整行时才调用 Read，所以 flush 恰好发生在
// "要等上游下一批数据"之前：已经到达的行不会被延后写给客户端，而同一次读取里
// 到达的多行（data 行与事件间空行、一次到达的多个事件）合并成一次 flush，
// 不再每行一次写系统调用。
type flushBeforeUpstreamRead struct {
	r     io.Reader
	flush func()
}

func (f *flushBeforeUpstreamRead) Read(p []byte) (int, error) {
	f.flush()
	return f.r.Read(p)
}

// newUpstreamSSEScanner 构造读取上游 SSE 流的行扫描器，按配置放大单行上限。
func (s *OpenAIGatewayService) newUpstreamSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))
	return scanner
}

// newStreamHeaderWriter 返回幂等的 SSE 响应头写入闭包：首次调用时透传过滤后的
// 上游响应头并写入标准 SSE 头 + 200 状态码，后续调用为 no-op。延迟到首个事件
// 写出前才提交响应头，使上游早期失败仍可改走 failover 或非流式错误响应。
func (s *OpenAIGatewayService) newStreamHeaderWriter(c *gin.Context, upstream http.Header) func() {
	headersWritten := false
	return func() {
		if headersWritten {
			return
		}
		headersWritten = true
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), upstream, s.responseHeaderFilter)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}
}

// readOpenAIUpstreamError 读取上游错误体并把 resp.Body 回卷为可重读的副本
// （下游 handleXxxErrorResponse 需要再次读取），返回原始错误体与脱敏后的
// 上游错误消息。
func (s *OpenAIGatewayService) readOpenAIUpstreamError(resp *http.Response) ([]byte, string) {
	respBody, upstreamMsg, _ := s.readOpenAIUpstreamErrorWithCompleteness(resp)
	return respBody, upstreamMsg
}

func (s *OpenAIGatewayService) readOpenAIUpstreamErrorWithCompleteness(resp *http.Response) ([]byte, string, bool) {
	limit := openAIUpstreamErrorBodyReadLimitForConfig(nil)
	if s != nil {
		limit = openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	complete := readErr == nil && int64(len(respBody)) <= limit
	if int64(len(respBody)) > limit {
		respBody = respBody[:limit]
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	return respBody, upstreamMsg, complete
}

// failoverOpenAIUpstreamHTTPError 对 >=400 的上游响应做 failover 判定：命中时
// 记录 ops 事件、执行账号级错误处置并返回 *UpstreamFailoverError；未命中返回
// nil，调用方继续走各自端点格式的非 failover 错误处理链。
func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	// FORK-ANCHOR: failover-compat-400-first（二开：兼容型 400 在通用 failover 判定前处理）
	if hit, _, _ := detectOpenAICyberPolicy(respBody); hit {
		return nil
	}
	if isClaudeSafeguardForAccount(account, resp.StatusCode, respBody, upstreamModel) {
		return nil
	}
	if err := s.failoverOpenAICompatibility400(ctx, c, account, resp, respBody, false); err != nil {
		return err
	}
	shouldFailover := s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody)
	tempUnscheduled := false
	if c != nil && account != nil && account.Platform != PlatformGrok && !shouldFailover && !IsResponseCommitted(c) && s.rateLimitService != nil {
		tempUnscheduled = s.rateLimitService.CheckErrorPolicy(ctx, account, resp.StatusCode, respBody, upstreamModel) == ErrorPolicyTempUnscheduled
		shouldFailover = tempUnscheduled
	}
	if account != nil && account.Platform == PlatformGrok {
		shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
	}
	if account != nil && account.Platform == PlatformGrok {
		s.handleGrokAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
	}
	if !shouldFailover {
		return nil
	}
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	shouldDisable := tempUnscheduled
	if account.Platform != PlatformGrok && !tempUnscheduled {
		shouldDisable = s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, upstreamModel)
	}
	return s.newOpenAIAccountFailoverError(
		account,
		resp.StatusCode,
		resp.Header,
		respBody,
		upstreamMsg,
		shouldDisable,
		!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
	)
}

// openAIChatCompletionsTargetURL 解析账号的（非 Grok）Chat Completions 上游端点。
func (s *OpenAIGatewayService) openAIChatCompletionsTargetURL(account *Account) (string, error) {
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		if account.IsMultiProtocolAPIKey() {
			// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
			// 明文发到 api.openai.com。
			return "", fmt.Errorf("account %d has no openai base url", account.ID)
		}
		baseURL = "https://api.openai.com"
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return buildOpenAIChatCompletionsURL(validatedURL), nil
}

// resolveCCFallbackTarget 解析两条 CC 回退路径共用的账号凭证与上游端点
// （回退路径仅面向 APIKey 账号，凭证恒为 openai api_key）。
func (s *OpenAIGatewayService) resolveCCFallbackTarget(account *Account) (apiKey string, targetURL string, err error) {
	apiKey = strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return "", "", fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err = s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return "", "", err
	}
	return apiKey, targetURL, nil
}

// sendCCUpstreamRequest 构建并发送 CC 上游请求：分离的上游 context、OpenAI HTTP
// profile、标准头（含流式 Accept 切换）、客户端 header 白名单透传、自定义 UA 与
// 账号级 header 覆写，最后经代理发出。传输层失败（DNS/TCP/TLS，无 HTTP 响应）
// 统一由 handleOpenAIUpstreamTransportError 归一为 failover。
//
// userAgent 为空时保留默认 UA；Grok 的默认 UA 兜底由调用方解析后传入。
func (s *OpenAIGatewayService) sendCCUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	targetURL string,
	body []byte,
	stream bool,
	bearerToken string,
	userAgent string,
	grokCacheIdentity string,
) (*http.Response, error) {
	// DeepSeek thinking mode 要求历史 assistant 回传 reasoning_content。
	// Responses→CC 回退在加密-only / 缺 reasoning item 且缓存未命中时会漏掉该
	// 字段，上游 400 "The `reasoning_content` in the thinking mode must be
	// passed back to the API"。在共用出站点补空格占位，真实明文不覆盖。
	body = ensureDeepSeekChatReasoningPlaceholders(account, body)
	// 百炼对 temperature ≥ 2 回 400 "'temperature' must be Float"（越界，文案
	// 误导）；DeepSeek 系上游出站前钳进 [0, 1.99]。
	body = clampDeepSeekChatTemperature(account, body)
	// AI Studio rejects replayed tool calls without a Gemini thought signature.
	body = ensureGeminiChatThoughtSignatures(account, body)
	// Ollama Cloud 请求期定价预检（raw CC 出站）：未定价模型在任何上游 I/O 之前
	// 显式 400，且 400 已由 helper 写出。非 failover 错误 ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, err
	}
	// FORK-ANCHOR: ag-hub-thinking-effort-mode
	// 聚合中转账号的思考档位：CC 出站共用点，raw / 回退 / 转换链都经过这里。
	if rewritten, changed := ApplyThinkingEffortModeFromContext(ctx, account, body, "reasoning_effort"); changed {
		body = rewritten
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	releaseUpstreamCtx()
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	// 记录本次实际选择的协议端点，供错误日志和用量日志在没有
	// OpenAIForwardResult（例如 503/传输失败）时使用。每次发送都覆盖，
	// 避免 Gin context 在账号 failover 尝试之间残留旧端点。
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}

	// 透传白名单中的客户端 header。详见 openaiCCRawAllowedHeaders 的设计说明。
	for key, values := range c.Request.Header {
		lowerKey := strings.ToLower(key)
		if openaiCCRawAllowedHeaders[lowerKey] {
			for _, v := range values {
				upstreamReq.Header.Add(key, v)
			}
		}
	}
	if userAgent != "" {
		upstreamReq.Header.Set("user-agent", userAgent)
	}

	if account.Platform == PlatformGrok {
		if account.IsGrokOAuth() {
			applyGrokCLIHeaders(upstreamReq.Header)
		}
		applyGrokCacheHeaders(upstreamReq.Header, grokCacheIdentity)
	}
	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, upstreamReq.Header)
	applyOpenAIChatSessionIDHeader(c, account, upstreamReq.Header, body)

	// 账号级请求头覆写：放在所有内置默认头（含 Grok CLI 身份头）之后应用，
	// 使配置值获得除共享传输层强制头之外的最高优先级。
	account.ApplyHeaderOverrides(upstreamReq.Context(), upstreamReq.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, upstreamReq.Header, body)

	proxyURL := AccountProxyURLFailClosed(account)
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	return resp, nil
}

// ccStreamScanState 是 scanCCStream 返回的读取状态快照。
type ccStreamScanState struct {
	// Usage 为 include_usage chunk 中最近一次出现的有效用量（空对象或字段未识别
	// 不算有效，不会覆盖已采集的有效值）；终态事件中的用量由调用方在 finalize
	// 阶段自行覆盖。
	Usage OpenAIUsage
	// UsageSeen 表示流中至少出现过一次有效 usage，成功收尾时据此判定是否记缺失告警。
	// FORK-ANCHOR: cc-fallback-stream-usage-strict-state（二开：流式有效 usage 标记）
	UsageSeen bool
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// Err 为 scanner 读错误或读间隔超时 errAnthropicNativeStreamIdle（客户端
	// context 取消不属于此类，会原样带出）。
	// 非 nil 时调用方必须跳过 finalize 并返回 usage-incomplete 错误，避免
	// 把上游截断伪装成正常收尾。
	Err error
}

// scanCCStream 驱动两条 CC 回退路径共享的 SSE 读循环：提取 data 行、在 [DONE]
// 哨兵处停止、保留最新 usage、记录首 token 时延，并把每个解析成功的 chunk 交给
// emit 回调做各自的协议转换与写出。读错误按既有约定过滤 context 取消类噪声后
// 记入 Warn 日志。account 与 upstreamModel 用于在解析成 chunk 之前对原始 SSE 行
// 做 Ollama Cloud DeepSeek reasoning 归一化（未命中时字节级透传，语义等同不挂）。
//
// SSE 允许一个事件由多行 data 组成（按规范以 \n 连接，部分上游会把 JSON 拆行发），
// 因此这里做帧级累积：单行 data 能解析时按原行为立即处理；解析失败先缓存，
// 等后续 data 行拼接后再试；空行（事件边界）、[DONE] 或流结束时收尾，拼接后
// 仍解析失败才记 warn。
func (s *OpenAIGatewayService) scanCCStream(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	logPrefix string,
	requestID string,
	startTime time.Time,
	emit func(*apicompat.ChatCompletionsChunk),
) ccStreamScanState {
	var st ccStreamScanState

	// handlePayload 处理一条完整（可能由多行 data 拼接而成）的 data 载荷：
	// 识别 [DONE] 与流内错误，采集 usage 与 model 回显，把解析成功的 chunk
	// 交给 emit。parsed 为 false 时 parseErr 是 json 解析错误。
	handlePayload := func(payload string) (stop bool, parsed bool, parseErr error) {
		if payload == "[DONE]" {
			st.SawDone = true
			return true, true, nil
		}
		if failure := parseCCStreamUpstreamError(payload); failure != nil {
			st.Err = failure
			// FORK-ANCHOR: cc-fallback-stream-error-safety-mark（二开：流内错误帧同样留安全事件证据，
			// 与 C→R 路径口径一致）
			MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, []byte(payload), requestID)
			return true, true, nil
		}
		// FORK-ANCHOR: cc-scan-multiline-reasoning-normalize（二开：reasoning/thinking
		// 归一化作用于拼接完成的 payload。被拆成多行 data 的帧每一行单独看都不是
		// 合法 JSON，逐物理行归一化无法识别字段，必须在解析前对完整载荷再做一次；
		// 已含 reasoning_content 的帧不改写，单行帧结果与原逐行钩子一致。）
		payload = string(applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, []byte(payload)))
		// FORK-ANCHOR: cc-fallback-stream-chunk-shape-validation（二开：CC 回退流式 chunk
		// 形态校验与 C→C 直转对齐；合法 JSON 但缺 choices/非数组/元素非对象的帧按
		// upstream_stream_invalid_chunk 处理，非法 JSON 半截帧仍交给 pendingData 拼接）
		if gjson.Valid(payload) {
			if shapeErr := validateRawChatCompletionsStreamChunk([]byte(payload)); shapeErr != nil {
				st.Err = fmt.Errorf("%w: %v", ErrOpenAIUpstreamStreamInvalidChunk, shapeErr)
				return true, true, nil
			}
		}
		// 观察上游 CC chunk 回显的 model / service_tier（计费以回显为准）。
		// CC chunk 无 type 字段，按 untyped payload 观察（上游约束：只有终止
		// 事件与无类型 body 报告实际处理档位）。
		var chunk apicompat.ChatCompletionsChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			// FORK-ANCHOR: cc-fallback-malformed-usage-tolerant-stream（二开：流式 chunk 的 usage 畸形不丢弃整帧，剥离后重试并按缺失处理）
			if stripped, ok := stripCCMalformedUsage([]byte(payload)); ok {
				var retried apicompat.ChatCompletionsChunk
				if retryErr := json.Unmarshal(stripped, &retried); retryErr == nil {
					chunk = retried
					err = nil
				}
			}
			if err != nil {
				return false, false, err
			}
		}
		// FORK-ANCHOR: cc-fallback-observe-after-parse（二开：观察与安全标记移到 chunk 解析成功后，
		// 坏帧不再污染模型观察与安全事件；错误帧已在错误分支内打标）
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI([]byte(payload), "")
		}
		MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, []byte(payload), requestID)
		// FORK-ANCHOR: cc-fallback-stream-usage-strict（二开：scanCCStream 只在严格识别到有效 usage 时更新，空/未识别 usage 不覆盖已采集的有效值）
		// FORK-ANCHOR: cc-fallback-stream-usage-after-parse（二开：usage 提取与计费状态更新只在 chunk 解析成功后执行，解析失败的坏帧不污染 st.Usage/UsageSeen）
		// FORK-ANCHOR: cc-fallback-stream-usage-from-parsed-chunk（二开：畸形 usage 被剥离重试后 chunk.Usage 为 nil，
		// 不能再从原 payload 提取计费 usage，否则客户端无 usage 而计费非零）
		var validUsage *OpenAIUsage
		if chunk.Usage != nil {
			validUsage = extractCCStreamUsage(payload)
		}
		if validUsage != nil {
			st.Usage = *validUsage
			st.UsageSeen = true
			// FORK-ANCHOR: cc15-usage-zero-field-backfill（二开：客户端可见 usage 只填零字段）
			fillCCUsageZeroFields(chunk.Usage, *validUsage)
		}
		// FORK-ANCHOR: cc-fallback-stream-usage-strict-chunk（二开：剥离 chunk 上的无效 usage，避免下游桥接状态被空用量清零）
		if chunk.Usage != nil && validUsage == nil {
			chunk.Usage = nil
		}
		if st.FirstTokenMs == nil && !isOpenAIChatUsageOnlyStreamChunk(payload) && chatChunkStartsResponsesOutput(&chunk) {
			ms := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &ms
		}
		emit(&chunk)
		return false, true, nil
	}

	// pendingData 缓存解析失败、等待后续 data 行拼接的帧内容。
	var pendingData []string
	// FORK-ANCHOR: cc-scan-pending-bad-frame-recovery（二开：pendingData 行数/字节上限，防止无空行时坏帧无限增长）
	const (
		ccPendingDataMaxLines = 64
		ccPendingDataMaxBytes = 4 * 1024 * 1024
	)
	pendingDataBytes := func() int {
		size := 0
		for _, line := range pendingData {
			size += len(line) + 1
		}
		return size
	}
	droppingPendingWarn := func(reason string) {
		logger.L().Warn(logPrefix+": "+reason,
			zap.String("request_id", requestID),
			zap.Int("pending_lines", len(pendingData)),
		)
	}
	flushPending := func() (stop bool) {
		if len(pendingData) == 0 {
			return false
		}
		payload := strings.Join(pendingData, "\n")
		pendingData = pendingData[:0]
		stop, parsed, parseErr := handlePayload(payload)
		if !parsed {
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk",
				zap.Error(parseErr),
				zap.String("request_id", requestID),
			)
		}
		return stop
	}

	scanner := s.newUpstreamSSEScanner(resp.Body)
	// handleLine 处理一行上游 SSE；返回 true 表示读到 [DONE] 哨兵，停止读取。
	handleLine := func(line string) bool {
		// Ollama Cloud DeepSeek 出站：在解析成 chunk 之前把 reasoning/thinking 归一化
		// 成 reasoning_content，让协议转换器看到与官方 DeepSeek 完全一致的形态。
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok {
			// 空行是 SSE 事件边界：多行 data 帧到此收尾。
			if strings.TrimSpace(line) == "" {
				if stop := flushPending(); stop {
					return true
				}
			}
			return false
		}
		// FORK-ANCHOR: cc-scan-multiline-preserve-payload（二开：多行 data 拼接保留原始字节，
		// trimmed 副本只用于判空与 [DONE] 判定，避免行边界空白被 TrimSpace 改写）
		rawPayload := payload
		payload = strings.TrimSpace(payload)
		if payload == "" {
			return false
		}
		// [DONE] 可能是多行帧的一部分；先收尾未解析成功的累积帧再停止。
		if payload == "[DONE]" {
			flushPending()
			st.SawDone = true
			return true
		}
		if len(pendingData) > 0 {
			pendingData = append(pendingData, rawPayload)
			stop, parsed, _ := handlePayload(strings.Join(pendingData, "\n"))
			if stop || parsed {
				pendingData = pendingData[:0]
				return stop
			}
			// FORK-ANCHOR: cc-scan-pending-bad-frame-recovery（二开：拼接仍失败时先尝试把当前行当独立帧解析，坏行后漏发空行也能恢复后续正常 chunk）
			stop, parsed, _ = handlePayload(payload)
			if stop || parsed {
				droppingPendingWarn("dropping unparseable pending chat stream frame")
				pendingData = pendingData[:0]
				return stop
			}
			// 当前行单独也解析失败：保留累积，但超过上限时丢弃，避免无空行时无限增长。
			if len(pendingData) > ccPendingDataMaxLines || pendingDataBytes() > ccPendingDataMaxBytes {
				droppingPendingWarn("dropping oversized pending chat stream frame")
				pendingData = pendingData[:0]
			}
			return false
		}
		stop, parsed, _ := handlePayload(payload)
		if stop {
			return true
		}
		if parsed {
			return false
		}
		// 单行解析失败：可能是多行 data 帧的第一行，先缓存等后续行拼接。
		pendingData = append(pendingData, rawPayload)
		// FORK-ANCHOR: cc-scan-pending-bad-frame-recovery（二开：单行即超限时直接丢弃，避免巨行常驻 pendingData）
		if len(pendingData) > ccPendingDataMaxLines || pendingDataBytes() > ccPendingDataMaxBytes {
			droppingPendingWarn("dropping oversized pending chat stream frame")
			pendingData = pendingData[:0]
		}
		return false
	}
	// 读间隔上限：上游返回 200 后挂住 SSE（不发数据也不断连）时结束读取，
	// 与原生 Responses / Chat 流路径共用 gateway.stream_data_interval_timeout。
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	if streamInterval <= 0 {
		for scanner.Scan() {
			if handleLine(scanner.Text()) {
				break
			}
		}
		// 保留流内错误帧写入的 st.Err，不用读到 EOF 时的 nil 覆盖它。
		if err := scanner.Err(); err != nil && st.Err == nil {
			st.Err = err
		}
	} else {
		pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
		defer pump.stop()
		for {
			line, rerr := pump.next()
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) && st.Err == nil {
					st.Err = rerr
				}
				break
			}
			if handleLine(line) {
				break
			}
		}
	}
	// 流结束时收尾残留的多行帧；仍解析失败则记 warn（数据已无法恢复）。
	flushPending()

	if errors.Is(st.Err, errAnthropicNativeStreamIdle) {
		// 关闭上游连接，解除泵 goroutine 阻塞的读并归还连接池位。
		_ = resp.Body.Close()
		logger.L().Warn(logPrefix+": data interval timeout",
			zap.String("request_id", requestID),
			zap.String("model", upstreamModel),
			zap.Duration("interval", streamInterval),
		)
		// FORK-ANCHOR: cc-fallback-nil-guard（二开：c 可能为 nil，判空后再取 Request）
		if s.rateLimitService != nil && c != nil && c.Request != nil {
			s.rateLimitService.HandleStreamTimeout(c.Request.Context(), account, upstreamModel)
		}
	} else if err := st.Err; err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	return st
}

// logCCStreamMissingDoneSentinel 记录"上游未发 [DONE] 哨兵即结束"的 debug 日志。
func logCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

// readCCUpstreamJSONResponse 读取并解析 CC 非流式 JSON 响应，失败时以调用方
// 端点格式回写错误；成功时顺带提取 usage。account 与 upstreamModel 用于在解析
// 成结构体之前对原始响应体做 Ollama Cloud DeepSeek reasoning 归一化（未命中时
// 字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) readCCUpstreamJSONResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	writeError compatErrorWriter,
) (*apicompat.ChatCompletionsResponse, OpenAIUsage, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, OpenAIUsage{}, fmt.Errorf("read upstream body: %w", err)
	}

	// Ollama Cloud DeepSeek 出站：在解析成结构体之前把 message/delta 里的
	// reasoning/thinking 归一化成 reasoning_content，让协议转换器看到与官方
	// DeepSeek 完全一致的形态。
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)

	payload := unwrapCCDataEnvelope(respBody)
	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(payload, &ccResp); err != nil {
		// FORK-ANCHOR: cc-fallback-malformed-usage-tolerant-nonstream（二开：非流式 usage 畸形不整条失败，剥离后重试，重试成功后 usage 仍由下方严格提取器从原始 body 提取）
		if stripped, ok := stripCCMalformedUsage(payload); ok {
			var retried apicompat.ChatCompletionsResponse
			if retryErr := json.Unmarshal(stripped, &retried); retryErr == nil {
				ccResp = retried
				err = nil
			}
		}
		if err != nil {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
			return nil, OpenAIUsage{}, fmt.Errorf("parse chat completions response: %w", err)
		}
	}
	// FORK-ANCHOR: cc-fallback-nonstream-response-shape-validation（二开：回退路径非流式 CC 响应形态校验，与 C→C 直转对齐）
	if shapeErr := validateRawChatCompletionsResponseShape(respBody); shapeErr != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, OpenAIUsage{}, fmt.Errorf("invalid chat completions response: %w", shapeErr)
	}
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveOpenAI(payload, "")
	}
	MarkOpenAIUpstreamSafetyEvent(c, resp.StatusCode, respBody, resp.Header.Get("x-request-id"))

	// FORK-ANCHOR: cc-fallback-nonstream-usage-strict（二开：回退路径非流式使用严格 usage 提取，空对象/字段未识别按缺失处理）
	// FORK-ANCHOR: cc-fallback-malformed-usage-bill-after-strip（二开：CC-23——剥离重试成功后仍按原始 body 提取，已识别 token 正常计费）
	usage, usageOK := extractRawChatCompletionsUsage(respBody)
	// FORK-ANCHOR: cc15-usage-zero-field-backfill（二开：严格提取成功时把值回填进客户端
	// 可见的 usage 对象，只填零字段，保留已解析出的 reasoning_tokens 等字段）
	if usageOK {
		if ccResp.Usage == nil {
			ccResp.Usage = &apicompat.ChatUsage{}
		}
		fillCCUsageZeroFields(ccResp.Usage, usage)
	} else {
		// FORK-ANCHOR: cc-fallback-nonstream-missing-usage-warn（二开：usage 缺失或无法识别时记 warn，仍按 0 计费）
		// FORK-ANCHOR: cc-fallback-nonstream-usage-clear-unrecognized（二开：严格提取失败时清掉结构体里的不可识别
		// usage，避免客户端看到 total_tokens 而计费为 0）
		ccResp.Usage = nil
		logCCFallbackMissingUsage(c, account, resp, "openai chat completions fallback: upstream response missing usage", resp.Header.Get("x-request-id"), upstreamModel)
	}
	return &ccResp, usage, nil
}

// fillCCUsageZeroFields 把严格提取出的 usage 回填到客户端可见的 CC usage 对象，
// 只填仍为 0 的字段：上游用 Anthropic 风格字段名（input_tokens/output_tokens）时
// apicompat.ChatUsage 解析不出值，客户端会看到全 0 而计费非 0。
//
// 已有值一律不覆盖，已解析出的 prompt_tokens_details（如 reasoning_tokens）保持原样。
// total_tokens 在任一来源值非 0 时按输入+输出补齐。
// FORK-ANCHOR: cc15-usage-zero-field-backfill（二开：回退路径客户端可见 usage 零字段回填）
func fillCCUsageZeroFields(target *apicompat.ChatUsage, usage OpenAIUsage) {
	if target == nil {
		return
	}
	if target.PromptTokens == 0 && usage.InputTokens > 0 {
		target.PromptTokens = usage.InputTokens
	}
	if target.CompletionTokens == 0 && usage.OutputTokens > 0 {
		target.CompletionTokens = usage.OutputTokens
	}
	if target.TotalTokens == 0 && (target.PromptTokens > 0 || target.CompletionTokens > 0) {
		target.TotalTokens = target.PromptTokens + target.CompletionTokens
	}
	if usage.CacheReadInputTokens <= 0 && usage.CacheCreationInputTokens <= 0 {
		return
	}
	if target.PromptTokensDetails == nil &&
		(usage.CacheReadInputTokens > 0 || usage.CacheCreationInputTokens > 0) {
		target.PromptTokensDetails = &apicompat.ChatTokenDetails{}
	}
	if target.PromptTokensDetails != nil {
		if target.PromptTokensDetails.CachedTokens == 0 && usage.CacheReadInputTokens > 0 {
			target.PromptTokensDetails.CachedTokens = usage.CacheReadInputTokens
		}
		if target.PromptTokensDetails.CacheCreationTokens == 0 && usage.CacheCreationInputTokens > 0 {
			target.PromptTokensDetails.CacheCreationTokens = usage.CacheCreationInputTokens
		}
	}
}

// stripCCMalformedUsage 从 CC 载荷中移除顶层 usage 字段，供 usage 畸形导致结构体
// 反序列化失败时重试：usage 是可选计费元数据，不应让正文解析失败。
// FORK-ANCHOR: cc-fallback-malformed-usage-strip（二开：剥离顶层 usage 以便重试解析）
func stripCCMalformedUsage(payload []byte) ([]byte, bool) {
	if len(payload) == 0 || !gjson.GetBytes(payload, "usage").Exists() {
		return nil, false
	}
	stripped, err := sjson.DeleteBytes(payload, "usage")
	if err != nil {
		return nil, false
	}
	return stripped, true
}

// logCCFallbackMissingUsage 记录 CC 回退路径在成功响应中未得到有效 usage 的告警
// 日志，计费仍按 0 处理。
// FORK-ANCHOR: cc-fallback-missing-usage-warn（二开：CC 回退路径缺有效 usage 记 warn）
func logCCFallbackMissingUsage(c *gin.Context, account *Account, resp *http.Response, message, requestID, upstreamModel string) {
	var logCtx context.Context
	if c != nil && c.Request != nil {
		logCtx = c.Request.Context()
	}
	upstreamEndpoint := GetActualOpenAIUpstreamEndpoint(c)
	if upstreamEndpoint == "" {
		upstreamEndpoint = "/v1/chat/completions"
	}
	accountID := int64(0)
	if account != nil {
		accountID = account.ID
	}
	xaiRequestID := ""
	if resp != nil && resp.Header != nil {
		xaiRequestID = resp.Header.Get("xai-request-id")
	}
	logger.FromContext(logCtx).Warn(message,
		zap.String("request_id", firstNonEmpty(requestID, xaiRequestID)),
		zap.String("upstream_model", upstreamModel),
		zap.String("upstream_endpoint", upstreamEndpoint),
		zap.Int64("account_id", accountID),
	)
}

// unwrapCCDataEnvelope 兼容部分 OpenAI 兼容上游（例如 Cline API）的非流式响应包装：
// FORK-ANCHOR: cline-cc-data-envelope
// {"success":true,"data":{"choices":[...],"usage":{...}}}。
// 仅当顶层缺少 choices 且 data.choices 存在时解包，标准响应原样返回。
// 用量提取（extractOpenAIUsageFromJSONBytes）已单独兼容 data.usage。
func unwrapCCDataEnvelope(body []byte) []byte {
	if gjson.GetBytes(body, "choices").Exists() {
		return body
	}
	inner := gjson.GetBytes(body, "data")
	if !inner.IsObject() || !inner.Get("choices").Exists() {
		return body
	}
	return []byte(inner.Raw)
}

// ccDataEnvelopePresent 判定响应体是否为 Cline 式信封（顶层无 choices、data 是对象且
// data.choices 存在）。与 unwrapCCDataEnvelope 共用同一判定条件：前者回答"要不要解包"，
// 这里回答"是不是信封形态"，供调用方决定改写后要不要重新包回去。
// FORK-ANCHOR: cc19-envelope-passthrough-observe（二开：信封形态判定，与解包条件同源）
func ccDataEnvelopePresent(body []byte) bool {
	if gjson.GetBytes(body, "choices").Exists() {
		return false
	}
	inner := gjson.GetBytes(body, "data")
	return inner.IsObject() && inner.Get("choices").Exists()
}

// writeOpenAIResponsesFallbackError 以 /v1/responses 回退路径的既有错误格式回写
// （裸 error 对象；不调用 MarkResponseCommitted，与原内联写法保持一致）。
func writeOpenAIResponsesFallbackError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}
