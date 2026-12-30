<script setup lang="ts">
import { computed, ref } from 'vue'
import { AlertTriangle, Loader2, Play, ShieldAlert, ShieldCheck, SlidersHorizontal } from 'lucide-vue-next'
import type { BatchAccountAction, DashboardAccount, DashboardGroup, StrategyConfig } from '@/types'
import { api } from '@/api'
import { getHealthMeta, getPlatformMeta } from '@/utils/format'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  accounts: DashboardAccount[]
  groups: DashboardGroup[]
  strategies: StrategyConfig[]
}>()

const emit = defineEmits<{
  (e: 'changed'): void
}>()

const toast = useToast()

const filterGroupId = ref<string>('')
const filterPlatform = ref<string>('')
const keyword = ref('')
const selectedIds = ref<number[]>([])

const batchMode = ref<'' | 'auto' | 'manual' | 'skip'>('')
const batchStrategy = ref<string>('__unchanged__')
const busyAction = ref<string>('')

const filteredAccounts = computed(() => {
  return props.accounts.filter((acc) => {
    if (filterPlatform.value && acc.platform.toLowerCase() !== filterPlatform.value.toLowerCase()) {
      return false
    }
    if (filterGroupId.value) {
      const gid = Number(filterGroupId.value)
      if (!acc.groups.some((g) => g.id === gid)) return false
    }
    if (keyword.value.trim()) {
      const q = keyword.value.trim().toLowerCase()
      const hit =
        acc.name.toLowerCase().includes(q) ||
        (acc.email || '').toLowerCase().includes(q) ||
        String(acc.id).includes(q)
      if (!hit) return false
    }
    return true
  })
})

const uniquePlatforms = computed(() => {
  const set = new Set<string>()
  for (const a of props.accounts) set.add(a.platform)
  return Array.from(set)
})

function toggleId(id: number) {
  if (selectedIds.value.includes(id)) {
    selectedIds.value = selectedIds.value.filter((x) => x !== id)
  } else {
    selectedIds.value = [...selectedIds.value, id]
  }
}

function selectAllFiltered() {
  const set = new Set(selectedIds.value)
  for (const a of filteredAccounts.value) set.add(a.id)
  selectedIds.value = Array.from(set)
}

function invertFiltered() {
  const set = new Set(selectedIds.value)
  for (const a of filteredAccounts.value) {
    if (set.has(a.id)) set.delete(a.id)
    else set.add(a.id)
  }
  selectedIds.value = Array.from(set)
}

function clearSelection() {
  selectedIds.value = []
}

async function applyBatchConfig() {
  if (selectedIds.value.length === 0) {
    toast.warning('请先勾选需要操作的账号')
    return
  }
  if (!batchMode.value && batchStrategy.value === '__unchanged__') {
    toast.warning('请至少选择一项要批量修改的设置（模式或策略）')
    return
  }
  busyAction.value = 'config'
  try {
    await api.batchAccountSettings({
      account_ids: selectedIds.value,
      mode: batchMode.value || undefined,
      strategy_id:
        batchStrategy.value === '__unchanged__'
          ? undefined
          : batchStrategy.value === '__follow__'
            ? null
            : batchStrategy.value
    })
    toast.success('批量配置已生效', `已更新 ${selectedIds.value.length} 个账号`)
    emit('changed')
  } catch (err) {
    toast.error('批量设置失败', err instanceof Error ? err.message : undefined)
  } finally {
    busyAction.value = ''
  }
}

async function runBatchAction(action: BatchAccountAction, label: string) {
  if (selectedIds.value.length === 0) {
    toast.warning('请先勾选需要操作的账号')
    return
  }
  busyAction.value = action
  try {
    await api.batchAccountSettings({
      account_ids: selectedIds.value,
      action
    })
    toast.success(`批量${label}已提交`, `作用于 ${selectedIds.value.length} 个账号`)
    emit('changed')
  } catch (err) {
    toast.error(`批量${label}失败`, err instanceof Error ? err.message : undefined)
  } finally {
    busyAction.value = ''
  }
}
</script>

<template>
  <div class="space-y-4">
    <div>
      <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">批量设置与操作</h3>
      <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
        按分组或平台快速筛选多选账号，批量修改检测模式、策略绑定，或批量触发检测、隔离与恢复（即时生效）。
      </p>
    </div>

    <!-- Filter bar -->
    <div class="flex flex-wrap items-center gap-2">
      <input
        v-model="keyword"
        type="text"
        class="input-base w-44"
        placeholder="过滤名称 / ID..."
      />
      <select v-model="filterGroupId" class="select-base">
        <option value="">全部分组</option>
        <option v-for="g in groups" :key="g.id" :value="String(g.id)">
          {{ g.name }} ({{ g.account_count }})
        </option>
      </select>
      <select v-model="filterPlatform" class="select-base">
        <option value="">全部平台</option>
        <option v-for="p in uniquePlatforms" :key="p" :value="p">{{ getPlatformMeta(p).label }}</option>
      </select>

      <div class="ml-auto flex items-center gap-1.5 text-xs">
        <button type="button" class="btn-outline py-1 px-2" @click="selectAllFiltered">全选当前</button>
        <button type="button" class="btn-outline py-1 px-2" @click="invertFiltered">反选</button>
        <button type="button" class="btn-outline py-1 px-2" @click="clearSelection">清空</button>
      </div>
    </div>

    <!-- Account checklist -->
    <div class="max-h-56 overflow-y-auto rounded-xl border border-slate-200/90 dark:border-slate-700/80 divide-y divide-slate-100 dark:divide-slate-800 bg-white dark:bg-slate-900/50">
      <div
        v-if="filteredAccounts.length === 0"
        class="py-8 text-center text-xs text-slate-400"
      >
        没有匹配的账号
      </div>
      <label
        v-for="acc in filteredAccounts"
        :key="acc.id"
        class="flex items-center gap-3 px-3.5 py-2 hover:bg-slate-50/70 dark:hover:bg-slate-800/50 cursor-pointer text-xs"
      >
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
          :checked="selectedIds.includes(acc.id)"
          @change="toggleId(acc.id)"
        />
        <span class="font-mono text-[11px] text-slate-400 w-10 shrink-0">#{{ acc.id }}</span>
        <span class="font-medium text-slate-800 dark:text-slate-100 truncate flex-1">{{ acc.name }}</span>
        <span
          class="rounded px-1.5 py-0.5 text-[10px] border shrink-0"
          :class="getPlatformMeta(acc.platform).badgeClass"
        >
          {{ getPlatformMeta(acc.platform).label }}
        </span>
        <span class="text-[11px] text-slate-500 dark:text-slate-400 w-14 text-center shrink-0">
          {{ acc.checker.mode === 'auto' ? '自动' : acc.checker.mode === 'manual' ? '手动' : '跳过' }}
        </span>
        <span
          class="text-[11px] font-medium w-16 text-right shrink-0"
          :class="getHealthMeta(acc.checker.health_state).textClass"
        >
          {{ getHealthMeta(acc.checker.health_state).label }}
        </span>
      </label>
    </div>

    <!-- Batch action panel -->
    <div class="rounded-xl border border-emerald-200/70 dark:border-emerald-900/60 bg-emerald-50/40 dark:bg-emerald-950/20 p-4 space-y-3">
      <div class="flex items-center justify-between text-xs">
        <span class="font-semibold text-slate-800 dark:text-slate-100">
          已勾选 <span class="text-emerald-600 dark:text-emerald-400 font-bold tabular-nums">{{ selectedIds.length }}</span> 个账号
        </span>
        <span class="text-[11px] text-slate-400">以下批量操作将立即提交至后端生效</span>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-3 gap-2.5">
        <select v-model="batchMode" class="select-base py-2">
          <option value="">检测模式：不修改</option>
          <option value="auto">设为：自动调度 (auto)</option>
          <option value="manual">设为：仅手动检测 (manual)</option>
          <option value="skip">设为：跳过检测 (skip)</option>
        </select>

        <select v-model="batchStrategy" class="select-base py-2">
          <option value="__unchanged__">绑定策略：不修改</option>
          <option value="__follow__">恢复为：跟随所属通道</option>
          <option v-for="st in strategies" :key="st.id" :value="st.id">
            独立绑定：{{ st.name }}
          </option>
        </select>

        <button
          type="button"
          class="btn-primary py-2"
          :disabled="Boolean(busyAction) || selectedIds.length === 0"
          @click="applyBatchConfig"
        >
          <Loader2 v-if="busyAction === 'config'" class="w-3.5 h-3.5 animate-spin" />
          <SlidersHorizontal v-else class="w-3.5 h-3.5" />
          应用模式 / 策略
        </button>
      </div>

      <div class="flex flex-wrap items-center gap-2 pt-1 border-t border-emerald-200/50 dark:border-emerald-900/50">
        <button
          type="button"
          class="btn-outline"
          :disabled="Boolean(busyAction) || selectedIds.length === 0"
          @click="runBatchAction('probe', '立即检测')"
        >
          <Loader2 v-if="busyAction === 'probe'" class="w-3.5 h-3.5 animate-spin" />
          <Play v-else class="w-3.5 h-3.5 text-emerald-500" />
          批量立即检测
        </button>

        <button
          type="button"
          class="btn-outline text-emerald-700 dark:text-emerald-300"
          :disabled="Boolean(busyAction) || selectedIds.length === 0"
          @click="runBatchAction('release', '解除隔离 / 恢复原分组')"
        >
          <Loader2 v-if="busyAction === 'release'" class="w-3.5 h-3.5 animate-spin" />
          <ShieldCheck v-else class="w-3.5 h-3.5 text-emerald-500" />
          批量解除隔离并恢复
        </button>

        <button
          type="button"
          class="btn-outline text-amber-700 dark:text-amber-300 hover:border-amber-300 hover:bg-amber-50/60"
          :disabled="Boolean(busyAction) || selectedIds.length === 0"
          @click="runBatchAction('minor_degrade', '移入微降智')"
        >
          <Loader2 v-if="busyAction === 'minor_degrade'" class="w-3.5 h-3.5 animate-spin" />
          <AlertTriangle v-else class="w-3.5 h-3.5 text-[#d97706]" />
          批量移入微降智
        </button>

        <button
          type="button"
          class="btn-outline text-red-600 dark:text-red-400 hover:border-red-300 hover:bg-red-50/50"
          :disabled="Boolean(busyAction) || selectedIds.length === 0"
          @click="runBatchAction('quarantine', '强制降智隔离')"
        >
          <Loader2 v-if="busyAction === 'quarantine'" class="w-3.5 h-3.5 animate-spin" />
          <ShieldAlert v-else class="w-3.5 h-3.5 text-red-500" />
          批量强制降智隔离
        </button>
      </div>
    </div>
  </div>
</template>
