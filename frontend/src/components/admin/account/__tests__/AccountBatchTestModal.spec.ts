import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountBatchTestModal from '../AccountBatchTestModal.vue'
// FORK: 批量指纹检测的断言用真实示例数据
import {
  FINGERPRINT_LOW_CONFIDENCE_SAMPLE,
  FINGERPRINT_PARTIAL_SAMPLE,
  FINGERPRINT_SAMPLE
} from '../fingerprintSample'

const { getBatchTestPlan, updateProbedProtocols, setSchedulable, showSuccess, showError, runFingerprint } = vi.hoisted(() => ({
  getBatchTestPlan: vi.fn(),
  updateProbedProtocols: vi.fn(),
  setSchedulable: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn(),
  runFingerprint: vi.fn()
}))

// FORK: 指纹检测走真实后端接口（adminAPI.accounts.runFingerprint），这里换成可控的 promise，
// 好在「检测中」和「已完成」两个状态上做精确断言。
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess, showError })
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getBatchTestPlan,
      updateProbedProtocols,
      setSchedulable,
      runFingerprint
    }
  }
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  const messages: Record<string, string> = {
    'admin.accounts.textPromptDefault': 'hi',
    'admin.accounts.batchTest.selectedSummary': 'selected-{count}-{eligible}',
    'admin.accounts.batchTest.commonModels': 'common-{count}',
    'admin.accounts.batchTest.passed': 'passed',
    'admin.accounts.batchTest.failed': 'failed',
    'admin.accounts.batchTest.pending': 'pending',
    'admin.accounts.batchTest.testing': 'testing',
    // FORK-ANCHOR: batch-test-spec-i18n (二开：逐协议行的状态与失败原因文案)
    'admin.accounts.protocolProbePassed': 'passed-protocol',
    'admin.accounts.protocolProbeFailed': 'failed-protocol',
    'admin.accounts.protocolProbeErrorLabel': 'reason:',
    // FORK: 平台显示名——分组头不许出现 ag_hub 这种代码标识
    'admin.accounts.platforms.ag_hub': '聚合中转'
  }
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) => {
        let value = messages[key] ?? key
        if (params) {
          Object.entries(params).forEach(([name, replacement]) => {
            value = value.replace(`{${name}}`, String(replacement))
          })
        }
        return value
      }
    })
  }
})

// holdOpen=true 时流读完后不结束，用来模拟"还有账号在测"的状态。
function createStreamResponse(lines: string[], holdOpen = false) {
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
          if (holdOpen) {
            return new Promise(() => {})
          }
          return { done: true, value: undefined }
        })
      })
    }
  } as Response
}

// FORK: 二开「批量测试」候选数据
function planFixture() {
  return {
    groups: [
      {
        platform: 'openai',
        account_ids: [1, 2],
        common_models: ['gpt-4o'],
        accounts: [
          {
            id: 1,
            name: 'Lanln公益站',
            models: ['gpt-4o', 'gpt-4.1'],
            eligible: true,
            schedulable: true,
            protocols: ['chat_completions', 'responses', 'ping']
          },
          {
            id: 2,
            name: 'oai2api公益站',
            models: ['gpt-4o'],
            eligible: true,
            schedulable: false,
            protocols: ['chat_completions', 'responses', 'ping']
          }
        ]
      },
      {
        platform: 'grok',
        account_ids: [3],
        common_models: [],
        accounts: [
          {
            id: 3,
            name: 'Grok账号',
            models: ['grok-4'],
            eligible: false,
            reason: '该平台不支持协议探测',
            schedulable: false
          }
        ]
      }
    ],
    skipped_count: 1
  }
}

function mountModal(props: { show: boolean; accountIds: number[] }) {
  return mount(AccountBatchTestModal, {
    props: props as any,
    global: {
      stubs: {
        BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' },
        Select: { template: '<div class="select-stub"></div>' },
        TextArea: {
          props: ['modelValue'],
          emits: ['update:modelValue'],
          template: '<textarea class="textarea-stub" :value="modelValue" />'
        },
        Icon: true
      }
    }
  })
}

describe('AccountBatchTestModal', () => {
  beforeEach(() => {
    getBatchTestPlan.mockResolvedValue(planFixture())
    updateProbedProtocols.mockResolvedValue(undefined)
    setSchedulable.mockResolvedValue({ schedulable: false })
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

  it('打开时拉取候选，按平台分组显示共有模型并标出不可测账号', async () => {
    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(getBatchTestPlan).toHaveBeenCalledWith([1, 2, 3])
    expect(wrapper.text()).toContain('selected-3-2')
    expect(wrapper.text()).toContain('common-1')
    expect(wrapper.get('[data-testid="batch-row-1"]').text()).toContain('Lanln公益站')
    expect(wrapper.get('[data-testid="batch-row-3"]').text()).toContain('该平台不支持协议探测')
  })

  it('批量测试按 account_id 分发事件：提交每账号一组参数，逐行更新协议结果与状态', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":false}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n',
        'data: {"type":"protocol_result","account_id":2,"protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"batch_test_complete","account_id":2,"error":"boom"}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body).targets).toEqual([
      { account_id: 1, model_id: 'gpt-4o', prompt: 'hi', compress_request_body: true },
      { account_id: 2, model_id: 'gpt-4o', prompt: 'hi', compress_request_body: true }
    ])

    expect(wrapper.get('[data-testid="batch-row-1"]').text()).toContain('passed')
    expect(wrapper.get('[data-testid="batch-row-2"]').text()).toContain('boom')
  })

  it('更新支持协议时按账号分别写回各自测通的协议', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n',
        'data: {"type":"protocol_result","account_id":2,"protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"protocol_result","account_id":2,"protocol":"responses","protocol_ok":true}\n',
        'data: {"type":"batch_test_complete","account_id":2,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    // 按钮常显，没有可写回的行时禁用
    expect(wrapper.get('[data-testid="batch-update-protocols-button"]').attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    await wrapper.get('[data-testid="batch-update-protocols-button"]').trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).toHaveBeenCalledWith(1, ['chat_completions'], null)
    expect(updateProbedProtocols).toHaveBeenCalledWith(2, ['chat_completions', 'responses'], null)
    expect(wrapper.emitted('updated')).toHaveLength(1)
  })

  // FORK-ANCHOR: batch-test-compress-partial-failure-spec (二开：单个协议失败不否定压缩结论)
  it('部分协议失败时仍按成功协议回写压缩结论', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"anthropic","protocol_ok":false,"error":"no anthropic endpoint"}\n',
        'data: {"type":"test_complete","account_id":1,"success":true,"request_compression":{"account_enabled":false,"attempts":[{"host":"relay.example","raw_bytes":812,"wire_bytes":640}]}}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    await wrapper.get('[data-testid="batch-update-protocols-button"]').trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).toHaveBeenCalledWith(1, ['chat_completions'], true)
  })

  // FORK-ANCHOR: batch-test-network-ping-spec (二开：ping 延迟显示毫秒，不算协议写回)
  it('ping 延迟显示毫秒，且不计入支持协议写回', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"ping","protocol_ok":true,"total_ms":88}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-protocol-line-1-ping"]').text()).toContain('passed-protocol')
    expect(wrapper.get('[data-testid="batch-protocol-timing-1-ping"]').text()).toBe('88ms')

    await wrapper.get('[data-testid="batch-update-protocols-button"]').trigger('click')
    await flushPromises()
    // ping 通过也不能被当成可写回的协议
    expect(updateProbedProtocols).toHaveBeenCalledWith(1, ['chat_completions', 'responses'], null)
  })

  // FORK-ANCHOR: batch-test-protocol-endpoint-spec (二开：结果行显示实际探测的 host)
  it('在协议行显示实际探测的 host', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"endpoint":"https://chat.example.com/v1"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":false,"error":"404","endpoint":"https://responses.example.com"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"ping","protocol_ok":true,"total_ms":88,"endpoint":"https://chat.example.com/v1"}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-protocol-endpoint-1-chat_completions"]').text()).toBe('chat.example.com')
    expect(wrapper.get('[data-testid="batch-protocol-endpoint-1-responses"]').text()).toBe('responses.example.com')
    expect(wrapper.get('[data-testid="batch-protocol-endpoint-1-ping"]').text()).toBe('chat.example.com')
    expect(wrapper.get('[data-testid="batch-protocol-endpoint-1-chat_completions"]').attributes('title')).toBe('https://chat.example.com/v1')
  })

  it('测试进行中也能更新支持协议：只写已经跑完的行', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse(
        [
          'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true}\n',
          'data: {"type":"batch_test_complete","account_id":1,"success":true}\n',
          'data: {"type":"protocol_result","account_id":2,"protocol":"chat_completions","protocol_ok":true}\n'
        ],
        true
      )
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-row-1"]').text()).toContain('passed')
    expect(wrapper.get('[data-testid="batch-row-2"]').text()).toContain('testing')

    await wrapper.get('[data-testid="batch-update-protocols-button"]').trigger('click')
    await flushPromises()

    expect(updateProbedProtocols).toHaveBeenCalledTimes(1)
    expect(updateProbedProtocols).toHaveBeenCalledWith(1, ['chat_completions'], null)
  })

  it('打开弹窗就按平台铺好协议占位标签（灰色），测试推进时逐个变色', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":false}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    // 还没测：两个协议标签已经在，都是灰的
    expect(wrapper.get('[data-testid="batch-protocol-1-chat_completions"]').classes()).toContain('bg-gray-100')
    expect(wrapper.get('[data-testid="batch-protocol-1-responses"]').classes()).toContain('bg-gray-100')

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    // 出结论：通过变绿、失败变红，标签数量不变
    expect(wrapper.get('[data-testid="batch-protocol-1-chat_completions"]').classes()).toContain('bg-green-100')
    expect(wrapper.get('[data-testid="batch-protocol-1-responses"]').classes()).toContain('bg-red-100')
  })

  it('测试返回的正文默认展开，不用再点一下', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"hello-body"}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-row-1"]').text()).toContain('hello-body')
  })

  // FORK-ANCHOR: batch-test-per-protocol-toggle-spec (二开：展开/收起按账号下的每个协议各自独立)
  it('展开/收起按每个账号的每个协议各自独立，正文用中性色', async () => {
    const longBody = 'x'.repeat(300)
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        `data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"${longBody}"}\n`,
        `data: {"type":"protocol_result","account_id":1,"protocol":"anthropic","protocol_ok":true,"text":"${longBody}"}\n`,
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    const row = wrapper.get('[data-testid="batch-row-1"]')
    // 没有账号级展开入口，只有逐协议的
    const toggles = row
      .findAll('button')
      .filter((b) => (b.attributes('data-testid') || '').startsWith('batch-protocol-toggle-'))
    expect(toggles).toHaveLength(2)

    const chatLine = row.get('[data-testid="batch-protocol-line-1-chat_completions"]')
    const anthropicLine = row.get('[data-testid="batch-protocol-line-1-anthropic"]')
    expect(chatLine.findAll('.line-clamp-2')).toHaveLength(1)
    expect(anthropicLine.findAll('.line-clamp-2')).toHaveLength(1)

    // 只展开 chat，anthropic 保持折叠
    await row.get('[data-testid="batch-protocol-toggle-1-chat_completions"]').trigger('click')
    expect(chatLine.findAll('.line-clamp-2')).toHaveLength(0)
    expect(anthropicLine.findAll('.line-clamp-2')).toHaveLength(1)
    // 展开后按钮变「收起」，还能收回去（不会展开一次就收不回）
    expect(row.get('[data-testid="batch-protocol-toggle-1-chat_completions"]').text()).toBe(
      'admin.accounts.batchTest.collapse'
    )

    // 正文不着色：状态色只留在左侧标签上，避免绿色被当成返回值
    const body = chatLine.findAll('span').at(-1)!
    expect(body.text()).toBe(longBody)
    expect(body.classes()).toContain('text-gray-700')
    expect(body.classes()).not.toContain('text-green-300')
  })

  // FORK-ANCHOR: batch-test-timing-spec (二开：状态与正文之间显示「首字/完整」耗时)
  it('协议行在状态与正文之间显示首字/完整耗时', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"hello","first_byte_ms":120,"total_ms":1230}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-protocol-timing-1-chat_completions"]').text()).toBe('0.1s/1.2s')
  })

  // FORK-ANCHOR: batch-test-error-dedup-spec (二开：与协议行重复的整账号级报错不再重复显示)
  it('整账号级报错与协议行内容重复时不重复显示', async () => {
    const err = 'Chat Completions API (/v1/chat/completions) returned 502: upstream down'
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        `data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":false,"error":"${err}"}\n`,
        `data: {"type":"error","account_id":1,"error":"${err}"}\n`,
        'data: {"type":"batch_test_complete","account_id":1}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.find('[data-testid="batch-failure-1"]').exists()).toBe(false)
  })

  // FORK-ANCHOR: batch-test-header-short-status-spec (二开：行头只显示短状态，完整报错不挤在调度开关旁)
  it('账号行头只显示短状态，完整报错不挤在调度开关旁', async () => {
    const longError = 'Chat Completions API returned 502: ' + 'E'.repeat(300)
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        `data: {"type":"error","account_id":1,"error":"${longError}"}\n`,
        'data: {"type":"batch_test_complete","account_id":1}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    const row = wrapper.get('[data-testid="batch-row-1"]')
    const header = row.findAll('div')[0]
    expect(header.text()).toContain('failed')
    expect(header.text()).not.toContain(longError)
  })

  // FORK-ANCHOR: batch-test-protocol-probing-spec (二开：探测中的标签整套 amber，状态值不再是「待测试」)
  it('探测开始时对应协议标签显示「测试中」，结果回来变结论色', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_probe","account_id":1,"protocol":"chat_completions"}\n',
        'data: {"type":"protocol_probe","account_id":1,"protocol":"responses"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"ok"}\n',
        'data: {"type":"protocol_probe","account_id":2,"protocol":"chat_completions"}\n',
        'data: {"type":"protocol_probe","account_id":2,"protocol":"responses"}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    // 账号 1：已出结论的标签不是测试中，没回结果的标签是
    expect(wrapper.get('[data-testid="batch-protocol-1-chat_completions"]').classes()).toContain('bg-green-100')
    expect(wrapper.get('[data-testid="batch-protocol-1-responses"]').classes()).toContain('bg-amber-100')

    // 账号 2：两个协议都在探测中
    expect(wrapper.get('[data-testid="batch-protocol-2-chat_completions"]').classes()).toContain('bg-amber-100')
    expect(wrapper.get('[data-testid="batch-protocol-2-responses"]').classes()).toContain('bg-amber-100')

    // 逐协议行的状态值显示「测试中」，不再是「待测试」
    const line = wrapper.get('[data-testid="batch-protocol-line-2-chat_completions"]')
    expect(line.text()).toContain('testing')
    expect(line.text()).not.toContain('pending')
  })

  // FORK-ANCHOR: batch-test-protocol-line-spec (二开：一个账号的三个协议各占一行，不挤在同一行)
  it('一个账号的每个协议各占一行，行内显示状态与正文', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":true,"text":"chat-body"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":false,"error":"responses 404"}\n',
        'data: {"type":"batch_test_complete","account_id":1,"success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    // 每个协议一行，两个协议就是两个独立的行容器
    const chatLine = wrapper.get('[data-testid="batch-protocol-line-1-chat_completions"]')
    const responsesLine = wrapper.get('[data-testid="batch-protocol-line-1-responses"]')
    expect(chatLine.exists()).toBe(true)
    expect(responsesLine.exists()).toBe(true)
    expect(chatLine.element).not.toBe(responsesLine.element)

    // 通过的那行显示正文，失败的那行显示报错
    expect(chatLine.text()).toContain('chat-body')
    expect(chatLine.text()).toContain('passed-protocol')
    expect(responsesLine.text()).toContain('responses 404')
    expect(responsesLine.text()).toContain('failed-protocol')

    // 行容器自身是纵向排布，协议之间才真的换行
    const container = chatLine.element.parentElement as HTMLElement
    expect(container.className).toContain('space-y-1')
  })

  // FORK-ANCHOR: batch-test-failure-spec (二开：失败账号的报错要显示出来，且只显示一次)
  it('失败的协议把完整报错显示在行里，收尾汇总不重复', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"protocol_result","account_id":1,"protocol":"chat_completions","protocol_ok":false,"error":"401 invalid api key"}\n',
        'data: {"type":"protocol_result","account_id":1,"protocol":"responses","protocol_ok":false,"error":"404 not found"}\n',
        'data: {"type":"batch_test_complete","account_id":1,"error":"chat_completions: 401 invalid api key\\nresponses: 404 not found"}\n',
        'data: {"type":"protocol_result","account_id":2,"protocol":"chat_completions","protocol_ok":false,"error":"timeout after 90s"}\n',
        'data: {"type":"batch_test_complete","account_id":2}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    // 账号 1：每个失败协议的报错都在各自的行里
    const row1 = wrapper.get('[data-testid="batch-row-1"]')
    expect(row1.text()).toContain('401 invalid api key')
    expect(row1.text()).toContain('404 not found')
    // FORK-ANCHOR: batch-test-failure-dedup-spec (二开：收尾汇总的是同样的报错，行级红块不重复出现)
    expect(row1.find('[data-testid="batch-failure-1"]').exists()).toBe(false)

    // 账号 2：失败行状态是失败，且逐协议报错可见
    const row2 = wrapper.get('[data-testid="batch-row-2"]')
    expect(row2.text()).toContain('timeout after 90s')
  })

  it('整账号级失败（非协议报错）也显示失败原因', async () => {
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"batch_test_complete","account_id":1,"error":"测试未返回完成事件，无法判定结果"}\n'
      ])
    ) as any

    const wrapper = mountModal({ show: false, accountIds: [1, 2, 3] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-test-start-button"]').trigger('click')
    await flushPromises()
    await flushPromises()

    const failure = wrapper.get('[data-testid="batch-failure-1"]')
    expect(failure.text()).toContain('测试未返回完成事件')
  })

  it('每行调度开关直接调调度接口，成功后通知外层刷新', async () => {
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-schedulable-1"]').trigger('click')
    await flushPromises()

    expect(setSchedulable).toHaveBeenCalledWith(1, false)
    expect(wrapper.emitted('updated')).toHaveLength(1)
  })
})

// FORK-ANCHOR: test-batch-test-fingerprint (二开：批量指纹检测)
// 和后端协议测试是两条独立链路：单独按钮触发，默认不跑，不写回账号协议。
describe('AccountBatchTestModal 批量指纹检测', () => {
  beforeEach(() => {
    getBatchTestPlan.mockResolvedValue(planFixture())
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

  it('默认就铺好指纹行（状态「未检测」），但不发起检测', async () => {
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-fingerprint-1"]').text()).toContain('admin.accounts.fingerprint.idle')
    expect(wrapper.get('[data-testid="batch-fingerprint-2"]').text()).toContain('admin.accounts.fingerprint.idle')
    // 还没跑，所以没有结果文本
    expect(wrapper.find('[data-testid="batch-fingerprint-result-1"]').exists()).toBe(false)
    expect(runFingerprint).not.toHaveBeenCalled()
  })

  it('分组头显示平台名而不是代码标识', async () => {
    getBatchTestPlan.mockResolvedValue({
      groups: [
        {
          platform: 'ag_hub',
          account_ids: [9],
          common_models: ['glm-5.3'],
          accounts: [
            { id: 9, name: '聚合账号', models: ['glm-5.3'], eligible: true, schedulable: true, protocols: ['chat_completions'] }
          ]
        }
      ],
      skipped_count: 0
    })
    const wrapper = mountModal({ show: false, accountIds: [9] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.text()).toContain('聚合中转')
    expect(wrapper.text()).not.toContain('ag_hub')
  })

  it('点批量指纹按钮：每个可测账号各跑一次，回来后逐行显示最像的模型', async () => {
    const pending: Array<(value: typeof FINGERPRINT_SAMPLE) => void> = []
    runFingerprint.mockImplementation(
      () => new Promise((resolve) => { pending.push(resolve) })
    )
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-fingerprint-button"]').trigger('click')
    await flushPromises()

    // 两个可测账号各一次；不可测的 grok 账号（id 3）不参与
    expect(runFingerprint).toHaveBeenCalledTimes(2)
    expect(wrapper.get('[data-testid="batch-fingerprint-1"]').text()).toContain(
      'admin.accounts.fingerprint.running'
    )
    expect(wrapper.find('[data-testid="batch-fingerprint-result-1"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="batch-fingerprint-3"]').exists()).toBe(false)

    pending.forEach((resolve) => resolve(FINGERPRINT_SAMPLE))
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-fingerprint-result-1"]').text()).toBe('mimo-v2.5 · 46.7%')
    expect(wrapper.get('[data-testid="batch-fingerprint-result-2"]').text()).toBe('mimo-v2.5 · 46.7%')
  })

  // 回归：部分样本排名返回 null 置信度，不能显示成 0.0%。
  it('部分样本排名按 1/3、2/3 显示置信度很弱/低置信度', async () => {
    runFingerprint.mockResolvedValueOnce(FINGERPRINT_PARTIAL_SAMPLE)
    runFingerprint.mockResolvedValueOnce(FINGERPRINT_LOW_CONFIDENCE_SAMPLE)
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-fingerprint-button"]').trigger('click')
    await flushPromises()

    const first = wrapper.get('[data-testid="batch-fingerprint-result-1"]').text()
    const second = wrapper.get('[data-testid="batch-fingerprint-result-2"]').text()
    expect(first).toBe('mimo-v2.5 · admin.accounts.fingerprint.confidenceVeryLow')
    expect(second).toBe('mimo-v2.5 · admin.accounts.fingerprint.confidenceLow')
    expect(first).not.toContain('0.0%')
    expect(second).not.toContain('0.0%')
    // 批量不自动补测，避免每个账号成本翻倍。
    expect(runFingerprint.mock.calls[0][3]).toBeUndefined()
  })

  // 回归：client.ts 的拦截器 reject 的是普通对象不是 Error，原先只判断 instanceof Error，
  // 后端给的中文原因会被「发生未知错误」盖掉。
  it('检测失败时把后端给的原因显示在行里', async () => {
    runFingerprint.mockRejectedValue({ status: 400, code: 400, message: '上游没有返回可用的样本' })
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-fingerprint-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-fingerprint-1"]').text()).toContain('上游没有返回可用的样本')
  })

  // 长空 2026-10-16 要求：批量指纹也要显示执行时长，且跑完保留秒数。
  it('检测完成后逐行保留执行时长', async () => {
    runFingerprint.mockResolvedValue(FINGERPRINT_SAMPLE)
    const wrapper = mountModal({ show: false, accountIds: [1, 2] })
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="batch-fingerprint-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="batch-fingerprint-elapsed-1"]').text()).toMatch(/^\d+\.\d+s$/)
    expect(wrapper.get('[data-testid="batch-fingerprint-elapsed-2"]').text()).toMatch(/^\d+\.\d+s$/)
    // 没跑过的行不该出现耗时
    expect(wrapper.find('[data-testid="batch-fingerprint-elapsed-3"]').exists()).toBe(false)
  })
})
