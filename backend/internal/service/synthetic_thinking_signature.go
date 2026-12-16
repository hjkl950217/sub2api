package service

// FORK-ANCHOR: synthetic-thinking-signature-shared（二开：合成 thinking 签名的共享常量）
//
// 国产上游（kimi/zhipu/deepseek/minimax、聚合中转、第三方 Responses 兼容端点）
// 不实现 Anthropic 的 thinking 签名机制，返回的 thinking 块 signature 为空串。
// 严格校验签名的客户端（如 dsh 的 pi-ai anthropic-messages 适配器，
// allowEmptySignature 默认 false）回放历史时会把空签名 thinking 块改标成 text 块，
// 模型看到自己上一轮的推理出现在正文里就会继续模仿，形成思考块泄露。
//
// 网关在多条「出站 anthropic」路径上给空签名 thinking 块补一个带标记前缀的合成
// 签名（只补空、不覆盖真签名）。本常量是这些路径共用的合成值与请求侧剔除标记：
//   - 响应侧注入：openai_gateway_messages_anthropic_native.go（原生直通）、
//     apicompat 的 CC 直桥与 Responses 桥（各出站转换点）。
//   - 请求侧剔除：把带此前缀的签名视为无效（等同空签名），防止合成值随历史
//     回放到校验签名的上游（真 Anthropic）被 400/500。
//
// 值一旦发布不要改：客户端历史里可能已存有旧值，改值会让剔除逻辑漏掉旧块。
const syntheticThinkingSignature = "sub2api-native-thought-v1"
