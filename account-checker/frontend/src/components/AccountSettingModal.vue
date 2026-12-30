<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  AlertTriangle,
  Calendar,
  Crown,
  HeartPulse,
  Loader2,
  PauseCircle,
  PlayCircle,
  RotateCcw,
  ShieldAlert,
  ShieldCheck,
  X
} from 'lucide-vue-next'
import type {
  AccountCheckerMode,
  AccountProUpgradeInfo,
  AccountSettingsUpdate,
  DashboardAccount,
  DashboardGroup,
  StrategyConfig
} from '@/types'
import { api } from '@/api'
import {
  formatCooldownRemaining,
  formatDateTime,
  formatProCleanDuration,
  formatProTargetTierLabel,
  formatProTierLabel,
  formatQuotaGuardRemaining,
  getHealthMeta,
  getProUpgradeStatusLabel
} from '@/utils/format'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  open: boolean
  account: DashboardAccount | null
  groups: DashboardGroup[]
  nowMs: number
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'updated'): void
}>()

const toast = useToast()

const strategies = ref<StrategyConfig[]>([])
const mode = ref<AccountCheckerMode>('auto')
const strategyId = ref<string>('')
const customModel = ref('')
const notesOverride = ref('')
const proBaselineAt = ref('')
const proTierOverride = ref<'' | 'plus' | 'pro100' | 'pro200' | 'pro500'>('')
const proDateInputRef = ref<HTMLInputElement | null>(null)

const proTierOptions = [
  { value: '', label: '自动识别' },
  { value: 'plus', label: 'Plus' },
  { value: 'pro100', label: 'Pro100' },
  { value: 'pro200', label: 'Pro200' },
  { value: 'pro500', label: 'Pro500' }
] as const

// Quarantine / Release state
const cooldownDays = ref(5)
const quarantineReason = ref('人工确认降智隔离')
const restoreGroups = ref(true)
const enableSchedulable = ref(true)

const saving = ref(false)
const actionBusy = ref<
  'quarantine' | 'release' | 'minor_degrade' | 'release_quota_guard' | 'keepalive' | ''
>('')

const isQuarantinedLike = computed(() => {
  const st = props.account?.checker.health_state
  return st === 'quarantined' || st === 'recovering' || st === 'manual_hold'
})

const isMinorDegraded = computed(() => {
  return props.account?.checker.health_state === 'minor_degraded'
})

const proInfo = computed(() => props.account?.pro_upgrade || null)

const showProUpgradeSection = computed(() => {
  const acc = props.account
  if (!acc) return false
  if (acc.pro_upgrade) {
    if (!acc.pro_upgrade.enabled) return false
    if (acc.pro_upgrade.status !== 'not_applicable') return true
  }
  return acc.platform.toLowerCase() === 'openai' && acc.type.toLowerCase() === 'oauth'
})

const isMaxedPro500 = computed(() => {
  if (proTierOverride.value === 'pro500') return true
  if (
    proTierOverride.value === 'plus' ||
    proTierOverride.value === 'pro100' ||
    proTierOverride.value === 'pro200'
  ) {
    return false
  }
  if (props.account?.checker.pro_tier_override === 'pro500') return false
  return proInfo.value?.status === 'already_pro'
})

const isPro100Stage = computed(() => {
  if (proTierOverride.value === 'pro100') return true
  if (proTierOverride.value !== '') return false
  if (props.account?.checker.pro_tier_override === 'pro100') return false
  return proInfo.value?.current_tier === 'pro100'
})

const proBaselineDatePickerValue = computed(() => {
  const m = proBaselineAt.value.trim().match(/^(\d{4}-\d{2}-\d{2})/)
  return m ? m[1] : ''
})

function handleProDatePick(e: Event) {
  const val = (e.target as HTMLInputElement).value
  if (val) {
    proBaselineAt.value = val
  }
}

function openProDatePicker() {
  const el = proDateInputRef.value
  if (!el) return
  if (typeof el.showPicker === 'function') {
    try {
      el.showPicker()
      return
    } catch {
      // fallback below
    }
  }
  el.focus()
  el.click()
}

function clearProBaseline() {
  proBaselineAt.value = ''
}

function proStatusBadgeClass(pu?: AccountProUpgradeInfo | null): string {
  const status = pu?.status
  const currentTier = pu?.current_tier
  const targetTier = pu?.target_tier
  if (status === 'already_pro') {
    return 'bg-gradient-to-r from-violet-900 to-purple-900 text-amber-200 border-violet-500/70 dark:from-violet-950 dark:to-purple-950 dark:text-amber-200 dark:border-violet-700'
  }
  if (status === 'eligible' && targetTier === 'pro500') {
    return 'bg-violet-100/90 text-violet-800 border-violet-300/80 dark:bg-violet-950/60 dark:text-violet-200 dark:border-violet-700'
  }
  if (status === 'eligible' && currentTier === 'pro100') {
    return 'bg-cyan-100/90 text-cyan-800 border-cyan-300/80 dark:bg-cyan-950/60 dark:text-cyan-200 dark:border-cyan-700'
  }
  if (status === 'eligible') {
    return 'bg-emerald-100/90 text-emerald-800 border-emerald-300/80 dark:bg-emerald-950/60 dark:text-emerald-200 dark:border-emerald-700'
  }
  if (status === 'tracking' && targetTier === 'pro500') {
    return 'bg-indigo-100/90 text-indigo-800 border-indigo-200/80 dark:bg-indigo-950/60 dark:text-indigo-200 dark:border-indigo-800'
  }
  if (status === 'tracking' && currentTier === 'pro100') {
    return 'bg-cyan-100/90 text-cyan-800 border-cyan-200/80 dark:bg-cyan-950/60 dark:text-cyan-200 dark:border-cyan-800'
  }
  if (status === 'tracking') {
    return 'bg-sky-100/90 text-sky-800 border-sky-200/80 dark:bg-sky-950/60 dark:text-sky-200 dark:border-sky-800'
  }
  if (status === 'blocked') {
    return 'bg-rose-100/90 text-rose-700 border-rose-200/80 dark:bg-rose-950/60 dark:text-rose-300 dark:border-rose-800'
  }
  return 'bg-slate-100 text-slate-600 border-slate-200 dark:bg-slate-800 dark:text-slate-300 dark:border-slate-700'
}

function proTierOptionActiveClass(val: '' | 'plus' | 'pro100' | 'pro200' | 'pro500'): string {
  if (val === 'pro500') {
    return 'border-violet-500 bg-violet-50 text-violet-700 dark:bg-violet-950/60 dark:text-violet-200 shadow-sm'
  }
  if (val === 'pro200') {
    return 'border-indigo-500 bg-indigo-50 text-indigo-700 dark:bg-indigo-950/60 dark:text-indigo-200 shadow-sm'
  }
  if (val === 'pro100') {
    return 'border-cyan-500 bg-cyan-50 text-cyan-700 dark:bg-cyan-950/60 dark:text-cyan-200 shadow-sm'
  }
  if (val === 'plus') {
    return 'border-sky-500 bg-sky-50 text-sky-700 dark:bg-sky-950/60 dark:text-sky-200 shadow-sm'
  }
  return 'border-emerald-500 bg-emerald-50 text-emerald-700 dark:bg-emerald-950/50 dark:text-emerald-300 shadow-sm'
}

const originalGroupNames = computed(() => {
  const ids = props.account?.original_group_ids || []
  if (ids.length === 0) return []
  const map = new Map(props.groups.map((g) => [g.id, g.name]))
  return ids.map((id) => map.get(id) || `分组 #${id}`)
})

watch(
  () => [props.open, props.account?.id] as const,
  async ([isOpen]) => {
    if (isOpen && props.account) {
      mode.value = props.account.checker.mode || 'auto'
      strategyId.value =
        props.account.checker.strategy_source === 'account'
          ? props.account.checker.strategy_id || ''
          : ''
      customModel.value = props.account.checker.custom_model || ''
      notesOverride.value = props.account.checker.notes_override || ''
      proBaselineAt.value = props.account.checker.pro_baseline_at || ''
      const rawTier = props.account.checker.pro_tier_override
      proTierOverride.value =
        rawTier === 'plus' || rawTier === 'pro100' || rawTier === 'pro200' || rawTier === 'pro500'
          ? rawTier
          : ''
      cooldownDays.value = 5
      quarantineReason.value = ''
      restoreGroups.value = true
      enableSchedulable.value = true

      try {
        const s = await api.getSettings()
        strategies.value = s.strategies || []
      } catch {
        strategies.value = []
      }
    }
  },
  { immediate: true }
)

async function saveSettings() {
  if (!props.account) return
  saving.value = true
  try {
    const payload: AccountSettingsUpdate = {
      mode: mode.value,
      strategy_id: strategyId.value || null,
      custom_model: customModel.value.trim() || null,
      notes_override: notesOverride.value.trim() || null
    }
    if (showProUpgradeSection.value) {
      payload.pro_tier_override = proTierOverride.value || null
      if (!isMaxedPro500.value) {
        payload.pro_baseline_at = proBaselineAt.value.trim() || null
      }
    }
    await api.updateAccountSettings(props.account.id, payload)
    toast.success('账号设置已保存', `#${props.account.id} ${props.account.name}`)
    emit('updated')
    emit('close')
  } catch (err) {
    toast.error('保存账号设置失败', err instanceof Error ? err.message : undefined)
  } finally {
    saving.value = false
  }
}

async function handleQuarantine() {
  if (!props.account) return
  actionBusy.value = 'quarantine'
  try {
    const defaultReason = isMinorDegraded.value ? '微降智人工确认转入降智隔离' : '人工确认降智隔离'
    await api.quarantineAccount(props.account.id, {
      reason: quarantineReason.value.trim() || defaultReason,
      cooldown_days: Math.max(0.1, Number(cooldownDays.value) || 5)
    })
    toast.warning('已执行降智隔离', `已停单并移入隔离分组，冷却 ${cooldownDays.value} 天`)
    emit('updated')
    emit('close')
  } catch (err) {
    toast.error('隔离操作失败', err instanceof Error ? err.message : undefined)
  } finally {
    actionBusy.value = ''
  }
}

async function handleMinorDegrade() {
  if (!props.account) return
  actionBusy.value = 'minor_degrade'
  try {
    await api.minorDegradeAccount(
      props.account.id,
      quarantineReason.value.trim() || '人工移入微降智观察'
    )
    toast.warning('已移入微降智观察', `账号 #${props.account.id} 已转入微降智并排程糖果复测`)
    emit('updated')
    emit('close')
  } catch (err) {
    toast.error('移入微降智失败', err instanceof Error ? err.message : undefined)
  } finally {
    actionBusy.value = ''
  }
}

async function handleReleaseQuotaGuard() {
  if (!props.account) return
  actionBusy.value = 'release_quota_guard'
  try {
    const res = await api.releaseQuotaGuard(props.account.id, true)
    toast.success(
      '已解除额度休眠',
      res.schedulable_enabled
        ? `账号 #${props.account.id} 已恢复接单调度，本周期内暂不重复暂停`
        : `账号 #${props.account.id} 额度休眠标记已清除（当前处于隔离/异常状态，调度保持关闭）`
    )
    emit('updated')
    emit('close')
  } catch (err) {
    toast.error('解除额度休眠失败', err instanceof Error ? err.message : undefined)
  } finally {
    actionBusy.value = ''
  }
}

async function handleRelease() {
  if (!props.account) return
  actionBusy.value = 'release'
  try {
    await api.releaseAccount(props.account.id, {
      restore_groups: restoreGroups.value,
      enable_schedulable: enableSchedulable.value
    })
    toast.success(
      isMinorDegraded.value ? '已恢复原分组' : '已解除隔离并恢复',
      `账号 #${props.account.id} 已恢复正常状态`
    )
    emit('updated')
    emit('close')
  } catch (err) {
    toast.error('恢复原分组失败', err instanceof Error ? err.message : undefined)
  } finally {
    actionBusy.value = ''
  }
}

async function handleKeepaliveNow() {
  if (!props.account) return
  actionBusy.value = 'keepalive'
  try {
    const res = await api.triggerAccountKeepalive(props.account.id, { force: true })
    if (res.ok) {
      const passiveNote = res.result.passive_signal
        ? res.result.passive_signal.degraded
          ? ` · 被动信号：疑似降智 (${res.result.passive_signal.reason})`
          : ` · 被动信号：正常`
        : ''
      toast.success(
        `#${props.account.id} 保活对话成功`,
        `耗时 ${res.result.latency_ms ?? 0}ms${passiveNote}`
      )
    } else {
      toast.warning(
        `#${props.account.id} 保活未完成 (${res.result.status})`,
        res.result.error_detail || '未延长隔离冷却期'
      )
    }
    emit('updated')
  } catch (err) {
    toast.error('触发保活失败', err instanceof Error ? err.message : undefined)
  } finally {
    actionBusy.value = ''
  }
}
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open && account"
        class="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/45 dark:bg-black/70 backdrop-blur-[2px] p-4"
        @click.self="emit('close')"
      >
        <div class="w-full max-w-lg rounded-2xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
          <!-- Header -->
          <div class="flex items-start justify-between gap-3 px-5 py-4 border-b border-slate-200/80 dark:border-slate-800">
            <div class="min-w-0">
              <div class="flex items-center gap-2">
                <span class="font-mono text-xs text-slate-400">#{{ account.id }}</span>
                <h3 class="text-sm font-bold text-slate-900 dark:text-white truncate">
                  单账号检测设置
                </h3>
              </div>
              <p class="text-xs text-slate-500 dark:text-slate-400 truncate mt-0.5">
                {{ account.name }} <span v-if="account.email">({{ account.email }})</span>
              </p>
            </div>
            <button
              type="button"
              class="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800"
              @click="emit('close')"
            >
              <X class="w-4 h-4" />
            </button>
          </div>

          <div class="p-5 space-y-5 max-h-[74vh] overflow-y-auto">
            <!-- Quota Guard Paused Indigo Card -->
            <div
              v-if="account.checker.quota_guard_paused"
              class="rounded-xl border border-indigo-200/90 dark:border-indigo-800/70 bg-indigo-50/70 dark:bg-indigo-950/30 p-4 space-y-3"
            >
              <div class="flex items-start justify-between gap-2">
                <div class="flex items-center gap-2">
                  <PauseCircle class="w-4 h-4 text-indigo-600 dark:text-indigo-400 shrink-0" />
                  <span class="text-xs font-bold text-indigo-900 dark:text-indigo-200">
                    当前处于「额度软上限休眠保护」状态
                  </span>
                </div>
                <span class="rounded-full bg-indigo-100 dark:bg-indigo-900/70 text-indigo-800 dark:text-indigo-200 px-2 py-0.5 text-[10.5px] font-semibold tabular-nums shrink-0">
                  {{
                    account.checker.quota_guard_type === '7d'
                      ? '7d 窗口'
                      : account.checker.quota_guard_type === '5h'
                        ? '5h 窗口'
                        : '额度窗口'
                  }}{{
                    account.checker.quota_guard_resume_at
                      ? ` · ${formatQuotaGuardRemaining(account.checker.quota_guard_resume_at, nowMs)}`
                      : ''
                  }}
                </span>
              </div>

              <div class="text-[11px] text-slate-700 dark:text-slate-300 space-y-1">
                <div>
                  <span class="text-slate-500 dark:text-slate-400">保护类型：</span>
                  <span class="font-semibold text-indigo-700 dark:text-indigo-300">
                    {{
                      account.checker.quota_guard_type === '7d'
                        ? '7 天额度软上限 (7d)'
                        : account.checker.quota_guard_type === '5h'
                          ? '5 小时额度软上限 (5h)'
                          : '额度软上限保护'
                    }}
                  </span>
                  <span
                    v-if="account.checker.quota_guard_triggered_percent != null"
                    class="ml-1.5 font-mono text-indigo-600 dark:text-indigo-400 tabular-nums"
                  >
                    (触发水位 {{ account.checker.quota_guard_triggered_percent }}%)
                  </span>
                </div>
                <div v-if="account.checker.quota_guard_reason">
                  <span class="text-slate-500 dark:text-slate-400">休眠原因：</span>
                  {{ account.checker.quota_guard_reason }}
                </div>
                <div v-if="account.checker.quota_guard_paused_at">
                  <span class="text-slate-500 dark:text-slate-400">休眠开始时间：</span>
                  <span class="font-mono tabular-nums">{{ formatDateTime(account.checker.quota_guard_paused_at) }}</span>
                </div>
                <div v-if="account.checker.quota_guard_resume_at">
                  <span class="text-slate-500 dark:text-slate-400">预计自动恢复：</span>
                  <span class="font-mono tabular-nums text-indigo-700 dark:text-indigo-300 font-medium">
                    {{ formatDateTime(account.checker.quota_guard_resume_at) }}
                  </span>
                </div>
              </div>

              <button
                type="button"
                class="inline-flex items-center justify-center gap-1.5 w-full rounded-lg bg-indigo-600 hover:bg-indigo-700 active:bg-indigo-800 px-3.5 py-2 text-xs font-semibold text-white shadow-sm shadow-indigo-500/20 transition-all disabled:opacity-50"
                :disabled="Boolean(actionBusy)"
                @click="handleReleaseQuotaGuard"
              >
                <Loader2 v-if="actionBusy === 'release_quota_guard'" class="w-3.5 h-3.5 animate-spin" />
                <PlayCircle v-else class="w-3.5 h-3.5" />
                立即解除额度休眠
              </button>
            </div>

            <!-- Quarantine / Release Highlight Card -->
            <div
              v-if="isQuarantinedLike"
              class="rounded-xl border border-emerald-200 dark:border-emerald-800/70 bg-emerald-50/60 dark:bg-emerald-950/25 p-4 space-y-3"
            >
              <div class="flex items-start justify-between gap-2">
                <div class="flex items-center gap-2">
                  <ShieldCheck class="w-4 h-4 text-emerald-600 dark:text-emerald-400 shrink-0" />
                  <span class="text-xs font-bold text-emerald-800 dark:text-emerald-200">
                    当前处于「{{ getHealthMeta(account.checker.health_state).label }}」状态
                  </span>
                </div>
                <span
                  v-if="account.checker.quarantine_until"
                  class="rounded-full bg-amber-100 dark:bg-amber-900/60 text-amber-800 dark:text-amber-200 px-2 py-0.5 text-[10.5px] font-semibold tabular-nums"
                >
                  {{ formatCooldownRemaining(account.checker.quarantine_until, nowMs) }}
                </span>
              </div>

              <div class="text-[11px] text-slate-600 dark:text-slate-300 space-y-1">
                <div v-if="account.checker.quarantine_reason">
                  <span class="text-slate-400">隔离原因：</span>{{ account.checker.quarantine_reason }}
                </div>
                <div v-if="account.checker.quarantine_until">
                  <span class="text-slate-400">预计自动复测：</span>{{ formatDateTime(account.checker.quarantine_until) }}
                </div>
                <div>
                  <span class="text-slate-400">已记录的原分组：</span>
                  <span v-if="originalGroupNames.length > 0" class="font-medium text-emerald-700 dark:text-emerald-300">
                    {{ originalGroupNames.join('、') }}
                  </span>
                  <span v-else class="text-slate-400">未记录（保持现状）</span>
                </div>
                <div
                  v-if="account.checker.isolation_proxy_applied"
                  class="text-sky-700 dark:text-sky-300 font-medium"
                >
                  隔离代理防连坐已生效（原代理 PID=#{{ account.checker.original_proxy_id ?? '无' }}，恢复原分组时自动切回）
                </div>
                <div
                  v-if="
                    account.checker.health_state === 'quarantined' &&
                    account.platform.toLowerCase() === 'openai' &&
                    account.type.toLowerCase() === 'oauth'
                  "
                  class="text-teal-700 dark:text-teal-300"
                >
                  <span class="text-slate-400">隔离期保活：</span>
                  今日 {{ account.checker.keepalive_daily_count || 0 }} 次 · 累计 {{ account.checker.keepalive_total_count || 0 }} 次
                  <span v-if="account.checker.last_keepalive_at" class="font-mono text-[10.5px] text-slate-400">
                    （上次 {{ formatDateTime(account.checker.last_keepalive_at) }}）
                  </span>
                </div>
              </div>

              <div class="flex flex-wrap items-center gap-4 text-xs text-slate-700 dark:text-slate-200 pt-1">
                <label class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input v-model="restoreGroups" type="checkbox" class="rounded border-slate-300 text-emerald-500" />
                  恢复原分组与备注
                </label>
                <label class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input v-model="enableSchedulable" type="checkbox" class="rounded border-slate-300 text-emerald-500" />
                  恢复开启接单调度
                </label>
              </div>

              <div class="flex flex-wrap gap-2">
                <button
                  type="button"
                  class="btn-primary flex-1 py-2"
                  :disabled="Boolean(actionBusy)"
                  @click="handleRelease"
                >
                  <Loader2 v-if="actionBusy === 'release'" class="w-3.5 h-3.5 animate-spin" />
                  <ShieldCheck v-else class="w-3.5 h-3.5" />
                  提前解除隔离并恢复
                </button>
                <button
                  v-if="
                    account.checker.health_state === 'quarantined' &&
                    account.platform.toLowerCase() === 'openai' &&
                    account.type.toLowerCase() === 'oauth'
                  "
                  type="button"
                  class="inline-flex items-center justify-center gap-1.5 rounded-lg border border-teal-300 dark:border-teal-700 bg-teal-50 hover:bg-teal-100 dark:bg-teal-950/60 dark:hover:bg-teal-950 px-3 py-2 text-xs font-semibold text-teal-700 dark:text-teal-300 transition-colors disabled:opacity-50"
                  :disabled="Boolean(actionBusy)"
                  title="手动发送 1 轮轻量保活对话（不开启调度，不延长冷却期）"
                  @click="handleKeepaliveNow"
                >
                  <Loader2 v-if="actionBusy === 'keepalive'" class="w-3.5 h-3.5 animate-spin" />
                  <HeartPulse v-else class="w-3.5 h-3.5" />
                  立即保活 1 次
                </button>
              </div>
            </div>

            <!-- Minor Degraded Amber Status Card -->
            <div
              v-else-if="isMinorDegraded"
              class="rounded-xl border border-amber-300/90 dark:border-amber-700/70 bg-amber-50/70 dark:bg-amber-950/25 p-4 space-y-3"
            >
              <div class="flex items-start justify-between gap-2">
                <div class="flex items-center gap-2">
                  <AlertTriangle class="w-4 h-4 text-[#d97706] dark:text-amber-400 shrink-0" />
                  <span class="text-xs font-bold text-amber-900 dark:text-amber-200">
                    当前处于「微降智」观察状态
                  </span>
                </div>
                <span
                  class="rounded-full px-2 py-0.5 text-[10.5px] font-semibold tabular-nums shrink-0"
                  :class="
                    account.checker.minor_retest_status === 'passed_stay'
                      ? 'bg-emerald-100 dark:bg-emerald-900/60 text-emerald-800 dark:text-emerald-200'
                      : 'bg-amber-200/80 dark:bg-amber-900/70 text-amber-900 dark:text-amber-200'
                  "
                >
                  {{
                    account.checker.minor_retest_status === 'passed_stay'
                      ? '已复测正常停留'
                      : `等待糖果复测${account.checker.minor_retest_at ? ` · ${formatCooldownRemaining(account.checker.minor_retest_at, nowMs)}` : ''}`
                  }}
                </span>
              </div>

              <div class="text-[11px] text-slate-700 dark:text-slate-300 space-y-1">
                <div>
                  <span class="text-slate-500 dark:text-slate-400">复测状态：</span>
                  <span class="font-medium text-amber-800 dark:text-amber-200">
                    {{ account.checker.minor_retest_status === 'passed_stay' ? '已复测正常停留' : '等待糖果复测' }}
                  </span>
                </div>
                <div v-if="account.checker.minor_entered_at">
                  <span class="text-slate-500 dark:text-slate-400">进入微降智时间：</span>
                  <span class="font-mono tabular-nums">{{ formatDateTime(account.checker.minor_entered_at) }}</span>
                </div>
                <div v-if="account.checker.minor_retest_at">
                  <span class="text-slate-500 dark:text-slate-400">计划糖果复测：</span>
                  <span class="font-mono tabular-nums">{{ formatDateTime(account.checker.minor_retest_at) }}</span>
                </div>
                <div v-if="account.checker.minor_reason">
                  <span class="text-slate-500 dark:text-slate-400">移入原因：</span>
                  {{ account.checker.minor_reason }}
                </div>
                <div>
                  <span class="text-slate-500 dark:text-slate-400">已记录的原分组：</span>
                  <span v-if="originalGroupNames.length > 0" class="font-medium text-emerald-700 dark:text-emerald-300">
                    {{ originalGroupNames.join('、') }}
                  </span>
                  <span v-else class="text-slate-400">未记录（保持现状）</span>
                </div>
                <div
                  v-if="account.checker.isolation_proxy_applied"
                  class="text-sky-700 dark:text-sky-300 font-medium"
                >
                  隔离代理防连坐已生效（原代理 PID=#{{ account.checker.original_proxy_id ?? '无' }}，恢复原分组时自动切回）
                </div>
                <div
                  v-if="
                    account.platform.toLowerCase() === 'openai' &&
                    account.type.toLowerCase() === 'oauth'
                  "
                  class="text-teal-700 dark:text-teal-300"
                >
                  <span class="text-slate-500 dark:text-slate-400">观察期保活：</span>
                  今日 {{ account.checker.keepalive_daily_count || 0 }} 次 · 累计 {{ account.checker.keepalive_total_count || 0 }} 次
                  <span v-if="account.checker.last_keepalive_at" class="font-mono text-[10.5px] text-slate-400">
                    （上次 {{ formatDateTime(account.checker.last_keepalive_at) }}）
                  </span>
                </div>
              </div>

              <div class="flex flex-wrap items-center gap-4 text-xs text-slate-700 dark:text-slate-200 pt-0.5">
                <label class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input v-model="restoreGroups" type="checkbox" class="rounded border-slate-300 text-emerald-500" />
                  恢复原分组与备注
                </label>
                <label class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input v-model="enableSchedulable" type="checkbox" class="rounded border-slate-300 text-emerald-500" />
                  恢复开启接单调度
                </label>
              </div>

              <div class="grid grid-cols-2 gap-2.5 pt-0.5">
                <button
                  type="button"
                  class="btn-primary py-2"
                  :disabled="Boolean(actionBusy)"
                  @click="handleRelease"
                >
                  <Loader2 v-if="actionBusy === 'release'" class="w-3.5 h-3.5 animate-spin" />
                  <ShieldCheck v-else class="w-3.5 h-3.5" />
                  恢复原分组
                </button>
                <button
                  type="button"
                  class="inline-flex items-center justify-center gap-1.5 rounded-lg bg-rose-500 hover:bg-rose-600 px-3 py-2 text-xs font-semibold text-white shadow-sm transition-colors disabled:opacity-50"
                  :disabled="Boolean(actionBusy)"
                  @click="handleQuarantine"
                >
                  <Loader2 v-if="actionBusy === 'quarantine'" class="w-3.5 h-3.5 animate-spin" />
                  <ShieldAlert v-else class="w-3.5 h-3.5" />
                  转入降智隔离
                </button>
              </div>
              <button
                v-if="
                  account.platform.toLowerCase() === 'openai' &&
                  account.type.toLowerCase() === 'oauth'
                "
                type="button"
                class="inline-flex items-center justify-center gap-1.5 w-full rounded-lg border border-teal-300 dark:border-teal-700 bg-teal-50 hover:bg-teal-100 dark:bg-teal-950/60 dark:hover:bg-teal-950 px-3 py-2 text-xs font-semibold text-teal-700 dark:text-teal-300 transition-colors disabled:opacity-50"
                :disabled="Boolean(actionBusy)"
                title="手动发送 1 轮轻量保活对话（不开启调度，不改变观察状态）"
                @click="handleKeepaliveNow"
              >
                <Loader2 v-if="actionBusy === 'keepalive'" class="w-3.5 h-3.5 animate-spin" />
                <HeartPulse v-else class="w-3.5 h-3.5" />
                立即保活 1 次
              </button>
            </div>

            <!-- Manual Quarantine / Minor Degrade Card -->
            <div
              v-else
              class="rounded-xl border border-rose-200/90 dark:border-rose-900/60 bg-rose-50/50 dark:bg-rose-950/20 p-4 space-y-3"
            >
              <div class="flex items-center justify-between gap-2">
                <div class="flex items-center gap-2 text-xs font-bold text-rose-700 dark:text-rose-300">
                  <ShieldAlert class="w-4 h-4 shrink-0" />
                  手动处置（降智隔离 / 微降智观察）
                </div>
                <span
                  v-if="account.checker.consecutive_503 > 0 || account.checker.health_state === 'upstream_503'"
                  class="rounded-full bg-orange-100 dark:bg-orange-950/70 border border-orange-200 dark:border-orange-800 px-2 py-0.5 text-[10.5px] font-semibold text-orange-700 dark:text-orange-300 tabular-nums"
                >
                  连续 503: {{ account.checker.consecutive_503 }} 次
                </span>
              </div>
              <div class="grid grid-cols-3 gap-2.5">
                <div class="col-span-2">
                  <input
                    v-model="quarantineReason"
                    type="text"
                    class="input-base"
                    placeholder="操作原因备注（留空使用默认说明）"
                  />
                </div>
                <div>
                  <div class="relative">
                    <input
                      v-model.number="cooldownDays"
                      type="number"
                      min="0.1"
                      step="0.5"
                      class="input-base pr-7 tabular-nums"
                    />
                    <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">天</span>
                  </div>
                </div>
              </div>
              <div class="grid grid-cols-2 gap-2.5">
                <button
                  type="button"
                  class="inline-flex items-center justify-center gap-1.5 rounded-lg bg-[#d97706] hover:bg-amber-700 px-3 py-2 text-xs font-semibold text-white shadow-sm transition-colors disabled:opacity-50"
                  :disabled="Boolean(actionBusy)"
                  @click="handleMinorDegrade"
                >
                  <Loader2 v-if="actionBusy === 'minor_degrade'" class="w-3.5 h-3.5 animate-spin" />
                  <AlertTriangle v-else class="w-3.5 h-3.5" />
                  移入微降智
                </button>
                <button
                  type="button"
                  class="inline-flex items-center justify-center gap-1.5 rounded-lg bg-rose-500 hover:bg-rose-600 px-3 py-2 text-xs font-semibold text-white shadow-sm transition-colors disabled:opacity-50"
                  :disabled="Boolean(actionBusy)"
                  @click="handleQuarantine"
                >
                  <Loader2 v-if="actionBusy === 'quarantine'" class="w-3.5 h-3.5 animate-spin" />
                  <ShieldAlert v-else class="w-3.5 h-3.5" />
                  手动隔离 {{ cooldownDays }} 天
                </button>
              </div>
            </div>

            <!-- Standard Account Checker Override Form -->
            <div class="space-y-3.5">
              <div>
                <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1.5">
                  检测模式
                </label>
                <div class="grid grid-cols-3 gap-2">
                  <button
                    v-for="opt in [
                      { value: 'auto', label: '自动调度' },
                      { value: 'manual', label: '仅手动检测' },
                      { value: 'skip', label: '跳过检测' }
                    ] as const"
                    :key="opt.value"
                    type="button"
                    class="rounded-lg border py-2 text-xs font-medium transition-all"
                    :class="
                      mode === opt.value
                        ? 'border-emerald-500 bg-emerald-50 text-emerald-700 dark:bg-emerald-950/50 dark:text-emerald-300 shadow-sm'
                        : 'border-slate-200 dark:border-slate-700 text-slate-600 dark:text-slate-300 hover:border-slate-300'
                    "
                    @click="mode = opt.value"
                  >
                    {{ opt.label }}
                  </button>
                </div>
              </div>

              <div>
                <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
                  独立策略覆盖
                </label>
                <select v-model="strategyId" class="select-base w-full py-2">
                  <option value="">跟随所属通道默认策略</option>
                  <option v-for="st in strategies" :key="st.id" :value="st.id">
                    独立指定：{{ st.name }} ({{ st.min_interval_min }}-{{ st.max_interval_min }}分)
                  </option>
                </select>
              </div>

              <div>
                <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
                  单独探测模型覆盖（可选）
                </label>
                <input
                  v-model="customModel"
                  type="text"
                  class="input-base py-2 font-mono"
                  placeholder="留空则跟随平台默认探测模型"
                />
              </div>

              <div>
                <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
                  检测插件备注（可选）
                </label>
                <input
                  v-model="notesOverride"
                  type="text"
                  class="input-base py-2"
                  placeholder="仅记录于插件内部用于人工备忘"
                />
              </div>
            </div>

            <!-- Pro Upgrade Eligibility Calibration (HKT) -->
            <div
              v-if="showProUpgradeSection"
              class="rounded-xl border border-emerald-200/80 dark:border-emerald-800/60 bg-gradient-to-br from-emerald-50/55 via-white to-violet-50/35 dark:from-emerald-950/25 dark:via-slate-900 dark:to-violet-950/20 p-4 space-y-3"
            >
              <div class="flex items-center justify-between gap-2">
                <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800 dark:text-slate-100">
                  <Crown class="w-3.5 h-3.5 text-amber-500 shrink-0" />
                  Pro 升级养号校准（香港时间 HKT）
                </div>
                <span
                  v-if="proInfo && proInfo.status !== 'not_applicable'"
                  class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-semibold shrink-0"
                  :class="proStatusBadgeClass(proInfo)"
                >
                  {{ getProUpgradeStatusLabel(proInfo) }}
                </span>
              </div>

              <!-- Tier Override Selector (Always visible so admin can mark Pro200/Pro500 or revert mistaken Pro500 tag) -->
              <div class="space-y-1.5">
                <div class="flex items-center justify-between gap-2">
                  <label class="text-[11px] font-semibold text-slate-700 dark:text-slate-200">
                    订阅档位校准
                  </label>
                  <span
                    v-if="proInfo && proInfo.status !== 'not_applicable'"
                    class="text-[10.5px] text-slate-500 dark:text-slate-400"
                  >
                    当前识别：<span class="font-semibold text-slate-700 dark:text-slate-200">{{ formatProTierLabel(proInfo.current_tier) }}</span>
                    <span
                      v-if="proInfo.tier_source === 'override'"
                      class="ml-1 rounded bg-violet-100 dark:bg-violet-950/70 px-1 py-[1px] text-[9.5px] font-medium text-violet-700 dark:text-violet-300"
                    >
                      手动校准
                    </span>
                  </span>
                </div>

                <div class="grid grid-cols-3 sm:grid-cols-5 gap-1.5">
                  <button
                    v-for="opt in proTierOptions"
                    :key="opt.value || 'auto'"
                    type="button"
                    class="rounded-lg border py-1.5 text-xs font-medium transition-all"
                    :class="
                      proTierOverride === opt.value
                        ? proTierOptionActiveClass(opt.value)
                        : 'border-slate-200 dark:border-slate-700 bg-white/80 dark:bg-slate-800/70 text-slate-600 dark:text-slate-300 hover:border-slate-300'
                    "
                    @click="proTierOverride = opt.value"
                  >
                    {{ opt.label }}
                  </button>
                </div>

                <p class="text-[10.5px] text-slate-500 dark:text-slate-400 leading-relaxed">
                  选为 Pro100 或 Pro200 后，若未填写自定义起始时间，将自动从切换此刻起重新计算养号天数（Pro100 冲刺 Pro200，Pro200 冲刺 Pro500）。
                  <span v-if="account.checker.pro_tier_changed_at" class="font-mono text-slate-400 dark:text-slate-500">
                    （上次档位切换：{{ formatDateTime(account.checker.pro_tier_changed_at) }}）
                  </span>
                </p>

                <div
                  v-if="isPro100Stage"
                  class="rounded-lg border border-cyan-200/80 dark:border-cyan-800/70 bg-cyan-50/70 dark:bg-cyan-950/35 px-3 py-2 text-[11px] text-cyan-800 dark:text-cyan-200 leading-relaxed"
                >
                  Pro100（<span class="font-mono">prolite</span>）阶段：复用 Plus → Pro200 连续洁净天数规则，基准时间优先取手动校准 → 档位切换时间 → 入库时间，达标后可升级 Pro200（$200）。
                </div>
              </div>

              <!-- Already Pro500 maxed-out summary -->
              <div
                v-if="isMaxedPro500"
                class="rounded-lg border border-violet-200/80 dark:border-violet-800/70 bg-violet-50/70 dark:bg-violet-950/35 px-3 py-2.5 text-[11px] text-violet-800 dark:text-violet-200 space-y-1"
              >
                <div class="font-medium">
                  该账号当前已是 ChatGPT Pro500 订阅账号，已达最高档位。
                </div>
                <div
                  v-if="account.checker.pro_tier_override === 'pro500' || proTierOverride === 'pro500'"
                  class="text-[10.5px] text-violet-600/90 dark:text-violet-300/85"
                >
                  若系误标，可在上方「订阅档位校准」切回「自动识别」或「Pro200」并保存。
                </div>
              </div>

              <!-- Active tracking / eligible / blocked summary & calibration input (Plus & Pro200) -->
              <template v-else>
                <div
                  v-if="proInfo && proInfo.status !== 'not_applicable' && proInfo.status !== 'already_pro'"
                  class="grid grid-cols-2 gap-x-3 gap-y-1.5 rounded-lg border border-slate-200/70 dark:border-slate-700/70 bg-white/85 dark:bg-slate-800/60 px-3 py-2.5 text-[11px]"
                >
                  <div>
                    <span class="text-slate-400 dark:text-slate-500">当前 / 目标：</span>
                    <span class="font-semibold text-slate-800 dark:text-slate-100">
                      {{ formatProTierLabel(proInfo.current_tier) }} → {{ formatProTargetTierLabel(proInfo.target_tier) }}
                    </span>
                  </div>
                  <div class="tabular-nums">
                    <span class="text-slate-400 dark:text-slate-500">已干净：</span>
                    <span
                      class="font-semibold"
                      :class="
                        proInfo.status === 'eligible'
                          ? proInfo.target_tier === 'pro500'
                            ? 'text-violet-600 dark:text-violet-400'
                            : 'text-emerald-600 dark:text-emerald-400'
                          : 'text-slate-800 dark:text-slate-100'
                      "
                    >
                      {{ proInfo.clean_days }}/{{ proInfo.required_days }} 天
                    </span>
                    <span class="text-[10px] text-slate-400 ml-1">
                      ({{ formatProCleanDuration(proInfo.clean_hours).split('（')[0] }})
                    </span>
                  </div>
                  <div>
                    <span class="text-slate-400 dark:text-slate-500">状态：</span>
                    <span class="font-semibold text-slate-800 dark:text-slate-100">
                      {{ getProUpgradeStatusLabel(proInfo) }}
                    </span>
                  </div>
                  <div class="tabular-nums">
                    <span class="text-slate-400 dark:text-slate-500">
                      {{ proInfo.status === 'eligible' ? '达标时间 (HKT)：' : '预计达标 (HKT)：' }}
                    </span>
                    <span
                      class="font-mono font-medium"
                      :class="
                        proInfo.target_tier === 'pro500'
                          ? 'text-violet-700 dark:text-violet-300'
                          : 'text-emerald-700 dark:text-emerald-300'
                      "
                    >
                      {{ proInfo.eligible_at_hkt || proInfo.eligible_date_hkt || '-' }}
                    </span>
                  </div>
                  <div class="col-span-2 tabular-nums">
                    <span class="text-slate-400 dark:text-slate-500">基准时间 (HKT)：</span>
                    <span class="font-mono text-slate-700 dark:text-slate-200">
                      {{ proInfo.baseline_at_hkt || '未记录' }}
                    </span>
                    <span
                      v-if="proInfo.is_custom_baseline"
                      class="ml-1 rounded bg-sky-100 dark:bg-sky-950/70 px-1 py-[1px] text-[9.5px] font-medium text-sky-700 dark:text-sky-300"
                    >
                      手动
                    </span>
                  </div>
                  <div
                    v-if="proInfo.clean_since_hkt && proInfo.clean_since_hkt !== proInfo.baseline_at_hkt"
                    class="col-span-2 tabular-nums"
                  >
                    <span class="text-slate-400 dark:text-slate-500">当前净起始 (HKT)：</span>
                    <span class="font-mono text-slate-700 dark:text-slate-200">{{ proInfo.clean_since_hkt }}</span>
                  </div>
                  <div v-if="proInfo.last_reset_reason" class="col-span-2 text-rose-600 dark:text-rose-400">
                    <span class="text-slate-400 dark:text-slate-500">最近重置原因：</span>
                    <span class="font-medium">{{ proInfo.last_reset_reason }}</span>
                    <span v-if="proInfo.last_reset_at_hkt" class="font-mono text-[10.5px] ml-1 tabular-nums">
                      ({{ proInfo.last_reset_at_hkt }} HKT)
                    </span>
                  </div>
                  <div
                    v-if="proInfo.has_503_warning || proInfo.count_503 > 0"
                    class="col-span-2 text-orange-600 dark:text-orange-400 tabular-nums"
                  >
                    <span class="text-slate-400 dark:text-slate-500">503 预警：</span>
                    累计 {{ proInfo.count_503 }} 次{{ proInfo.has_503_warning ? '（当前净周期内出现过 503）' : '' }}
                  </div>
                </div>

                <div class="space-y-2">
                  <div class="flex items-center justify-between gap-2">
                    <label class="text-[11px] font-semibold text-slate-700 dark:text-slate-200">
                      自定义起始基准时间 (HKT)
                    </label>
                    <button
                      type="button"
                      class="inline-flex items-center gap-1 text-[11px] font-medium text-slate-500 hover:text-emerald-600 dark:text-slate-400 dark:hover:text-emerald-400 disabled:opacity-40 transition-colors"
                      :disabled="!proBaselineAt.trim() && !account.checker.pro_baseline_at"
                      @click="clearProBaseline"
                    >
                      <RotateCcw class="w-3 h-3" />
                      恢复默认起算时间
                    </button>
                  </div>

                  <div class="relative flex items-center gap-2">
                    <input
                      v-model="proBaselineAt"
                      type="text"
                      class="input-base py-2 font-mono flex-1"
                      placeholder="YYYY-MM-DD 或 YYYY-MM-DD HH:MM，留空按默认起算时间计算"
                    />
                    <button
                      type="button"
                      class="inline-flex items-center justify-center rounded-lg border border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 px-2.5 py-2 text-xs text-slate-600 dark:text-slate-300 hover:border-emerald-400 hover:text-emerald-600 dark:hover:text-emerald-400 shrink-0 transition-colors"
                      title="快速选择香港日期 (YYYY-MM-DD)"
                      @click="openProDatePicker"
                    >
                      <Calendar class="w-3.5 h-3.5" />
                    </button>
                    <input
                      ref="proDateInputRef"
                      type="date"
                      tabindex="-1"
                      aria-hidden="true"
                      class="sr-only"
                      :value="proBaselineDatePickerValue"
                      @change="handleProDatePick"
                    />
                  </div>

                  <p class="text-[10.5px] text-slate-400 dark:text-slate-500 leading-relaxed">
                    支持 <span class="font-mono">YYYY-MM-DD</span>（按 HKT 00:00 起算）或 <span class="font-mono">YYYY-MM-DD HH:MM</span>；清空后保存即恢复使用账号入库时间（或切换 Pro100 / Pro200 时刻）。
                  </p>
                </div>
              </template>
            </div>
          </div>

          <!-- Footer -->
          <div class="flex items-center justify-end gap-2 px-5 py-3.5 border-t border-slate-200/80 dark:border-slate-800 bg-slate-50/60 dark:bg-slate-900">
            <button type="button" class="btn-outline px-4 py-2" @click="emit('close')">取消</button>
            <button type="button" class="btn-primary px-5 py-2" :disabled="saving" @click="saveSettings">
              <Loader2 v-if="saving" class="w-3.5 h-3.5 animate-spin" />
              保存设置
            </button>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
