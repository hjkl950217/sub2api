import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountTestModal from '../AccountTestModal.vue'
// FORK: 模型指纹测试区块的真实示例数据从样本模块取，断言落在真实结构上，不自己造一份假的
import {
  FINGERPRINT_LOW_CONFIDENCE_SAMPLE,
  FINGERPRINT_PARTIAL_SAMPLE,
  FINGERPRINT_SAMPLE
} from '../fingerprintSample'

const { getAvailableModels, updateProbedProtocols, copyToClipboard, showSuccess, showError, runFingerprint } = vi.hoisted(() => ({
  getAvailableModels: vi.fn(),
  updateProbedProtocols: vi.fn(),
  copyToClipboard: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn(),
  runFingerprint: vi.fn()
}))

// FORK: 指纹检测走真实后端接口（adminAPI.accounts.runFingerprint）。这里换成可控的
// promise，好在「检测中」和「已完成」两个状态上做精确断言。
// FORK: 测试弹窗「更新支持协议」按钮依赖 app store 的提示能力；
// cachedPublicSettings 用来控制「模型检测」开关，测门控时把它设成 { fingerprint_enabled: false }。
const { publicSettings } = vi.hoisted(() => ({
  publicSettings: { value: undefined as { fingerprint_enabled?: boolean } | undefined }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess, showError, cachedPublicSettings: publicSettings.value })
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getAvailableModels,
      updateProbedProtocols,
      runFingerprint
    }
  }
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({
    copyToClipboard
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  const messages: Record<string, string> = {
    'admin.accounts.imagePromptDefault': 'Generate a cute orange cat astronaut sticker on a clean pastel background.',
    'admin.accounts.textPromptDefault': '我想使用你，你是什么模型呢？只回复我名字即可',
    'admin.accounts.toolTestPromptDefault': '请调用 echo 工具，参数 message 填「测试」。'
  }
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) => {
        if (key === 'admin.accounts.imageReceived' && params?.count) {
          return `received-${params.count}`
        }
        if (key === 'admin.accounts.imagePreviewAlt' && params?.index) {
          return `test-image-${params.index}`
        }
        return messages[key] || key
      }
    })
  }
})

function createStreamResponse(lines: string[]) {
  const encoder = new TextEncoder()
  const chunks = lines.map((line) => encoder.encode(line))
  let index = 0

  return {
    ok: true,
    body: {
      getReader: () => ({
        read: vi.fn().mockImplementation(async () => {
          if (index < chunks.length) {
            return { done: false, value: chunks[index++] }
          }
          return { done: true, value: undefined }
        })
      })
    }
  } as Response
}

function mountModal(account: Record<string, unknown> = {
  id: 42,
  name: 'Gemini Image Test',
  platform: 'gemini',
  type: 'apikey',
  status: 'active'
}) {
  return mount(AccountTestModal, {
    props: {
      show: false,
      account
    } as any,
    global: {
      stubs: {
        BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' },
        Select: { template: '<div class="select-stub"></div>' },
        TextArea: {
          props: ['modelValue'],
          emits: ['update:modelValue'],
          template: '<textarea class="textarea-stub" :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />'
        },
        Icon: true
      }
    }
  })
}

describe('AccountTestModal', () => {
  beforeEach(() => {
    getAvailableModels.mockResolvedValue([
      { id: 'gemini-2.0-flash', display_name: 'Gemini 2.0 Flash' },
      { id: 'gemini-2.5-flash-image', display_name: 'Gemini 2.5 Flash Image' },
      { id: 'gemini-3.1-flash-image', display_name: 'Gemini 3.1 Flash Image' }
    ])
    copyToClipboard.mockReset()
    Object.defineProperty(globalThis, 'localStorage', {
      value: {
        getItem: vi.fn((key: string) => (key === 'auth_token' ? 'test-token' : null)),
        setItem: vi.fn(),
        removeItem: vi.fn(),
        clear: vi.fn()
      },
      configurable: true
    })
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_start","model":"gemini-2.5-flash-image"}\n',
        'data: {"type":"image","image_url":"data:image/png;base64,QUJD","mime_type":"image/png"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('gemini 图片模型测试会携带提示词并渲染图片预览', async () => {
    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    const promptInput = wrapper.find('textarea.textarea-stub')
    expect(promptInput.exists()).toBe(true)
    await promptInput.setValue('draw a tiny orange cat astronaut')

    const buttons = wrapper.findAll('button')
    const startButton = buttons.find((button) => button.text().includes('admin.accounts.startTest'))
    expect(startButton).toBeTruthy()

    await startButton!.trigger('click')
    await flushPromises()
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toEqual({
      model_id: 'gemini-3.1-flash-image',
      prompt: 'draw a tiny orange cat astronaut',
      compress_request_body: true
    })

    const preview = wrapper.find('img[alt="test-image-1"]')
    expect(preview.exists()).toBe(true)
    expect(preview.attributes('src')).toBe('data:image/png;base64,QUJD')
  })

  // FORK-ANCHOR: test-modal-text-prompt-input (普通文本测试默认消息可编辑并随请求发送)
  it('普通文本测试默认使用可编辑的中文消息，并提交自定义内容', async () => {
    getAvailableModels.mockResolvedValue([
      { id: 'gemini-2.5-flash', display_name: 'Gemini 2.5 Flash' }
    ])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse(['data: {"type":"test_complete","success":true}\n'])
    ) as any

    const wrapper = mountModal({
      id: 51,
      name: 'Gemini Text Test',
      platform: 'gemini',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    const promptInput = wrapper.find('textarea.textarea-stub')
    expect((promptInput.element as HTMLTextAreaElement).value).toBe('我想使用你，你是什么模型呢？只回复我名字即可')
    await promptInput.setValue('请按自定义提示词回答')
    await (wrapper.vm as any).startTest()
    await flushPromises()

    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body).prompt).toBe('请按自定义提示词回答')
  })

  it('grok 账号测试默认选择 Grok 模型', async () => {
    getAvailableModels.mockResolvedValue([
      { id: 'grok-4.3', display_name: 'Grok 4.3' },
      { id: 'grok-build-0.1', display_name: 'Grok Build 0.1' }
    ])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_start","model":"grok-4.3"}\n',
        'data: {"type":"content","text":"ok"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 13,
      name: 'Grok Account',
      platform: 'grok',
      type: 'oauth',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    const buttons = wrapper.findAll('button')
    const startButton = buttons.find((button) => button.text().includes('admin.accounts.startTest'))
    expect(startButton).toBeTruthy()

    await startButton!.trigger('click')
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toEqual({
      model_id: 'grok-4.3',
      prompt: '我想使用你，你是什么模型呢？只回复我名字即可',
      mode: 'text'
    })
  })

  // FORK-ANCHOR: test-test-modal-sync-protocols (二开：测试弹窗「更新支持协议」按钮)
  it('国产供应商与 openai API Key 显示「更新支持协议」按钮，其他平台不显示', async () => {
    const cnWrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    expect(cnWrapper.find('[data-testid="sync-protocols-button"]').exists()).toBe(true)

    const openaiWrapper = mountModal({
      id: 8,
      name: 'OpenAI',
      platform: 'openai',
      type: 'apikey',
      status: 'active'
    })
    expect(openaiWrapper.find('[data-testid="sync-protocols-button"]').exists()).toBe(true)

    const grokWrapper = mountModal({
      id: 9,
      name: 'Grok',
      platform: 'grok',
      type: 'oauth',
      status: 'active'
    })
    expect(grokWrapper.find('[data-testid="sync-protocols-button"]').exists()).toBe(false)
  })

  it('点击「更新支持协议」只提交本轮通过结果，不重复测试且不关闭弹窗', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"text":"anthropic-failed"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true,"text":"responses-ok"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()
    await wrapper.get('[data-testid="sync-protocols-button"]').trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).toHaveBeenCalledWith(7, ['chat_completions', 'responses'], null)
    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, testRequest] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(testRequest.body)).not.toHaveProperty('sync_protocols')
    expect(wrapper.emitted('close')).toBeUndefined()
    expect(showSuccess).toHaveBeenCalledWith('admin.accounts.syncProtocolsSuccess')
    expect(wrapper.emitted('protocols-updated')).toHaveLength(1)
    // FORK-ANCHOR: test-modal-protocol-content-assert (二开：各协议返回的正文按 [协议] 前缀分行显示)
    expect(wrapper.text()).toContain('[chat]chat-ok')
    expect(wrapper.text()).toContain('[anthropic]anthropic-failed')
    expect(wrapper.text()).toContain('[responses]responses-ok')
  })

  // FORK-ANCHOR: test-test-modal-openai-sync-two-protocols (二开：openai 只有两个协议，两条结果即可启用同步按钮)
  it('openai API Key 账号两条协议结果即可启用并提交「更新支持协议」', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":false,"text":"responses-404"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 8,
      name: 'OpenAI',
      platform: 'openai',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'gpt-5.4'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(wrapper.find('[data-testid="protocol-result-chat_completions"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="protocol-result-responses"]').exists()).toBe(true)

    const button = wrapper.get('[data-testid="sync-protocols-button"]')
    expect(button.attributes('disabled')).toBeUndefined()
    // 二开：有失败协议时计数只算通过的，不能显示 2/2
    expect(wrapper.get('[data-testid="sync-protocols-count"]').text()).toBe('1/2')
    await button.trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).toHaveBeenCalledWith(8, ['chat_completions'], null)
  })

  // FORK-ANCHOR: test-test-modal-tool-call-toggle (二开：带工具调用开关切换默认消息并随请求发送)
  it('打开工具调用开关时切换默认测试消息并随请求发送 with_tools', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 9,
      name: 'OpenAI',
      platform: 'openai',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect((wrapper.vm as any).testPrompt).toBe('我想使用你，你是什么模型呢？只回复我名字即可')
    await wrapper.get('[data-testid="tool-test-toggle"]').setValue(true)
    await flushPromises()
    expect((wrapper.vm as any).testPrompt).toBe('请调用 echo 工具，参数 message 填「测试」。')

    ;(wrapper.vm as any).selectedModelId = 'gpt-5.4'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    const [, testRequest] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(testRequest.body)).toMatchObject({
      with_tools: true,
      prompt: '请调用 echo 工具，参数 message 填「测试」。'
    })
  })

  it('三个协议都没通过时不更新账号，并提示配置未改动', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":false}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":false}\n',
        'data: {"type":"test_complete"}\n'
      ])
    ) as any
    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()
    await wrapper.get('[data-testid="sync-protocols-button"]').trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).not.toHaveBeenCalled()
    expect(showError).toHaveBeenCalledWith('admin.accounts.syncProtocolsNonePassed')
    expect(wrapper.emitted('protocols-updated')).toBeUndefined()
  })

  // FORK-ANCHOR: test-modal-protocol-error-keep-running-spec (二开：逐协议 error 事件不能提前把整个测试标成失败)
  it('逐协议 error 事件不翻全局状态，未收到 test_complete 前按钮保持「测试中」', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_probe","protocol":"chat_completions"}\n',
        'data: {"type":"error","error":"404 not found","protocol":"chat_completions"}\n',
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":false,"error":"404 not found"}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    const footerButton = wrapper
      .findAll('button')
      .find((button) => /admin\.accounts\.(testing|retry|startTest)/.test(button.text()))
    expect(footerButton?.text()).toContain('admin.accounts.testing')
  })

  // FORK-ANCHOR: test-modal-protocol-error-spec (二开：失败协议把完整报错显示出来)
  it('失败的协议显示后端给的完整报错，通过的不显示', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"401 invalid api key"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":false,"error":"404 page not found"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    // 失败协议各自带一条完整报错
    const anthropicError = wrapper.get('[data-testid="protocol-error-anthropic"]')
    expect(anthropicError.text()).toContain('invalid api key')
    expect(wrapper.get('[data-testid="protocol-error-responses"]').text()).toContain('404 page not found')
    // 通过的不显示报错块
    expect(wrapper.find('[data-testid="protocol-error-chat_completions"]').exists()).toBe(false)

    // 输出框里也带上失败原因，复制日志时能一起带走（本 spec 的 i18n 未翻译，返回原始 key）
    expect(wrapper.text()).toContain('admin.accounts.protocolProbeErrorLabel')
    expect(wrapper.text()).toContain('[anthropic] admin.accounts.protocolProbeErrorLabel401 invalid api key')
  })

  // FORK-ANCHOR: test-modal-protocol-error-fold-spec (二开：长报错默认折叠 3 行，可展开收起)
  it('失败的协议报错超过 3 行时折叠，可展开收起', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        `data: ${JSON.stringify({ type: 'protocol_result', protocol: 'anthropic', protocol_ok: false, error: 'x'.repeat(200) })}\n`,
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 9,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    const errorBlock = wrapper.get('[data-testid="protocol-error-anthropic"]')
    expect(errorBlock.classes()).toContain('line-clamp-3')

    await wrapper.get('[data-testid="protocol-error-toggle-anthropic"]').trigger('click')
    expect(errorBlock.classes()).not.toContain('line-clamp-3')
    // 展开后按钮仍在，否则收不回去
    expect(wrapper.find('[data-testid="protocol-error-toggle-anthropic"]').exists()).toBe(true)

    await wrapper.get('[data-testid="protocol-error-toggle-anthropic"]').trigger('click')
    expect(errorBlock.classes()).toContain('line-clamp-3')
  })

  it('短报错不显示展开按钮', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"401 invalid api key"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 10,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(wrapper.find('[data-testid="protocol-error-anthropic"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="protocol-error-toggle-anthropic"]').exists()).toBe(false)
  })

  // 长空 2026-10-16 定：协议卡片按 chat → responses → anthropic 展示。
  // FORK-ANCHOR: test-modal-network-ping-order-spec (二开：协议卡片末尾追加 ping 延迟)
  it('协议卡片按 chat、responses、anthropic、ping 的顺序排列', async () => {
    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(
      wrapper.findAll('[data-testid^="protocol-result-"]').map((node) => node.attributes('data-testid'))
    ).toEqual([
      'protocol-result-chat_completions',
      'protocol-result-responses',
      'protocol-result-anthropic',
      'protocol-result-ping'
    ])
  })

  // FORK-ANCHOR: test-modal-network-ping-spec (二开：ping 结果显示毫秒，且不计入协议数)
  it('ping 延迟显示毫秒，且不计入「更新支持协议」的协议数', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true,"text":"resp-ok"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"401 invalid api key"}\n',
        'data: {"type":"protocol_result","protocol":"ping","protocol_ok":true,"total_ms":64}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(wrapper.get('[data-testid="protocol-result-ping"]').classes()).toContain('bg-green-50')
    expect(wrapper.get('[data-testid="protocol-timing-ping"]').text()).toBe('64ms')
    // ping 通过也不算协议通过：chat + responses 两个 / 3 个协议
    expect(wrapper.get('[data-testid="sync-protocols-count"]').text()).toBe('2/3')
  })

  // FORK-ANCHOR: test-modal-protocol-placeholder-spec (二开：打开弹窗就显示灰色协议占位)
  it('打开弹窗就显示“协议测试结果”，三个协议都是灰色未测试，测完才变色', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"401 invalid api key"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true,"text":"resp-ok"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    // 还没点测试：面板已在，三个协议卡片都在，且都是灰色未测试
    expect(wrapper.find('[data-testid="protocol-results"]').exists()).toBe(true)
    for (const protocol of ['chat_completions', 'anthropic', 'responses']) {
      const card = wrapper.get(`[data-testid="protocol-result-${protocol}"]`)
      expect(card.classes()).toContain('bg-gray-50')
      // 未测试时不显示失败报错块
      expect(wrapper.find(`[data-testid="protocol-error-${protocol}"]`).exists()).toBe(false)
    }

    // 还没测完，同步按钮必须禁用（占位卡片不等于结果）
    expect(
      wrapper.get('[data-testid="sync-protocols-button"]').attributes('disabled')
    ).toBeDefined()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    // 测完：通过变绿、失败变红，且失败那张显示报错
    expect(wrapper.get('[data-testid="protocol-result-chat_completions"]').classes()).toContain('bg-green-50')
    expect(wrapper.get('[data-testid="protocol-result-responses"]').classes()).toContain('bg-green-50')
    expect(wrapper.get('[data-testid="protocol-result-anthropic"]').classes()).toContain('bg-red-50')
    expect(wrapper.get('[data-testid="protocol-error-anthropic"]').text()).toContain('401 invalid api key')

    // 出齐结论后同步按钮才可用
    expect(
      wrapper.get('[data-testid="sync-protocols-button"]').attributes('disabled')
    ).toBeUndefined()
  })

  // FORK-ANCHOR: test-test-modal-sync-protocols-early (二开：有协议出结论即可同步，不等全部测完)
  it('只要有一个协议出结论，同步按钮就可点击并显示已结论数量', async () => {
    const encoder = new TextEncoder()
    let release!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    let step = 0
    global.fetch = vi.fn().mockResolvedValue({
      ok: true,
      body: {
        getReader: () => ({
          read: async () => {
            if (step === 0) {
              step++
              return {
                done: false,
                value: encoder.encode(
                  'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n'
                )
              }
            }
            await gate
            if (step === 1) {
              step++
              return {
                done: false,
                value: encoder.encode(
                  'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":true,"text":"anthropic-ok"}\n'
                )
              }
            }
            if (step === 2) {
              step++
              return { done: false, value: encoder.encode('data: {"type":"test_complete","success":true}\n') }
            }
            return { done: true, value: undefined }
          }
        })
      }
    }) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    const running = (wrapper.vm as any).startTest()
    await flushPromises()

    // 第一条协议已出结论，后面还在测：按钮已可点，且显示 1/3
    const button = wrapper.get('[data-testid="sync-protocols-button"]')
    expect(button.attributes('disabled')).toBeUndefined()
    expect(wrapper.get('[data-testid="sync-protocols-count"]').text()).toBe('1/3')

    release()
    await running
    await flushPromises()
  })

  it('openai API Key 只铺 chat 与 responses 两张灰色占位', async () => {
    const wrapper = mountModal({
      id: 8,
      name: 'OpenAI',
      platform: 'openai',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.find('[data-testid="protocol-result-chat_completions"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="protocol-result-responses"]').exists()).toBe(true)
    // openai 没有 anthropic 协议，不该铺这张
    expect(wrapper.find('[data-testid="protocol-result-anthropic"]').exists()).toBe(false)
  })

  // FORK-ANCHOR: test-modal-protocol-probing-spec (二开：探测中的卡片整套 amber（边框+背景+状态值「测试中」），结果回来才定色)
  it('探测开始时对应协议卡片显示「测试中」，结果回来变结论色', async () => {
    // 流里最后一个 protocol_result 一直不发：模拟探测还在进行
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_probe","protocol":"chat_completions"}\n',
        'data: {"type":"protocol_probe","protocol":"anthropic"}\n',
        'data: {"type":"protocol_probe","protocol":"responses"}\n',
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok"}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 7,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    // 已出结论的卡片不是测试中；没回结果的卡片整套 amber，状态值是「测试中」
    expect(wrapper.get('[data-testid="protocol-result-chat_completions"]').classes()).toContain('bg-green-50')
    for (const protocol of ['anthropic', 'responses']) {
      const card = wrapper.get(`[data-testid="protocol-result-${protocol}"]`)
      expect(card.classes()).toContain('bg-amber-50')
      expect(card.classes()).toContain('border-amber-200')
      expect(card.text()).toContain('admin.accounts.testing')
    }
  })

  it('不跑协议矩阵的平台不显示协议测试结果面板', async () => {
    const wrapper = mountModal({
      id: 9,
      name: 'Grok',
      platform: 'grok',
      type: 'oauth',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.find('[data-testid="protocol-results"]').exists()).toBe(false)
  })

  it('OpenAI Compact 探测会携带 compact 测试模式', async () => {
    getAvailableModels.mockResolvedValue([
      { id: 'gpt-5.4', display_name: 'GPT-5.4' }
    ])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 42,
      name: 'OpenAI OAuth',
      platform: 'openai',
      type: 'oauth',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'gpt-5.4'
    ;(wrapper.vm as any).testMode = 'compact'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toMatchObject({
      model_id: 'gpt-5.4',
      prompt: '',
      mode: 'compact'
    })
    // OAuth 账号没有「压缩请求体」选项，也不会带这个字段。
    expect(wrapper.find('[data-testid="account-test-compress-request-body"]').exists()).toBe(false)
    expect(JSON.parse(request.body)).not.toHaveProperty('compress_request_body')
  })

  describe('压缩请求体测试', () => {
    const apiKeyAccount = {
      id: 7,
      name: 'Example relay',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    }

    async function runCompressedTest(lines: string[]) {
      getAvailableModels.mockResolvedValue([{ id: 'deepseek-v4.1-flash', display_name: 'DeepSeek V4.1 Flash' }])
      global.fetch = vi.fn().mockResolvedValue(createStreamResponse(lines)) as any
      const wrapper = mountModal(apiKeyAccount)
      await wrapper.setProps({ show: true })
      await flushPromises()
      await wrapper.find('[data-testid="account-test-compress-request-body"]').setValue(true)
      await (wrapper.vm as any).startTest()
      await flushPromises()
      return wrapper
    }

    it('部分协议失败仍按成功协议回写压缩结论', async () => {
      // anthropic 端点不存在会红叉，但 chat/responses 是在压缩状态下跑通的，
      // 说明上游能接收 zstd，「更新协议」应当把压缩结论写回。
      const wrapper = await runCompressedTest([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"provider has no native Anthropic endpoint"}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"test_complete","success":true,"request_compression":{"account_enabled":false,"attempts":[{"host":"relay.example","raw_bytes":812,"wire_bytes":640}]}}\n'
      ])

      expect((wrapper.vm as any).requestZstdOk).toBe(true)
      expect(wrapper.text()).toContain('admin.accounts.requestZstd.supported')
    })

    it('勾选后请求带 compress_request_body，通过时提示可以打开开关', async () => {
      const wrapper = await runCompressedTest([
        'data: {"type":"test_start","model":"deepseek-v4.1-flash"}\n',
        'data: {"type":"test_complete","success":true,"request_compression":{"account_enabled":false,"attempts":[{"host":"relay.example","raw_bytes":812,"wire_bytes":640}]}}\n'
      ])

      const [, request] = (global.fetch as any).mock.calls[0]
      expect(JSON.parse(request.body)).toMatchObject({ compress_request_body: true })
      const text = wrapper.text()
      expect(text).toContain('admin.accounts.requestZstd.testSending')
      expect(text).toContain('admin.accounts.requestZstd.attempt')
      expect(text).toContain('admin.accounts.requestZstd.supported')
      expect(text).not.toContain('admin.accounts.requestZstd.failed')
    })

    it('压缩后失败、且账号已打开开关时提示去关掉', async () => {
      const wrapper = await runCompressedTest([
        'data: {"type":"error","error":"API returned 400: invalid character","request_compression":{"account_enabled":true,"attempts":[{"host":"api.example.com","raw_bytes":812,"wire_bytes":640}]}}\n'
      ])

      const text = wrapper.text()
      expect(text).toContain('admin.accounts.requestZstd.failedEnabled')
      expect(text).not.toContain('admin.accounts.requestZstd.supported')
    })

    it('一个请求体都没压到时提示无法判断', async () => {
      const wrapper = await runCompressedTest([
        'data: {"type":"test_complete","success":true,"request_compression":{"account_enabled":false,"attempts":[]}}\n'
      ])

      const text = wrapper.text()
      expect(text).toContain('admin.accounts.requestZstd.noAttempt')
      expect(text).not.toContain('admin.accounts.requestZstd.supported')
    })

    it('不勾选时显式测试原始请求体', async () => {
      getAvailableModels.mockResolvedValue([{ id: 'deepseek-v4.1-flash', display_name: 'DeepSeek V4.1 Flash' }])
      global.fetch = vi.fn().mockResolvedValue(
        createStreamResponse(['data: {"type":"test_complete","success":true}\n'])
      ) as any
      const wrapper = mountModal(apiKeyAccount)
      await wrapper.setProps({ show: true })
      await flushPromises()
      const checkbox = wrapper.get('[data-testid="account-test-compress-request-body"]')
      expect(checkbox.exists()).toBe(true)
      // 默认勾选，取消后应显式发送 false
      expect((checkbox.element as HTMLInputElement).checked).toBe(true)
      await checkbox.setValue(false)
      await (wrapper.vm as any).startTest()
      await flushPromises()

      const [, request] = (global.fetch as any).mock.calls[0]
      expect(JSON.parse(request.body)).toHaveProperty('compress_request_body', false)
    })

    // FORK-ANCHOR: test-modal-request-zstd-clear-on-unchecked-spec (二开：没跑压缩测试就不回写旧结论)
    it('本轮没勾选压缩测试时清掉上一轮的结论', async () => {
      getAvailableModels.mockResolvedValue([{ id: 'deepseek-v4.1-flash', display_name: 'DeepSeek V4.1 Flash' }])
      global.fetch = vi.fn().mockResolvedValue(
        createStreamResponse(['data: {"type":"test_complete","success":true}\n'])
      ) as any
      const wrapper = mountModal(apiKeyAccount)
      await wrapper.setProps({ show: true })
      await flushPromises()
      ;(wrapper.vm as any).requestZstdOk = true
      await wrapper.get('[data-testid="account-test-compress-request-body"]').setValue(false)
      await (wrapper.vm as any).startTest()
      await flushPromises()

      expect((wrapper.vm as any).requestZstdOk).toBeNull()
    })
  })
})

// FORK-ANCHOR: test-test-modal-protocol-timing (二开：单账号测试也要显示「首字/完整」耗时，
// 与批量测试同口径。后端协议矩阵早就把 first_byte_ms/total_ms 随 protocol_result 回传，
// 单账号这条链路此前只是没渲染。)
describe('AccountTestModal 协议耗时显示', () => {
  it('在协议卡片与输出行上显示首字/完整耗时', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok","first_byte_ms":120,"total_ms":1234}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"boom","first_byte_ms":90,"total_ms":2500}\n',
        'data: {"type":"protocol_result","protocol":"responses","protocol_ok":true,"text":"responses-ok"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 11,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    // 卡片上：首字/完整
    expect(wrapper.get('[data-testid="protocol-timing-chat_completions"]').text()).toBe('0.1s/1.2s')
    expect(wrapper.get('[data-testid="protocol-timing-anthropic"]').text()).toBe('0.1s/2.5s')
    // 没有耗时字段的协议不显示空标签
    expect(wrapper.find('[data-testid="protocol-timing-responses"]').exists()).toBe(false)
    // 输出行：耗时紧跟协议名之后，再空一格接正文（[chat]0.1s/1.2s chat-ok）
    expect(wrapper.text()).toContain('[chat]0.1s/1.2s chat-ok')
    // 没有耗时的协议，正文行仍是 [协议名]正文，不多空格
    expect(wrapper.text()).toContain('[responses]responses-ok')
  })
})

// FORK-ANCHOR: test-test-modal-protocol-endpoint (二开：三协议地址可能不同，
// 结果行要显示这条结论实际探测的 host，ping 行显示它测的地址。)
describe('AccountTestModal 协议端点显示', () => {
  it('在结果行显示实际探测的 host', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","protocol":"chat_completions","protocol_ok":true,"text":"chat-ok","endpoint":"https://chat.example.com/v1"}\n',
        'data: {"type":"protocol_result","protocol":"anthropic","protocol_ok":false,"error":"boom","endpoint":"https://anthropic.example.com"}\n',
        'data: {"type":"protocol_result","protocol":"ping","protocol_ok":true,"total_ms":64,"endpoint":"https://chat.example.com/v1"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 12,
      name: 'DeepSeek',
      platform: 'deepseek',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'deepseek-chat'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(wrapper.get('[data-testid="protocol-endpoint-chat_completions"]').text()).toBe('chat.example.com')
    expect(wrapper.get('[data-testid="protocol-endpoint-anthropic"]').text()).toBe('anthropic.example.com')
    expect(wrapper.get('[data-testid="protocol-endpoint-ping"]').text()).toBe('chat.example.com')
    expect(wrapper.get('[data-testid="protocol-endpoint-chat_completions"]').attributes('title')).toBe('https://chat.example.com/v1')
    // 没带 endpoint 的协议不显示空标签
    expect(wrapper.find('[data-testid="protocol-endpoint-responses"]').exists()).toBe(false)
  })
})

// FORK-ANCHOR: test-test-modal-fingerprint (二开：模型指纹测试区块)
// 核心约定：默认不跑、不随「开始测试」触发或清除、必须单独点「开始检测」。
describe('AccountTestModal 模型指纹测试', () => {
  beforeEach(() => {
    getAvailableModels.mockResolvedValue([{ id: 'claude-opus-5-5', display_name: 'Claude Opus 5.5' }])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse(['data: {"type":"test_complete","success":true}\n'])
    ) as any
    Object.defineProperty(globalThis, 'localStorage', {
      value: {
        getItem: vi.fn((key: string) => (key === 'auth_token' ? 'test-token' : null)),
        setItem: vi.fn(),
        removeItem: vi.fn(),
        clear: vi.fn()
      },
      configurable: true
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  const open = async () => {
    const wrapper = mountModal({
      id: 3285,
      name: '云枢',
      platform: 'anthropic',
      type: 'apikey',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()
    return wrapper
  }

  it('走真实后端接口，请求带上当前账号', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_SAMPLE)
    const wrapper = await open()

    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(runFingerprint).toHaveBeenCalledTimes(1)
    expect(runFingerprint.mock.calls[0][0]).toBe(3285)
    // 单账号允许自动补测；批量不走这条路径。
    expect(runFingerprint.mock.calls[0][3]).toBe(true)
  })

  it('后台「模型检测」开关关掉时，整个指纹区块不渲染', async () => {
    publicSettings.value = { fingerprint_enabled: false }
    try {
      const wrapper = await open()

      expect(wrapper.find('[data-testid="fingerprint-section"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="fingerprint-run-button"]').exists()).toBe(false)
      expect(runFingerprint).not.toHaveBeenCalled()
    } finally {
      // 还原成「设置未加载」，后面的用例仍然按开关默认开启（opt-out）跑
      publicSettings.value = undefined
    }
  })

  it('默认不跑：行是「未检测」，没有结论框', async () => {
    const wrapper = await open()

    expect(wrapper.find('[data-testid="fingerprint-section"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="fingerprint-status"]').text()).toBe('admin.accounts.fingerprint.idle')
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(false)
    expect(runFingerprint).not.toHaveBeenCalled()
  })

  it('点「开始检测」先进入检测中，结果回来后渲染结论', async () => {
    let resolveRun!: (value: typeof FINGERPRINT_SAMPLE) => void
    runFingerprint.mockImplementationOnce(
      () => new Promise((resolve) => { resolveRun = resolve })
    )
    const wrapper = await open()

    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(runFingerprint).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="fingerprint-status"]').text()).toBe('admin.accounts.fingerprint.running')
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(false)

    resolveRun(FINGERPRINT_SAMPLE)
    await flushPromises()

    expect(wrapper.get('[data-testid="fingerprint-status"]').text()).toBe('admin.accounts.fingerprint.done')
    expect(wrapper.get('[data-testid="fingerprint-prediction"]').text()).toBe('mimo-v2.5')
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(true)
  })

  // 回归：client.ts 的响应拦截器 reject 的是 {status, code, message} 普通对象，不是
  // Error 实例。早先这里只判断 instanceof Error，导致后端给的中文原因被「发生未知错误」盖掉。
  it('后端返回的可读失败原因直接显示，不被兜底文案盖掉', async () => {
    runFingerprint.mockRejectedValueOnce({
      status: 400,
      code: 400,
      message: '该账号没有配置 base_url，无法检测'
    })
    const wrapper = await open()

    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="fingerprint-error"]').text()).toBe('该账号没有配置 base_url，无法检测')
  })

  it('连 message 都拿不到时才回落到兜底文案', async () => {
    runFingerprint.mockRejectedValueOnce({})
    const wrapper = await open()

    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="fingerprint-error"]').text()).toBe('common.unknownError')
  })

  it('候选默认只显示 5 个，展开后是参考库全部 59 个', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_SAMPLE)
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.findAll('[data-testid^="fingerprint-candidate-"]')).toHaveLength(5)

    await wrapper.get('[data-testid="fingerprint-toggle-all"]').trigger('click')

    expect(wrapper.findAll('[data-testid^="fingerprint-candidate-"]')).toHaveLength(
      FINGERPRINT_SAMPLE.analysis.results.length
    )
    expect(FINGERPRINT_SAMPLE.analysis.results.length).toBe(59)
  })

  // 回归：有效回答不足 3 条时 fpd 返回 partial 排名，probability 全是 null。
  // 后端以前把它落成 0，前端显示成 0.0%，看起来像「一个都不像」。
  it('部分样本排名没有置信度：显示无置信度，不显示 0.0%，概率条按排名分归一化', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_PARTIAL_SAMPLE)
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    const conclusion = wrapper.get('[data-testid="fingerprint-conclusion"]')
    expect(conclusion.text()).toContain('admin.accounts.fingerprint.confidenceUnavailable')
    expect(conclusion.text()).not.toContain('0.0%')
    expect(conclusion.text()).toContain('admin.accounts.fingerprint.confidenceVeryLow')
    expect(wrapper.get('[data-testid="fingerprint-prediction"]').text()).toBe('mimo-v2.5')

    const first = wrapper.get('[data-testid="fingerprint-candidate-mimo-v2.5"]')
    expect(first.text()).toContain('—')
    expect((first.get('span.block').element as HTMLElement).style.width).toBe('100%')
  })

  it('2/3 有效样本标低置信度，1/3 标置信度很弱', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_LOW_CONFIDENCE_SAMPLE)
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    const text = wrapper.get('[data-testid="fingerprint-conclusion"]').text()
    expect(text).toContain('admin.accounts.fingerprint.confidenceLow')
    expect(text).not.toContain('admin.accounts.fingerprint.confidenceVeryLow')
  })

  it('自动补测时进度显示「重试中」', async () => {
    runFingerprint.mockImplementationOnce(
      (_id: number, _model: string | undefined, onProgress?: (done: number, total: number, attempt: number) => void) => {
        onProgress?.(0, 3, 2)
        return new Promise(() => {})
      }
    )
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="fingerprint-status"]').text()).toBe(
      'admin.accounts.fingerprint.retryingWithProgress'
    )
  })

  it('点「开始测试」不触发指纹检测，也不清掉已有结论', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_SAMPLE)
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(true)

    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(runFingerprint).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(true)
  })

  it('关掉再打开弹窗，指纹退回未检测', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_SAMPLE)
    const wrapper = await open()
    await wrapper.get('[data-testid="fingerprint-run-button"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(true)

    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.find('[data-testid="fingerprint-conclusion"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="fingerprint-status"]').text()).toBe('admin.accounts.fingerprint.idle')
  })
})
