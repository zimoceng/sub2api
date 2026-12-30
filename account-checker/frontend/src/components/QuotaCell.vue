<script setup lang="ts">
import { computed } from 'vue'
import { RefreshCw } from 'lucide-vue-next'
import type { AccountQuota } from '@/types'
import {
  formatCompactTokens,
  formatCostUsd,
  formatResetRemaining,
  formatTimeShort
} from '@/utils/format'

const props = defineProps<{
  quota?: AccountQuota | null
  nowMs: number
  refreshing?: boolean
}>()

const emit = defineEmits<{
  (e: 'refresh'): void
}>()

const pct5h = computed(() => {
  const v = props.quota?.five_hour_pct
  return v == null || Number.isNaN(v) ? null : Math.max(0, Math.min(100, Math.round(v)))
})

const pct7d = computed(() => {
  const v = props.quota?.seven_day_pct
  return v == null || Number.isNaN(v) ? null : Math.max(0, Math.min(100, Math.round(v)))
})

const reset5h = computed(() => formatResetRemaining(props.quota?.five_hour_reset_at, props.nowMs))
const reset7d = computed(() => formatResetRemaining(props.quota?.seven_day_reset_at, props.nowMs))

const hasTodayStats = computed(() => {
  const q = props.quota
  if (!q) return false
  return Boolean((q.today_requests && q.today_requests > 0) || (q.today_tokens && q.today_tokens > 0) || (q.today_cost && q.today_cost > 0))
})

function barColorClass(pct: number | null): string {
  if (pct == null || pct === 0) return 'bg-slate-200 dark:bg-slate-700'
  if (pct >= 85) return 'bg-red-500'
  if (pct >= 60) return 'bg-amber-400'
  return 'bg-emerald-500'
}
</script>

<template>
  <div class="min-w-[168px] space-y-1">
    <!-- Today summary line (if active usage) -->
    <div
      v-if="hasTodayStats"
      class="flex flex-wrap items-center gap-x-1.5 text-[10.5px] leading-tight text-slate-600 dark:text-slate-300 font-medium tabular-nums"
    >
      <span v-if="quota?.today_requests != null">{{ quota.today_requests }} req</span>
      <span v-if="quota?.today_tokens != null" class="text-slate-500 dark:text-slate-400">
        {{ formatCompactTokens(quota.today_tokens) }}
      </span>
      <span v-if="quota?.today_cost != null" class="text-emerald-600 dark:text-emerald-400">
        {{ formatCostUsd(quota.today_cost) }}
      </span>
    </div>

    <!-- 5h bar -->
    <div class="flex items-center gap-1.5 text-[11px] tabular-nums">
      <span
        class="inline-flex items-center justify-center px-1 py-0.2 rounded text-[10px] font-semibold bg-indigo-50 text-indigo-600 dark:bg-indigo-950/60 dark:text-indigo-300 w-6 shrink-0"
      >
        5h
      </span>
      <div class="w-12 h-1.5 rounded-full bg-slate-100 dark:bg-slate-800 overflow-hidden shrink-0">
        <div
          class="h-full rounded-full transition-all duration-300"
          :class="barColorClass(pct5h)"
          :style="{ width: `${pct5h ?? 0}%` }"
        />
      </div>
      <span class="text-slate-700 dark:text-slate-200 font-medium w-7 text-right shrink-0">
        {{ pct5h != null ? `${pct5h}%` : '-' }}
      </span>
      <span v-if="reset5h" class="text-[10.5px] text-slate-400 dark:text-slate-500 truncate">
        {{ reset5h }}
      </span>
    </div>

    <!-- 7d bar -->
    <div class="flex items-center gap-1.5 text-[11px] tabular-nums">
      <span
        class="inline-flex items-center justify-center px-1 py-0.2 rounded text-[10px] font-semibold bg-emerald-50 text-emerald-600 dark:bg-emerald-950/60 dark:text-emerald-300 w-6 shrink-0"
      >
        7d
      </span>
      <div class="w-12 h-1.5 rounded-full bg-slate-100 dark:bg-slate-800 overflow-hidden shrink-0">
        <div
          class="h-full rounded-full transition-all duration-300"
          :class="barColorClass(pct7d)"
          :style="{ width: `${pct7d ?? 0}%` }"
        />
      </div>
      <span class="text-slate-700 dark:text-slate-200 font-medium w-7 text-right shrink-0">
        {{ pct7d != null ? `${pct7d}%` : '-' }}
      </span>
      <span v-if="reset7d" class="text-[10.5px] text-slate-400 dark:text-slate-500 truncate">
        {{ reset7d }}
      </span>
    </div>

    <!-- Footer updated timestamp + refresh -->
    <div class="flex items-center gap-1.5 pt-0.5 text-[10px] text-slate-400 dark:text-slate-500 tabular-nums">
      <span>更新 {{ formatTimeShort(quota?.updated_at) }}</span>
      <button
        type="button"
        title="刷新该账号额度"
        class="p-0.5 rounded hover:bg-emerald-50 dark:hover:bg-emerald-950/40 text-slate-400 hover:text-emerald-600 dark:hover:text-emerald-400 transition-colors"
        :disabled="refreshing"
        @click.stop="emit('refresh')"
      >
        <RefreshCw class="w-3 h-3" :class="{ 'animate-spin text-emerald-500': refreshing }" />
      </button>
    </div>
  </div>
</template>
