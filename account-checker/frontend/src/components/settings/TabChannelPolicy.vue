<script setup lang="ts">
import type { ChannelPolicy, StrategyConfig } from '@/types'
import { getPlatformMeta } from '@/utils/format'

const props = defineProps<{
  policies: ChannelPolicy[]
  strategies: StrategyConfig[]
}>()

const emit = defineEmits<{
  (e: 'update:policies', value: ChannelPolicy[]): void
}>()

function updatePolicy(idx: number, patch: Partial<ChannelPolicy>) {
  const next = props.policies.map((p, i) => (i === idx ? { ...p, ...patch } : p))
  emit('update:policies', next)
}
</script>

<template>
  <div class="space-y-4">
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">通道策略</h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          为每个 Sub2API 分组（通道）绑定默认检测策略。未单独配置的账号将自动继承所属分组策略。
        </p>
      </div>
      <span class="shrink-0 rounded-full bg-emerald-50 dark:bg-emerald-950/50 border border-emerald-200/70 dark:border-emerald-800/60 px-2.5 py-0.5 text-[11px] font-medium text-emerald-700 dark:text-emerald-300 tabular-nums">
        已启用 {{ policies.filter((p) => p.enabled).length }} / {{ policies.length }}
      </span>
    </div>

    <div
      v-if="policies.length === 0"
      class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 py-10 text-center text-xs text-slate-400"
    >
      暂无同步到 Sub2API 分组，请确认后台已正确配置 Admin API Key 并连接至 Sub2API。
    </div>

    <div v-else class="overflow-hidden rounded-xl border border-slate-200/90 dark:border-slate-700/80">
      <table class="w-full text-left text-xs">
        <thead class="bg-slate-50/90 dark:bg-slate-800/70 text-[11px] font-semibold text-slate-500 dark:text-slate-400 border-b border-slate-200/80 dark:border-slate-700/80">
          <tr>
            <th class="px-4 py-2.5">分组名称</th>
            <th class="px-3 py-2.5">平台</th>
            <th class="px-3 py-2.5">绑定策略</th>
            <th class="px-4 py-2.5 text-right">自动检测</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-slate-100 dark:divide-slate-800 bg-white dark:bg-slate-900/60">
          <tr
            v-for="(policy, idx) in policies"
            :key="policy.group_id"
            class="hover:bg-slate-50/60 dark:hover:bg-slate-800/40 transition-colors"
          >
            <td class="px-4 py-3 font-medium text-slate-800 dark:text-slate-100">
              <div class="flex items-center gap-2">
                <span>{{ policy.group_name }}</span>
                <span class="text-[10.5px] text-slate-400 font-mono">#{{ policy.group_id }}</span>
              </div>
            </td>
            <td class="px-3 py-3">
              <span
                class="inline-flex items-center rounded-md border px-2 py-0.5 text-[11px] font-medium"
                :class="getPlatformMeta(policy.platform).badgeClass"
              >
                {{ getPlatformMeta(policy.platform).label }}
              </span>
            </td>
            <td class="px-3 py-3">
              <select
                class="select-base min-w-[180px]"
                :value="policy.strategy_id || ''"
                @change="updatePolicy(idx, { strategy_id: ($event.target as HTMLSelectElement).value || null })"
              >
                <option value="">不绑定策略</option>
                <option v-for="st in strategies" :key="st.id" :value="st.id">
                  {{ st.name }} ({{ st.min_interval_min }}-{{ st.max_interval_min }}分)
                </option>
              </select>
            </td>
            <td class="px-4 py-3 text-right">
              <button
                type="button"
                role="switch"
                :aria-checked="policy.enabled"
                class="relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 focus:outline-none"
                :class="policy.enabled ? 'bg-emerald-500' : 'bg-slate-200 dark:bg-slate-700'"
                @click="updatePolicy(idx, { enabled: !policy.enabled })"
              >
                <span
                  class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
                  :class="policy.enabled ? 'translate-x-4' : 'translate-x-0'"
                />
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
