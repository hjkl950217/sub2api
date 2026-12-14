// FORK-ANCHOR: test-platform-display-name-guard (二开：平台名必须走 platformLabel / i18n)
//
// 长空 2026-10-15 定的规矩：**所有 web 上显示的地方都要显示平台名，原始 id 只允许留在代码里**。
// 二开新增的平台（ag_hub 等）在硬编码 map 或裸插值里都会漏成原始 id，所以用这个守卫兜住：
// 扫全部 .vue 模板的 {{ }} 插值，凡是把 platform 字段直接当文本渲染的就报出来。
//
// 覆盖不到的地方（改动这些时得靠人眼）：
//   - script 里拼模板字符串当 label 的，如 `label: \`${g.name} (${g.platform})\``
//   - :title / :label 这类属性绑定（绑定值可能是 id 也可能是显示名，静态判不准）
//   - 通过字符串参数取字段的，如 getDimensionString(row, 'platform')

import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join, relative } from 'node:path'
import { describe, expect, it } from 'vitest'

const SRC = join(process.cwd(), 'src')

// 允许直接渲染平台 id 的地方。长空要求「所有 web 上显示的地方都要改」，所以这里应为空。
// 只放**误报**：表达式里带 platform 但不是平台值的那种。
const ALLOWLIST: string[] = [
  // 这是表头文案对象（columns 是列定义），不是平台值
  'components/channels/AvailableChannelsTable.vue: {{ columns.platform }}',
  // imagePricingI18nKey(platform, key) 只用 platform 选 i18n key 前缀，返回值是固定文案
  // （groupsImagePricing.ts:21 的模板串里没有 ${platform}），不渲染平台值
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "title")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "description")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "allowImageGeneration")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "independentMultiplier")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "imageMultiplier")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "modeHint")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(createForm.platform, "finalPricePreview")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "title")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "description")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "allowImageGeneration")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "independentMultiplier")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "imageMultiplier")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "modeHint")) }}',
  'views/admin/GroupsView.vue: {{ t(imagePricingI18nKey(editForm.platform, "finalPricePreview")) }}'
]

function walkVueFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) {
      if (name === '__tests__' || name === 'node_modules') return []
      return walkVueFiles(full)
    }
    return full.endsWith('.vue') ? [full] : []
  })
}

/** 取 <template> 段里的 {{ ... }} 插值表达式 */
function templateInterpolations(source: string): string[] {
  const start = source.indexOf('<template>')
  const end = source.lastIndexOf('</template>')
  if (start < 0 || end < 0) return []
  const template = source.slice(start, end)
  return [...template.matchAll(/\{\{([\s\S]*?)\}\}/g)].map((m) => m[1].trim())
}

/** 表达式是不是「直接把平台字段当文本渲染」 */
export function isRawPlatformDisplay(expr: string): boolean {
  const raw = expr.trim()
  // 走 helper 的（platformLabel）不算
  if (raw.includes('platformLabel(')) return false
  // t('admin...platforms.' + p, platformLabel(p)) 这种「参数里已转显示名」的写法不算：
  // 判定看 t(...) 的参数里有没有出现平台字段标识符，出现过又没被 platformLabel 包住才算漏。
  if (/^[A-Za-z_$][\w$]*\s*\(/.test(raw)) {
    return hasUnwrappedPlatformArg(raw)
  }
  let value = raw
    .replace(/(\.\w+\(\))+$/, '') // 去掉尾部方法链，如 .toUpperCase()
    .replace(/\)+$/, '') // 去掉尾部右括号
    .replace(/\s*(\|\||\?\?)\s*['"`][^'"`]*['"`]\s*$/, '') // 去掉 || '兜底'
    .trim()
  // 三元：平台 chip 常见写法 `p === 'all' ? t(...) : p`，取非 all 分支再判
  const ternary = value.match(/^(.*)\?\s*(.*)$/)
  if (ternary) value = ternary[2].trim()
  // 标识符级精确匹配（不放宽到前缀）：变量叫 platform / p / 任何以 platform 结尾或为 platform 的属性。
  // 不用「含 platform 即算」的宽松匹配——platformDescription、platformNote 这类文案字段会被误伤。
  return isPlatformIdentifier(value)
}

/**
 * 标识符级：变量叫 platform / p，或任何以 platform 结尾的属性（row.platform）。
 * 不用「含 platform 即算」的宽松匹配——platformLabel、platformDescription、
 * platformNote、isSharedEndpointPlatform 这类都不是平台值，会大量误伤。
 */
function isPlatformIdentifier(value: string): boolean {
  return (
    /(?:^|[^\w$.])(?:[\w$]+\.)*platform$/.test(value) || /(?:^|[^\w$.])p$/.test(value)
  )
}

/**
 * 复数形态：名字里含 platforms 的变量被当值渲染（targetSelectedPlatforms.join(...)）。
 * 混平台警告就是这种写法，id 数组塞进 i18n 插值参数。排除掉 helper 与文案字段。
 */
function isPlatformsCollectionRendered(value: string): boolean {
  if (/platformLabel|platformDescription|platformNote|platformCount|platformQuota/i.test(value)) {
    return false
  }
  return /[\w$]*platforms[\w$]*/i.test(value)
}

/**
 * 函数调用形态（t(...)、fmt 之类）的参数里有没有「没被 platformLabel 包住的」平台字段。
 * 混平台警告那类写法把 id 塞进 i18n 插值参数，模板插值判定看不到，只能在这里拦。
 */
function hasUnwrappedPlatformArg(call: string): boolean {
  // 去掉 t( / t('key', 前缀与结尾右括号，只看参数部分
  const args = call.replace(/^[A-Za-z_$][\w$]*\s*\(/, '').replace(/\)\s*$/, '')
  // 先把显示名 helper 覆盖的区间整段挖掉，再按逗号分段。顺序不能反：
  // catalogPlatformLabel(section.platform) 里也有逗号，先分段会把这一刀切在 helper 中间，
  // 留下裸露的 section.platform 被误判。别名（catalogPlatformLabel 这类大小写/前缀变体）
  // 用不区分大小写的后缀匹配认，否则正确写法会被误判成漏。
  const masked = args.replace(/[\w$]*platformlabel\s*\([^()]*\)/gi, ' ')
  return masked
    .split(',')
    .some((segment) => {
      const trimmed = segment.trim()
      if (!trimmed) return false
      // 与 i18n key 前缀拼接的（'admin...platforms.' + p）是在选文案键，不是渲染平台值，放过。
      // 只要求「字符串字面量 + 加号」这个形态，不要求加号右边含 platform 字样：
      // t('admin.groups.platforms.' + p, ...) 里 p 就是键的一部分。
      if (/['"]\s*\+/.test(trimmed)) return false
      // key 字面量（'admin.accounts.platforms.' 这类拼接）不算平台值，先去掉字符串字面量
      const cleaned = trimmed.replace(/'[^']*'|"[^"]*"/g, "''")
      return isPlatformIdentifier(cleaned) || isPlatformsCollectionRendered(cleaned)
    })
}

describe('平台名渲染守卫', () => {
  it('模板里不许把原始 platform 字段直接渲染成文本', () => {
    const offenders: string[] = []
    for (const file of walkVueFiles(SRC)) {
      const rel = relative(SRC, file).replace(/\\/g, '/')
      const source = readFileSync(file, 'utf8')
      for (const expr of templateInterpolations(source)) {
        if (!isRawPlatformDisplay(expr)) continue
        const offender = `${rel}: {{ ${expr} }}`
        if (ALLOWLIST.includes(offender)) continue
        offenders.push(offender)
      }
    }
    expect(offenders).toEqual([])
  })
})
