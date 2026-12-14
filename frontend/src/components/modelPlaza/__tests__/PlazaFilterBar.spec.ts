import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PlazaFilterBar from '../PlazaFilterBar.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

const PROPS = {
  platforms: ['ag_hub', 'grok'],
  groups: [
    { id: 1, name: 'GPT或Claude', platform: 'ag_hub', rate: 1 },
    { id: 2, name: '赛博羊毛-Gork', platform: 'grok', rate: 1 }
  ],
  rates: [1],
  platform: 'all',
  groupId: 'all' as const,
  rate: 'all' as const,
  search: ''
}

function mountBar() {
  return mount(PlazaFilterBar, { props: PROPS })
}

describe('PlazaFilterBar 平台筛选', () => {
  // FORK-ANCHOR: plaza-filter-platform-display-name-spec (二开：平台 chip 显示 display_name 的单测)
  it('平台 chip 显示显示名而不是原始 id', () => {
    const wrapper = mountBar()
    const text = wrapper.text()
    // display_name 来自平台清单（platformCatalog.builtin.json）
    expect(text).toContain('聚合中转')
    expect(text).toContain('Grok')
    expect(text).not.toContain('ag_hub')
    wrapper.unmount()
  })

  it('未知平台原样显示，不吞字', () => {
    const wrapper = mount(PlazaFilterBar, {
      props: { ...PROPS, platforms: ['mystery_platform'] }
    })
    expect(wrapper.text()).toContain('mystery_platform')
    wrapper.unmount()
  })

  it('点击平台 chip 发出平台 id（筛选逻辑仍按 id 匹配）', async () => {
    const wrapper = mountBar()
    const chips = wrapper.findAll('button')
    // 第一个是「全部」，后面依次是各平台
    await chips[1].trigger('click')
    expect(wrapper.emitted('update:platform')?.[0]).toEqual(['ag_hub'])
    wrapper.unmount()
  })
})