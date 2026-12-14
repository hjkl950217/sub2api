import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

import AccountsView from '../AccountsView.vue'
import type { Account } from '@/types'
import zhAccountMessages from '@/i18n/locales/zh/admin/accounts'
import enAccountMessages from '@/i18n/locales/en/admin/accounts'

const {
  getBatchUsage,
  getUsage,
  listAccounts,
  listWithEtag,
  getById,
  getBatchTodayStats,
  getUpstreamBillingProbeSettings,
  getAllProxies,
  getAllGroups,
  getConcurrencyBatch,
  showError,
  showWarning
} = vi.hoisted(() => ({
  getBatchUsage: vi.fn(),
  getUsage: vi.fn(),
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getById: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getUpstreamBillingProbeSettings: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn(),
  getConcurrencyBatch: vi.fn(),
  showError: vi.fn(),
  showWarning: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getBatchUsage,
      getUsage,
      list: listAccounts,
      getById,
      listWithEtag,
      getBatchTodayStats,
      getUpstreamBillingProbeSettings,
      getConcurrencyBatch,
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn(),
      refreshCredentials: vi.fn(),
      previewUpstreamGroup: vi.fn(),
      update: vi.fn()
    },
    proxies: { getAllWithCount: getAllProxies },
    groups: { getAll: getAllGroups }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError, showWarning, showSuccess: vi.fn(), showInfo: vi.fn() })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ token: 'test-token', isSimpleMode: false })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const DataTableStub = defineComponent({
  props: { data: { type: Array, default: () => [] }, loading: Boolean },
  template: `
    <div>
      <template v-if="!loading"><div v-for="row in data" :key="row.id" :data-account-name="row.name">
        <slot name="cell-name" :row="row" :value="row.name" />
      </div></template>
    </div>
  `
})

function mountView() {
  return mount(AccountsView, {
    attachTo: document.body,
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: { template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>' },
        DataTable: DataTableStub,
        AccountTableActions: { template: `<div><slot name="after" /></div>` },
        AccountTableFilters: true,
        AccountBulkActionsBar: true,
        Pagination: true,
        ConfirmDialog: true,
        AccountActionMenu: true,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: true,
        UpstreamBillingRateCell: true,
        HelpTooltip: true,
        Icon: true,
        Teleport: true
      }
    }
  })
}

const listRow: Account = {
  id: 42,
  name: 'monitored row',
  platform: 'openai',
  type: 'oauth',
  status: 'active',
  schedulable: true,
  concurrency: 5,
  priority: 1,
  group_ids: [7],
  extra: {},
  credentials: {},
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z'
} as unknown as Account

const idleListRow: Account = {
  ...listRow,
  id: 43,
  name: 'idle row'
}

const STORAGE_KEY = 'account-auto-refresh'

// FORK-ANCHOR: monitor-usage-spec (二开：监控使用按钮行为单测)
describe('admin AccountsView monitor usage', () => {
  beforeEach(() => {
    localStorage.clear()
    // jsdom 默认 document.hidden=true，会挡住刷新计时器
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => false })
    getUsage.mockReset().mockResolvedValue({ source: 'active', updated_at: 'fresh' })
    listAccounts.mockReset().mockResolvedValue({ items: [listRow], total: 1, page: 1, page_size: 20, pages: 1 })
    listWithEtag.mockReset().mockResolvedValue({ notModified: true, etag: 'etag', data: null })
    getById.mockReset()
    getBatchTodayStats.mockReset().mockResolvedValue({ stats: {} })
    getBatchUsage.mockReset().mockResolvedValue({ usage: {}, errors: {} })
    getUpstreamBillingProbeSettings.mockReset().mockResolvedValue({ enabled: true })
    getAllProxies.mockReset().mockResolvedValue([])
    getAllGroups.mockReset().mockResolvedValue([{ id: 7, name: 'codex', platform: 'openai' }])
    getConcurrencyBatch.mockReset().mockResolvedValue({ '42': 2 })
    showError.mockReset()
    showWarning.mockReset()
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  const openDropdown = async (wrapper: ReturnType<typeof mountView>) => {
    const chevron = wrapper.findAll('button').find(button => button.findComponent({ name: 'Icon' }).exists() && button.attributes('title') === 'admin.accounts.autoRefresh')
    // 找小箭头按钮：class 含 rounded-l-none
    const arrow = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-l-none')))
    expect(arrow).toBeTruthy()
    await arrow!.trigger('click')
    await flushPromises()
  }

  it('selects monitor mode without enabling refresh', async () => {
    const wrapper = mountView()
    await flushPromises()

    await openDropdown(wrapper)
    const monitorButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.monitorUsage1s'))
    expect(monitorButton).toBeTruthy()
    await monitorButton!.trigger('click')
    await flushPromises()

    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(false)
    expect(saved.mode).toBe('monitor')
    expect(saved.monitor_seconds).toBe(1)
    expect(getConcurrencyBatch).not.toHaveBeenCalled()

    wrapper.unmount()
  })

  it('uses a fixed mode label while refresh is enabled', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    expect(mainButton?.text()).not.toContain('admin.accounts.monitorUsageCountdown')
    wrapper.unmount()

    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'auto', interval_seconds: 5 }))
    const autoWrapper = mountView()
    await flushPromises()
    const autoButton = autoWrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(autoButton?.text()).toContain('admin.accounts.autoRefresh')
    expect(autoButton?.text()).not.toContain('admin.accounts.autoRefreshCountdown')

    autoWrapper.unmount()
  })

  it('monitor mode fetches immediately and displays only accounts in use', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: false, mode: 'monitor', monitor_seconds: 1 }))
    listAccounts.mockResolvedValue({ items: [listRow, idleListRow], total: 2, page: 1, page_size: 20, pages: 1 })
    getConcurrencyBatch.mockResolvedValue({ '42': 2, '43': 0 })

    const wrapper = mountView()
    await flushPromises()
    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(true)

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    await mainButton!.trigger('click')
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalledWith([42, 43])
    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(false)
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    expect(mainButton?.text()).not.toContain('admin.accounts.monitorUsageCountdown')

    wrapper.unmount()
  })

  it('monitor tick refreshes only concurrency data without reloading the account list', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: false, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()
    listWithEtag.mockClear()

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    await mainButton!.trigger('click')
    await flushPromises()
    expect(getConcurrencyBatch).toHaveBeenCalledWith([42])
    getConcurrencyBatch.mockClear()

    // 触发 1s 监控档的后续轮询
    await vi.advanceTimersByTimeAsync(2500)
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalled()
    expect(getConcurrencyBatch.mock.calls[0][0]).toEqual([42])
    expect(listWithEtag).not.toHaveBeenCalled()

    wrapper.unmount()
  })

  it('uses a fixed mode label while refresh is enabled', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    expect(mainButton?.text()).not.toContain('admin.accounts.monitorUsageCountdown')
    wrapper.unmount()

    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'auto', interval_seconds: 5 }))
    const autoWrapper = mountView()
    await flushPromises()
    const autoButton = autoWrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(autoButton?.text()).toContain('admin.accounts.autoRefresh')
    expect(autoButton?.text()).not.toContain('admin.accounts.autoRefreshCountdown')
    autoWrapper.unmount()
  })

  it('monitor mode fetches immediately and displays only accounts in use', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: false, mode: 'monitor', monitor_seconds: 1 }))
    listAccounts.mockResolvedValue({ items: [listRow, idleListRow], total: 2, page: 1, page_size: 20, pages: 1 })
    getConcurrencyBatch.mockResolvedValue({ '42': 2, '43': 0 })

    const wrapper = mountView()
    await flushPromises()
    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(true)

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    await mainButton!.trigger('click')
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalledWith([42, 43])
    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(false)
    expect(mainButton?.text()).toContain('admin.accounts.monitorUsage')
    expect(mainButton?.text()).not.toContain('admin.accounts.monitorUsageCountdown')
    wrapper.unmount()
  })

  it('applies an in-flight response when the next monitor tick occurs', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: false, mode: 'monitor', monitor_seconds: 1 }))
    listAccounts.mockResolvedValue({ items: [listRow, idleListRow], total: 2, page: 1, page_size: 20, pages: 1 })
    let resolveCounts!: (counts: Record<string, number>) => void
    getConcurrencyBatch.mockImplementation(() => new Promise(resolve => {
      resolveCounts = resolve
    }))

    const wrapper = mountView()
    await flushPromises()
    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    await mainButton!.trigger('click')
    await flushPromises()
    expect(getConcurrencyBatch).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(2500)
    await flushPromises()
    expect(getConcurrencyBatch).toHaveBeenCalledTimes(1)

    resolveCounts({ '42': 2, '43': 0 })
    await flushPromises()
    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(false)

    wrapper.unmount()
  })

  it('keeps the in-flight response when monitoring is toggled during a request', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: false, mode: 'monitor', monitor_seconds: 1 }))
    listAccounts.mockResolvedValue({ items: [listRow, idleListRow], total: 2, page: 1, page_size: 20, pages: 1 })
    let resolveCounts!: (counts: Record<string, number>) => void
    getConcurrencyBatch.mockImplementation(() => new Promise(resolve => {
      resolveCounts = resolve
    }))

    const wrapper = mountView()
    await flushPromises()
    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    await mainButton!.trigger('click')
    await flushPromises()
    expect(getConcurrencyBatch).toHaveBeenCalledTimes(1)

    await mainButton!.trigger('click')
    await mainButton!.trigger('click')
    await flushPromises()
    resolveCounts({ '42': 2, '43': 0 })
    await flushPromises()

    expect(wrapper.find('[data-account-name="monitored row"]').exists()).toBe(true)
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('main button toggles refresh while interval selection does not', async () => {
    const wrapper = mountView()
    await flushPromises()

    await openDropdown(wrapper)
    const monitorButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.monitorUsage5s'))
    await monitorButton!.trigger('click')
    await flushPromises()

    let saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(false)
    expect(saved.mode).toBe('monitor')
    expect(getConcurrencyBatch).not.toHaveBeenCalled()

    const mainButton = wrapper.findAll('button').find(button => button.classes().some(cls => cls.includes('rounded-r-none')))
    await mainButton!.trigger('click')
    await flushPromises()
    saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(true)

    await mainButton!.trigger('click')
    await flushPromises()
    saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(false)

    wrapper.unmount()
  })

  it('polls once per second on the 1s monitor tier', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()
    getConcurrencyBatch.mockClear()

    await vi.advanceTimersByTimeAsync(3000)
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalledTimes(3)

    wrapper.unmount()
  })

  it('labels auto intervals with a mode prefix and offers 1/5/10/30 second monitoring', () => {
    const zh = zhAccountMessages.accounts
    expect([zh.refreshInterval5s, zh.refreshInterval10s, zh.refreshInterval15s, zh.refreshInterval30s])
      .toEqual(['自动刷新 - 5秒', '自动刷新 - 10秒', '自动刷新 - 15秒', '自动刷新 - 30秒'])
    expect([zh.monitorUsage1s, zh.monitorUsage5s, zh.monitorUsage10s, zh.monitorUsage30s])
      .toEqual(['监控使用 - 1秒', '监控使用 - 5秒', '监控使用 - 10秒', '监控使用 - 30秒'])

    const en = enAccountMessages.accounts
    expect([en.refreshInterval5s, en.refreshInterval10s, en.refreshInterval15s, en.refreshInterval30s])
      .toEqual(['Auto refresh - 5s', 'Auto refresh - 10s', 'Auto refresh - 15s', 'Auto refresh - 30s'])
    expect([en.monitorUsage1s, en.monitorUsage5s, en.monitorUsage10s, en.monitorUsage30s])
      .toEqual(['Monitor usage - 1s', 'Monitor usage - 5s', 'Monitor usage - 10s', 'Monitor usage - 30s'])
  })

  it('switching the monitor interval while active applies the new tier at once', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()
    getConcurrencyBatch.mockClear()

    await openDropdown(wrapper)
    const fiveSecondButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.monitorUsage5s'))
    expect(fiveSecondButton).toBeTruthy()
    await fiveSecondButton!.trigger('click')
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalledTimes(1)
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(true)
    expect(saved.mode).toBe('monitor')
    expect(saved.monitor_seconds).toBe(5)

    getConcurrencyBatch.mockClear()
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(getConcurrencyBatch).not.toHaveBeenCalled()

    wrapper.unmount()
  })

  it('switching from monitor to auto while active refreshes the list at once', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'monitor', monitor_seconds: 1 }))
    const wrapper = mountView()
    await flushPromises()
    listWithEtag.mockClear()

    await openDropdown(wrapper)
    const autoButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.refreshInterval5s'))
    await autoButton!.trigger('click')
    await flushPromises()

    expect(listWithEtag).toHaveBeenCalled()
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(true)
    expect(saved.mode).toBe('auto')
    expect(saved.interval_seconds).toBe(5)

    wrapper.unmount()
  })

  it('switching from auto to monitor while active filters idle accounts at once', async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ enabled: true, mode: 'auto', interval_seconds: 5 }))
    listAccounts.mockResolvedValue({ items: [listRow, idleListRow], total: 2, page: 1, page_size: 20, pages: 1 })
    getConcurrencyBatch.mockResolvedValue({ '42': 2 })

    const wrapper = mountView()
    await flushPromises()
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(true)

    await openDropdown(wrapper)
    const monitorButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.monitorUsage1s'))
    await monitorButton!.trigger('click')
    await flushPromises()

    expect(getConcurrencyBatch).toHaveBeenCalledWith([42, 43])
    expect(wrapper.find('[data-account-name="idle row"]').exists()).toBe(false)
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    expect(saved.enabled).toBe(true)
    expect(saved.mode).toBe('monitor')

    wrapper.unmount()
  })
})
