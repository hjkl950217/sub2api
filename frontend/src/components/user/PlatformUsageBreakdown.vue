<template>
  <div class="group/usage relative text-sm">
    <div class="flex flex-wrap items-center gap-1.5">
      <span class="text-gray-500 dark:text-gray-400">{{ t('admin.users.today') }}:</span>
      <span class="font-medium text-gray-900 dark:text-white">${{ today.toFixed(4) }}</span>
      <button
        v-if="hasBreakdown"
        type="button"
        :aria-label="t('admin.users.platformBreakdown')"
        :aria-expanded="showBreakdown"
        class="text-gray-400 dark:text-gray-500"
        @click.stop="showBreakdown = !showBreakdown"
        @keydown.esc="showBreakdown = false"
        @blur="showBreakdown = false"
      >
        <Icon name="infoCircle" size="xs" />
      </button>
    </div>
    <div class="mt-0.5 flex flex-wrap items-center gap-1.5">
      <span class="text-gray-500 dark:text-gray-400">{{ t('admin.users.total') }}:</span>
      <span class="font-medium text-gray-900 dark:text-white">${{ total.toFixed(4) }}</span>
    </div>

    <div
      v-if="hasBreakdown"
      :class="showBreakdown ? 'block' : 'hidden md:group-hover/usage:block'"
      class="pointer-events-none absolute right-0 top-full z-50 mt-2 w-64 max-w-[calc(100vw-4rem)] rounded-md bg-gray-900 px-3 py-2 text-xs text-white shadow-xl dark:bg-dark-600 md:left-full md:right-auto md:top-0 md:ml-2 md:mt-0"
    >
      <div class="mb-1.5 flex items-center justify-between gap-3 border-b border-white/10 pb-1 text-[11px] opacity-80">
        <span>{{ t('admin.users.platformBreakdown') }}</span>
        <span class="font-mono">{{ t('admin.users.today') }} / {{ t('admin.users.total') }}</span>
      </div>
      <div
        v-for="item in sortedBreakdown"
        :key="item.platform"
        class="flex items-center justify-between gap-3 py-0.5"
        :class="{ 'opacity-70 italic': item.isOther }"
      >
        <span class="capitalize">
          {{ item.isOther ? t('admin.users.platformOther') : platformLabel(item.platform) }}
        </span>
        <span class="font-mono">
          ${{ item.today_actual_cost.toFixed(4) }}
          <span class="opacity-50">/</span>
          ${{ item.total_actual_cost.toFixed(4) }}
        </span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import type { PlatformUsage } from '@/api/admin/dashboard'
// FORK: 平台显示名统一走平台清单（catalog 驱动）。原来这里自己维护了一张硬编码 map，
// 没有 ag_hub 这类二开平台，会回落成原始 id。锚点见 AGENTS.md §2.26
import { platformLabel } from '@/utils/platformColors'

const props = defineProps<{
  today: number
  total: number
  byPlatform?: PlatformUsage[]
}>()

const { t } = useI18n()
const showBreakdown = ref(false)

// 与 UserDashboardStats 保持一致：把"总值 - 各平台之和"的差作为"其他"行展示，
// 避免 tooltip 内各平台费用加总与列首总值对不上。
const OTHER_THRESHOLD = 0.0001

interface BreakdownRow {
  platform: string
  today_actual_cost: number
  total_actual_cost: number
  isOther?: boolean
}

const sortedBreakdown = computed<BreakdownRow[]>(() => {
  const list = props.byPlatform ?? []
  const rows: BreakdownRow[] = [...list]
    .sort((a, b) => b.total_actual_cost - a.total_actual_cost)
    .map((p) => ({ ...p }))

  const sumTotal = rows.reduce((s, r) => s + r.total_actual_cost, 0)
  const sumToday = rows.reduce((s, r) => s + r.today_actual_cost, 0)
  const diffTotal = Math.max(0, props.total - sumTotal)
  const diffToday = Math.max(0, props.today - sumToday)
  if (diffTotal > OTHER_THRESHOLD || diffToday > OTHER_THRESHOLD) {
    rows.push({
      platform: '__other__',
      today_actual_cost: diffToday,
      total_actual_cost: diffTotal,
      isOther: true
    })
  }
  return rows
})

const hasBreakdown = computed(() => sortedBreakdown.value.length > 0)
// FORK-ANCHOR: platform-usage-breakdown-display-name (二开：删掉本地硬编码平台名 map，
// 改用平台清单驱动的 platformLabel，否则 ag_hub 这类新增平台会显示原始 id)
</script>
