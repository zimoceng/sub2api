<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import {
  Activity,
  ArrowUpDown,
  Check,
  Clock,
  Crown,
  ExternalLink,
  FileText,
  HeartPulse,
  Loader2,
  Maximize2,
  Minimize2,
  Moon,
  Network,
  PauseCircle,
  Play,
  Radar,
  RefreshCw,
  Search,
  SlidersHorizontal,
  Sun
} from 'lucide-vue-next'
import type {
  DashboardAccount,
  DashboardResponse,
  SettingsTabId
} from '@/types'
import {
  api,
  ApiError,
  applyTheme,
  bootstrapFromUrl,
  getAppBaseUrl,
  getStoredToken,
  setUnauthorizedHandler
} from '@/api'
import {
  formatAccountType,
  formatCooldownRemaining,
  formatCountdownFuture,
  formatExpiryCountdown,
  formatIsolationProxyTooltip,
  formatKeepaliveTooltip,
  formatPassiveSignalTooltip,
  formatPlanBadge,
  formatProUpgradeTooltip,
  formatQuotaGuardBadgeLabel,
  formatQuotaGuardTooltip,
  formatRelativePast,
  formatShortMonthDay,
  formatTimelineSegment,
  getHealthMeta,
  getPlanBadgeClass,
  getPlatformMeta,
  matchesResultFilter,
  STATUS_COLORS
} from '@/utils/format'
import { useToast } from '@/composables/useToast'
import ToastContainer from '@/components/ToastContainer.vue'
import LoginOverlay from '@/components/LoginOverlay.vue'
import QuotaCell from '@/components/QuotaCell.vue'
import SparklineRow from '@/components/SparklineRow.vue'
import SettingsModal from '@/components/SettingsModal.vue'
import HistoryDrawer from '@/components/HistoryDrawer.vue'
import AccountSettingModal from '@/components/AccountSettingModal.vue'
import ErrorStatsModal from '@/components/ErrorStatsModal.vue'
import PluginLogsDrawer from '@/components/PluginLogsDrawer.vue'

const toast = useToast()

// Bootstrap auth, theme, embedded flag immediately before first paint
const boot = bootstrapFromUrl()
const theme = ref<'light' | 'dark'>(boot.theme)
const isEmbedded = ref<boolean>(boot.isEmbedded)
const showLogin = ref<boolean>(!boot.token)

// Dashboard data
const dashboard = ref<DashboardResponse | null>(null)
const loading = ref(false)
const initialLoaded = ref(false)
const loadError = ref('')
const adminKeyConfigured = ref<boolean>(true)
const upstream503Threshold = ref<number | null>(null)

// Filters & Sorting
const searchQuery = ref('')
const selectedGroupId = ref('')
const selectedResult = ref('all')
const selectedAccountFilter = ref('all') // all | platform:openai | platform:anthropic | platform:gemini | sched:true | sched:false
const summaryPlatformFilter = ref('') // quick channel platform dropdown in summary strip
const sortField = ref<'id' | 'name' | 'last_used_at'>('id')
const sortDir = ref<'asc' | 'desc'>('asc')

// Auto refresh & live clock
const refreshOptions = [5, 15, 30, 0] as const
const autoRefreshSec = ref<number>(5)
const nowMs = ref<number>(Date.now())
const isFullscreen = ref(false)

// Action busy states
const probingAll = ref(false)
const togglingScheduler = ref(false)
const probingAccountIds = ref<Record<number, boolean>>({})
const testingAccountIds = ref<Record<number, boolean>>({})
const togglingSchedulableIds = ref<Record<number, boolean>>({})
const refreshingUsageIds = ref<Record<number, boolean>>({})

// Modals & Drawers
const settingsOpen = ref(false)
const settingsInitialTab = ref<SettingsTabId>('questions')
const errorStatsOpen = ref(false)
const pluginLogsOpen = ref(false)
const historyOpen = ref(false)
const historyAccount = ref<DashboardAccount | null>(null)
const historyQuestionId = ref('')
const accountSettingOpen = ref(false)
const accountSettingTarget = ref<DashboardAccount | null>(null)

let clockTimer: number | null = null
let refreshTimer: number | null = null
let fetchInFlight = false
let pendingRefresh = false
let pendingRefreshUsage = false

function toggleTheme() {
  theme.value = theme.value === 'dark' ? 'light' : 'dark'
  applyTheme(theme.value, true)
}

function openInNewWindow() {
  const target = new URL(getAppBaseUrl())
  target.searchParams.set('theme', theme.value)
  window.open(target.toString(), '_blank', 'noopener')
}

async function toggleFullscreen() {
  try {
    if (!document.fullscreenElement) {
      await document.documentElement.requestFullscreen()
      isFullscreen.value = true
    } else {
      await document.exitFullscreen()
      isFullscreen.value = false
    }
  } catch {
    toast.info('当前嵌入环境限制了全屏 API，可点击「独立打开」以全屏浏览')
  }
}

function cycleAutoRefresh() {
  const idx = refreshOptions.indexOf(autoRefreshSec.value as (typeof refreshOptions)[number])
  const next = refreshOptions[(idx + 1) % refreshOptions.length]
  autoRefreshSec.value = next
  scheduleAutoRefresh()
}

function scheduleAutoRefresh() {
  if (refreshTimer !== null) {
    window.clearInterval(refreshTimer)
    refreshTimer = null
  }
  if (autoRefreshSec.value > 0) {
    refreshTimer = window.setInterval(() => {
      if (!showLogin.value && !document.hidden) {
        fetchDashboard(false, false, false)
      }
    }, autoRefreshSec.value * 1000)
  }
}

async function fetchDashboard(showSpinner = true, refreshUsage = false, forceQueue = true) {
  if (fetchInFlight) {
    if (forceQueue) {
      pendingRefresh = true
      if (refreshUsage) pendingRefreshUsage = true
    }
    return
  }
  if (!getStoredToken()) {
    showLogin.value = true
    return
  }
  fetchInFlight = true
  if (showSpinner) loading.value = true
  try {
    const res = await api.getDashboard({
      refresh_usage: refreshUsage || undefined
    })
    dashboard.value = res
    loadError.value = ''
    initialLoaded.value = true

    // Keep open drawer/modal account references synced with fresh data
    if (historyAccount.value) {
      const fresh = res.accounts.find((a) => a.id === historyAccount.value?.id)
      if (fresh) historyAccount.value = fresh
    }
    if (accountSettingTarget.value) {
      const fresh = res.accounts.find((a) => a.id === accountSettingTarget.value?.id)
      if (fresh) accountSettingTarget.value = fresh
    }
  } catch (err) {
    if (err instanceof ApiError && err.status === 401) {
      showLogin.value = true
      return
    }
    loadError.value = err instanceof Error ? err.message : '获取仪表盘数据失败'
  } finally {
    fetchInFlight = false
    if (showSpinner) loading.value = false
    if (pendingRefresh) {
      const nextUsage = pendingRefreshUsage
      pendingRefresh = false
      pendingRefreshUsage = false
      void fetchDashboard(false, nextUsage, false)
    }
  }
}

async function checkHealth() {
  try {
    const h = await api.getHealth()
    if (typeof h.admin_key_configured === 'boolean') {
      adminKeyConfigured.value = h.admin_key_configured
    }
  } catch {
    // ignore health check failure
  }
}

async function fetchUpstream503Config() {
  if (!getStoredToken()) return
  try {
    const s = await api.getSettings()
    if (s.upstream_503 && typeof s.upstream_503.consecutive_threshold === 'number') {
      upstream503Threshold.value = s.upstream_503.consecutive_threshold
    }
  } catch {
    // ignore background settings hint failure
  }
}

function handleAuthenticated() {
  showLogin.value = false
  checkHealth()
  fetchUpstream503Config()
  fetchDashboard(true)
}

function toggleResultFilter(
  target:
    | 'upstream_503'
    | 'minor_degraded'
    | 'pro100'
    | 'pro200'
    | 'pro500'
    | 'pro200_eligible'
    | 'pro500_eligible'
    | 'quota_paused'
    | 'passive_degraded'
) {
  selectedResult.value = selectedResult.value === target ? 'all' : target
}

// Derived data
const allAccounts = computed(() => dashboard.value?.accounts || [])
const groups = computed(() => dashboard.value?.groups || [])
const enabledQuestions = computed(() => {
  const qs = dashboard.value?.questions || []
  return [...qs].filter((q) => q.enabled).sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0))
})

const availablePlatforms = computed(() => {
  if (dashboard.value?.platforms?.length) return dashboard.value.platforms
  const set = new Set<string>()
  for (const a of allAccounts.value) set.add(a.platform)
  return Array.from(set)
})

const filteredAccounts = computed(() => {
  const q = searchQuery.value.trim().toLowerCase()
  const gid = selectedGroupId.value ? Number(selectedGroupId.value) : null
  const resFilter = selectedResult.value
  const accFilter = selectedAccountFilter.value
  const sumPlatform = summaryPlatformFilter.value.toLowerCase()

  const list = allAccounts.value.filter((acc) => {
    if (q) {
      const hit =
        acc.name.toLowerCase().includes(q) ||
        (acc.email || '').toLowerCase().includes(q) ||
        String(acc.id).includes(q)
      if (!hit) return false
    }

    if (gid !== null) {
      if (!acc.groups.some((g) => g.id === gid)) return false
    }

    if (resFilter !== 'all') {
      if (!matchesResultFilter(acc, resFilter)) return false
    }

    if (accFilter === 'sched:true' && !acc.schedulable) return false
    if (accFilter === 'sched:false' && acc.schedulable) return false
    if (accFilter.startsWith('platform:')) {
      const targetP = accFilter.slice('platform:'.length)
      if (acc.platform.toLowerCase() !== targetP) return false
    }

    if (sumPlatform && acc.platform.toLowerCase() !== sumPlatform) {
      return false
    }

    return true
  })

  return [...list].sort((a, b) => {
    let cmp = 0
    if (sortField.value === 'id') {
      cmp = a.id - b.id
    } else if (sortField.value === 'name') {
      cmp = a.name.localeCompare(b.name, 'zh-CN')
    } else if (sortField.value === 'last_used_at') {
      const ta = a.last_used_at ? new Date(a.last_used_at).getTime() : 0
      const tb = b.last_used_at ? new Date(b.last_used_at).getTime() : 0
      cmp = ta - tb
    }
    return sortDir.value === 'asc' ? cmp : -cmp
  })
})

function toggleSort(field: 'id' | 'name' | 'last_used_at') {
  if (sortField.value === field) {
    sortDir.value = sortDir.value === 'asc' ? 'desc' : 'asc'
  } else {
    sortField.value = field
    sortDir.value = field === 'last_used_at' ? 'desc' : 'asc'
  }
}

// Scheduler summary metrics
const scheduler = computed(() => {
  return (
    dashboard.value?.scheduler || {
      enabled: false,
      running_probes: 0,
      max_concurrency: 2,
      covered_accounts: 0,
      idle_accounts: 0,
      available_concurrency: 0,
      total_concurrency: 0,
      unavailable_count: 0,
      upstream_503_count: 0,
      minor_degraded_count: 0,
      quarantined_count: 0,
      recovering_count: 0,
      manual_count: 0,
      quota_guard_paused_count: 0
    }
  )
})

const summary = computed(() => {
  return (
    dashboard.value?.summary || {
      total_accounts: allAccounts.value.length,
      covered_accounts: scheduler.value.covered_accounts,
      normal_count: 0,
      degraded_count: 0,
      upstream_503_count: scheduler.value.upstream_503_count || 0,
      minor_degraded_count: scheduler.value.minor_degraded_count || 0,
      quarantined_count: scheduler.value.quarantined_count || 0,
      recovering_count: scheduler.value.recovering_count || 0,
      manual_count: scheduler.value.manual_count || 0,
      error_count: 0,
      unknown_count: 0,
      pro200_eligible_count: 0,
      pro500_eligible_count: 0,
      pro100_count: 0,
      pro200_count: 0,
      pro500_count: 0,
      pro_eligible_count: 0,
      pro_already_pro_count: 0,
      quota_guard_paused_count: scheduler.value.quota_guard_paused_count || 0,
      passive_degraded_count: 0,
      keepalive_today_count: 0,
      degraded_group_ids: [],
      minor_degraded_group_ids: []
    }
  )
})

const minorDegradedGroupIdSet = computed(() => {
  const set = new Set<number>()
  for (const id of dashboard.value?.minor_degraded_group_ids || []) set.add(id)
  for (const id of dashboard.value?.summary?.minor_degraded_group_ids || []) set.add(id)
  for (const g of groups.value) {
    if (g.is_minor_degraded_group) set.add(g.id)
  }
  return set
})

const degradedGroupIdSet = computed(() => {
  const set = new Set<number>()
  for (const id of dashboard.value?.summary?.degraded_group_ids || []) set.add(id)
  for (const g of groups.value) {
    if (g.is_degraded_group) set.add(g.id)
  }
  return set
})

const concurrencyPct = computed(() => {
  if (!scheduler.value.total_concurrency) return 0
  return Math.round((scheduler.value.available_concurrency / scheduler.value.total_concurrency) * 1000) / 10
})

const isGlobalProbing = computed(() => probingAll.value || scheduler.value.running_probes > 0)

const syncedText = computed(() => {
  if (!dashboard.value?.synced_at) return '尚未同步'
  const rel = formatRelativePast(dashboard.value.synced_at, nowMs.value)
  return rel === '刚刚' ? '刚刚更新' : `更新于 ${rel}`
})

// Actions
async function handleProbeAll() {
  probingAll.value = true
  try {
    const res = await api.probeBatch({ all_enabled: true })
    toast.success('已触发全量检测', `已加入探测队列 ${res.queued ?? allAccounts.value.length} 个账号`)
    await fetchDashboard(false)
  } catch (err) {
    toast.error('触发全量检测失败', err instanceof Error ? err.message : undefined)
  } finally {
    probingAll.value = false
  }
}

async function handleToggleScheduler() {
  togglingScheduler.value = true
  const next = !scheduler.value.enabled
  try {
    await api.toggleScheduler(next)
    toast.success(next ? '已开启自动调度' : '已暂停自动调度')
    await fetchDashboard(false)
  } catch (err) {
    toast.error('切换调度器失败', err instanceof Error ? err.message : undefined)
  } finally {
    togglingScheduler.value = false
  }
}

async function handleToggleSchedulable(acc: DashboardAccount) {
  if (togglingSchedulableIds.value[acc.id]) return
  const next = !acc.schedulable
  togglingSchedulableIds.value[acc.id] = true
  try {
    await api.setAccountSchedulable(acc.id, next)
    acc.schedulable = next
    toast.success(`账号 #${acc.id} 已${next ? '开启调度' : '关闭调度'}`, acc.name)
    await fetchDashboard(false)
  } catch (err) {
    toast.error('更新调度状态失败', err instanceof Error ? err.message : undefined)
  } finally {
    togglingSchedulableIds.value[acc.id] = false
  }
}

async function handleProbeSingle(acc: DashboardAccount) {
  if (probingAccountIds.value[acc.id]) return
  probingAccountIds.value[acc.id] = true
  try {
    await api.probeAccount(acc.id)
    toast.success(`账号 #${acc.id} 检测完成`, acc.name)
    await fetchDashboard(false)
  } catch (err) {
    toast.error(`账号 #${acc.id} 检测失败`, err instanceof Error ? err.message : undefined)
  } finally {
    probingAccountIds.value[acc.id] = false
  }
}

async function handleConnectTest(acc: DashboardAccount) {
  if (testingAccountIds.value[acc.id]) return
  testingAccountIds.value[acc.id] = true
  try {
    const res = await api.connectTestAccount(acc.id)
    if (res.ok) {
      const detail = [
        res.latency_ms != null ? `${res.latency_ms}ms` : '',
        res.output ? res.output.slice(0, 80) : '上游响应正常'
      ]
        .filter(Boolean)
        .join(' · ')
      toast.success(`#${acc.id} 连接测试通过`, detail)
    } else {
      toast.error(`#${acc.id} 连接测试失败`, res.error || res.status || '上游异常')
    }
  } catch (err) {
    toast.error(`#${acc.id} 连接测试异常`, err instanceof Error ? err.message : undefined)
  } finally {
    testingAccountIds.value[acc.id] = false
  }
}

async function handleRefreshSingleUsage(acc: DashboardAccount) {
  if (refreshingUsageIds.value[acc.id]) return
  refreshingUsageIds.value[acc.id] = true
  try {
    await api.refreshAccountUsage(acc.id)
    toast.success(`已刷新 #${acc.id} 额度`)
    await fetchDashboard(false)
  } catch (err) {
    toast.error('刷新额度失败', err instanceof Error ? err.message : undefined)
  } finally {
    refreshingUsageIds.value[acc.id] = false
  }
}

function openSettings(tab: SettingsTabId = 'questions') {
  settingsInitialTab.value = tab
  settingsOpen.value = true
}

function openHistory(acc: DashboardAccount, questionId = '') {
  historyAccount.value = acc
  historyQuestionId.value = questionId
  historyOpen.value = true
}

function openAccountSetting(acc: DashboardAccount) {
  accountSettingTarget.value = acc
  accountSettingOpen.value = true
}

function strategyModeLabel(acc: DashboardAccount): string {
  if (acc.checker.health_state === 'upstream_503') return '503 重试观察'
  if (acc.checker.health_state === 'minor_degraded') {
    return acc.checker.minor_retest_status === 'passed_stay' ? '微降智 · 定期复检' : '微降智 · 待糖果复测'
  }
  if (acc.checker.health_state === 'quarantined') return '5天冷却复测'
  if (acc.checker.health_state === 'recovering') return '复测验证中'
  if (acc.checker.health_state === 'manual_hold') return '暂停 · 待人工'
  if (acc.checker.mode === 'manual') return '手动模式'
  if (acc.checker.mode === 'skip') return '跳过检测'
  const src = acc.checker.strategy_source === 'account' ? '账号独立' : '跟随通道'
  return `${src} · 定时`
}

function nextCheckLabel(acc: DashboardAccount): string {
  if (acc.checker.is_probing || probingAccountIds.value[acc.id]) return '正在探测...'
  if (acc.checker.health_state === 'minor_degraded') {
    if (acc.checker.minor_retest_status === 'passed_stay') {
      return acc.checker.next_check_at
        ? `复检 ${formatCountdownFuture(acc.checker.next_check_at, nowMs.value).replace(/^下次\s*/, '')}`
        : '已复测正常'
    }
    const targetAt = acc.checker.minor_retest_at || acc.checker.next_check_at
    return targetAt ? `糖果复测 ${formatCooldownRemaining(targetAt, nowMs.value)}` : '待糖果复测'
  }
  if (acc.checker.health_state === 'upstream_503') {
    return acc.checker.next_check_at
      ? `重试 ${formatCountdownFuture(acc.checker.next_check_at, nowMs.value).replace(/^下次\s*/, '')}`
      : '待重试'
  }
  if (acc.checker.health_state === 'quarantined' && acc.checker.quarantine_until) {
    return `复测 ${formatCooldownRemaining(acc.checker.quarantine_until, nowMs.value)}`
  }
  if (acc.checker.mode === 'manual' || acc.checker.mode === 'skip') return '不参与定时'
  if (!acc.checker.next_check_at) return '待排程'
  return formatCountdownFuture(acc.checker.next_check_at, nowMs.value)
}

function sparklineQuestionsForAccount(acc: DashboardAccount) {
  if (enabledQuestions.value.length > 0) return enabledQuestions.value
  return Object.keys(acc.checker.sparklines || {}).map((id, idx) => ({
    id,
    name: id,
    role: 'judge' as const,
    enabled: true,
    sort_order: idx
  }))
}

function isMinorDegradedGroup(g: { id: number; name: string }): boolean {
  return minorDegradedGroupIdSet.value.has(g.id) || g.name.includes('微降智')
}

function isDegradedGroup(g: { id: number; name: string }): boolean {
  if (isMinorDegradedGroup(g)) return false
  return degradedGroupIdSet.value.has(g.id) || g.name.includes('降智') || g.name.includes('隔离')
}

function healthStatusHeadline(acc: DashboardAccount): string {
  if (acc.checker.health_state === 'minor_degraded') {
    return acc.checker.minor_retest_status === 'passed_stay'
      ? '微降智（已复测正常）'
      : '微降智（等待糖果复测）'
  }
  return getHealthMeta(acc.checker.health_state).label
}

function displayPlanType(acc: DashboardAccount): string {
  const pu = acc.pro_upgrade
  if (pu?.tier_source === 'override' && pu.current_tier && pu.current_tier !== 'other') {
    return pu.current_tier
  }
  return acc.plan_type || ''
}

function planBadgeTitle(acc: DashboardAccount): string | undefined {
  const pu = acc.pro_upgrade
  if (pu?.tier_source !== 'override' || !pu.current_tier || pu.current_tier === 'other') {
    return undefined
  }
  const overrideLabel = formatPlanBadge(pu.current_tier)
  const rawPlan = acc.plan_type ? formatPlanBadge(acc.plan_type) : ''
  return rawPlan ? `手动校准为 ${overrideLabel}（原套餐：${rawPlan}）` : `手动校准为 ${overrideLabel}`
}

function handleKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    if (accountSettingOpen.value) accountSettingOpen.value = false
    else if (historyOpen.value) historyOpen.value = false
    else if (pluginLogsOpen.value) pluginLogsOpen.value = false
    else if (errorStatsOpen.value) errorStatsOpen.value = false
    else if (settingsOpen.value) settingsOpen.value = false
  }
}

function handleFullscreenChange() {
  isFullscreen.value = Boolean(document.fullscreenElement)
}

onMounted(() => {
  setUnauthorizedHandler(() => {
    showLogin.value = true
  })

  clockTimer = window.setInterval(() => {
    nowMs.value = Date.now()
  }, 1000)

  document.addEventListener('keydown', handleKeydown)
  document.addEventListener('fullscreenchange', handleFullscreenChange)

  checkHealth()
  if (!showLogin.value) {
    fetchUpstream503Config()
    fetchDashboard(true)
  }
  scheduleAutoRefresh()
})

onBeforeUnmount(() => {
  setUnauthorizedHandler(null)
  if (clockTimer !== null) window.clearInterval(clockTimer)
  if (refreshTimer !== null) window.clearInterval(refreshTimer)
  document.removeEventListener('keydown', handleKeydown)
  document.removeEventListener('fullscreenchange', handleFullscreenChange)
})

const legendItems: { status: keyof typeof STATUS_COLORS; label: string }[] = [
  { status: 'normal', label: '正常' },
  { status: 'degraded', label: '判定是降智' },
  { status: 'observe_degraded', label: '观察项降智' },
  { status: 'upstream_503', label: '上游 503' },
  { status: 'rate_limited', label: '限流' },
  { status: 'error', label: '错误 / 超时' },
  { status: 'skipped', label: '跳过' }
]
</script>

<template>
  <div class="min-h-screen bg-[#f3faf7] dark:bg-[#0b1118] text-slate-800 dark:text-slate-100 flex flex-col">
    <!-- Main Container -->
    <div class="w-full max-w-[1680px] mx-auto px-3.5 sm:px-5 pt-3.5 pb-6 flex-1 flex flex-col gap-3">
      <!-- Row 1: Top Header Bar (Screenshot 1) -->
      <header class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-2.5">
          <div class="w-6 h-6 rounded-full bg-emerald-100 dark:bg-emerald-950/80 border border-emerald-200/80 dark:border-emerald-800/70 flex items-center justify-center text-emerald-600 dark:text-emerald-400">
            <Check class="w-3.5 h-3.5 stroke-[2.8]" />
          </div>
          <h1 class="text-[15px] font-bold text-slate-900 dark:text-white tracking-tight">
            账号检测
          </h1>
          <span class="text-xs font-medium text-slate-400 dark:text-slate-500 tabular-nums">
            {{ allAccounts.length }}
          </span>
        </div>

        <div class="flex items-center gap-3 text-xs">
          <span class="inline-flex items-center gap-1.5 font-medium" :class="dashboard?.sub2api_connected !== false ? 'text-emerald-600 dark:text-emerald-400' : 'text-rose-500'">
            <span
              class="w-1.5 h-1.5 rounded-full"
              :class="dashboard?.sub2api_connected !== false ? 'bg-emerald-500' : 'bg-rose-500'"
            />
            {{ dashboard?.sub2api_connected !== false ? '已连接' : '未连接' }}
          </span>

          <span class="hidden sm:inline-flex items-center gap-1 text-slate-400 dark:text-slate-500 tabular-nums">
            <Clock class="w-3 h-3" />
            {{ syncedText }}
          </span>

          <button
            type="button"
            class="btn-outline p-1.5"
            :title="theme === 'dark' ? '切换浅色模式' : '切换深色模式'"
            @click="toggleTheme"
          >
            <Sun v-if="theme === 'dark'" class="w-3.5 h-3.5 text-amber-400" />
            <Moon v-else class="w-3.5 h-3.5 text-slate-500" />
          </button>

          <button
            type="button"
            class="btn-outline px-2.5 py-1.5"
            :title="isEmbedded ? '在独立标签页打开控制台' : '在新窗口打开'"
            @click="openInNewWindow"
          >
            <ExternalLink class="w-3.5 h-3.5" />
            新窗口打开
          </button>
        </div>
      </header>

      <!-- Row 2: Main Filter & Action Toolbar (Screenshot 1) -->
      <section class="flex flex-wrap items-center justify-between gap-2">
        <!-- Left filters -->
        <div class="flex flex-wrap items-center gap-2">
          <div class="relative w-52 sm:w-56">
            <Search class="w-3.5 h-3.5 text-slate-400 absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none" />
            <input
              v-model="searchQuery"
              type="text"
              class="input-base pl-8 py-1.5"
              placeholder="搜索账号名称、邮箱或 ID..."
            />
          </div>

          <select
            v-model="selectedGroupId"
            class="select-base py-1.5 min-w-[126px]"
            :class="selectedGroupId ? 'border-emerald-400 text-emerald-700 dark:text-emerald-300 ring-1 ring-emerald-500/20' : ''"
          >
            <option value="">全部分组 ({{ allAccounts.length }})</option>
            <option v-for="g in groups" :key="g.id" :value="String(g.id)">
              {{ g.name }} ({{ g.account_count }})
            </option>
          </select>

          <select
            v-model="selectedResult"
            class="select-base py-1.5"
            :class="
              selectedResult === 'passive_degraded'
                ? 'border-rose-400 text-rose-700 dark:text-rose-300 ring-1 ring-rose-500/20'
                : selectedResult === 'upstream_503'
                  ? 'border-orange-400 text-orange-700 dark:text-orange-300 ring-1 ring-orange-500/20'
                : selectedResult === 'minor_degraded'
                  ? 'border-amber-400 text-amber-800 dark:text-amber-300 ring-1 ring-amber-500/20'
                  : selectedResult === 'quota_paused'
                    ? 'border-indigo-400 text-indigo-700 dark:text-indigo-300 ring-1 ring-indigo-500/20'
                    : selectedResult === 'pro100'
                      ? 'border-cyan-400 text-cyan-700 dark:text-cyan-300 ring-1 ring-cyan-500/20'
                      : selectedResult === 'pro200'
                        ? 'border-indigo-400 text-indigo-700 dark:text-indigo-300 ring-1 ring-indigo-500/20'
                        : selectedResult === 'pro500' || selectedResult === 'pro500_eligible'
                          ? 'border-violet-400 text-violet-700 dark:text-violet-300 ring-1 ring-violet-500/20'
                          : selectedResult !== 'all'
                            ? 'border-emerald-400 text-emerald-700 dark:text-emerald-300 ring-1 ring-emerald-500/20'
                            : ''
            "
          >
            <option value="all">全部结果</option>
            <option value="pro100">Pro100 账号 ({{ summary.pro100_count }})</option>
            <option value="pro200">Pro200 账号 ({{ summary.pro200_count }})</option>
            <option value="pro500">Pro500 账号 ({{ summary.pro500_count }})</option>
            <option value="pro200_eligible">可升级 Pro200 (达标)</option>
            <option value="pro500_eligible">可升级 Pro500 (达标)</option>
            <option value="passive_degraded">被动降智命中</option>
            <option value="quota_paused">额度休眠中</option>
            <option value="normal">全部正常</option>
            <option value="degraded">存在降智</option>
            <option value="upstream_503">上游 503</option>
            <option value="minor_degraded">微降智</option>
            <option value="quarantined">隔离冷却中</option>
            <option value="error">限流 / 异常</option>
            <option value="unknown">待检测</option>
          </select>

          <select v-model="selectedAccountFilter" class="select-base py-1.5">
            <option value="all">全部账号</option>
            <option value="platform:openai">OpenAI</option>
            <option value="platform:anthropic">Anthropic</option>
            <option value="platform:gemini">Gemini</option>
            <option value="sched:true">仅调度开启</option>
            <option value="sched:false">仅调度关闭</option>
          </select>
        </div>

        <!-- Right action buttons -->
        <div class="flex flex-wrap items-center gap-1.5">
          <button type="button" class="btn-outline" @click="toggleFullscreen">
            <Minimize2 v-if="isFullscreen" class="w-3.5 h-3.5" />
            <Maximize2 v-else class="w-3.5 h-3.5" />
            全屏
          </button>

          <button type="button" class="btn-outline" @click="openInNewWindow">
            独立打开
          </button>

          <button
            type="button"
            class="btn-outline p-1.5"
            title="立即刷新列表与额度"
            :disabled="loading"
            @click="fetchDashboard(true, true)"
          >
            <RefreshCw class="w-3.5 h-3.5" :class="{ 'animate-spin text-emerald-500': loading }" />
          </button>

          <button
            type="button"
            class="btn-outline tabular-nums"
            title="点击切换自动刷新间隔 (5s / 15s / 30s / 关闭)"
            @click="cycleAutoRefresh"
          >
            自动刷新: {{ autoRefreshSec > 0 ? `${autoRefreshSec}s` : '关闭' }}
          </button>

          <button type="button" class="btn-outline" @click="errorStatsOpen = true">
            <Activity class="w-3.5 h-3.5 text-rose-500" />
            503 统计
          </button>

          <button type="button" class="btn-outline" @click="pluginLogsOpen = true">
            <FileText class="w-3.5 h-3.5 text-slate-500" />
            插件日志
          </button>

          <button type="button" class="btn-outline" @click="openSettings('questions')">
            <SlidersHorizontal class="w-3.5 h-3.5 text-emerald-600 dark:text-emerald-400" />
            检测设置
          </button>

          <!-- Auto-scheduler quick pill -->
          <button
            type="button"
            class="inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors"
            :class="
              scheduler.enabled
                ? 'border-emerald-200 dark:border-emerald-800/80 bg-emerald-50/80 dark:bg-emerald-950/50 text-emerald-700 dark:text-emerald-300 hover:bg-emerald-100/70'
                : 'border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 text-slate-500 dark:text-slate-400 hover:text-slate-700'
            "
            :disabled="togglingScheduler"
            title="一键开启 / 暂停后台自动探测调度"
            @click="handleToggleScheduler"
          >
            <span
              class="w-1.5 h-1.5 rounded-full"
              :class="scheduler.enabled ? 'bg-emerald-500 animate-pulse' : 'bg-slate-300 dark:bg-slate-600'"
            />
            自动调度{{ scheduler.enabled ? '开' : '关' }}
          </button>

          <!-- Primary emerald CTA -->
          <button
            type="button"
            class="btn-primary"
            :disabled="probingAll"
            @click="handleProbeAll"
          >
            <Loader2 v-if="isGlobalProbing" class="w-3.5 h-3.5 animate-spin" />
            <Play v-else class="w-3.5 h-3.5 fill-current" />
            {{ isGlobalProbing ? '检测中...' : '立即全量检测' }}
          </button>
        </div>
      </section>

      <!-- Admin API Key missing banner -->
      <div
        v-if="!adminKeyConfigured && !showLogin"
        class="rounded-xl border border-amber-200 dark:border-amber-800/70 bg-amber-50/90 dark:bg-amber-950/35 px-4 py-2.5 flex flex-wrap items-center justify-between gap-2 text-xs text-amber-800 dark:text-amber-200"
      >
        <span>尚未配置 Sub2API Admin API Key，后台自动调度、账号同步与降智自动隔离功能将受限。</span>
        <button type="button" class="btn-outline py-1 border-amber-300 text-amber-800 dark:text-amber-200" @click="openSettings('request')">
          立即前往配置 →
        </button>
      </div>

      <!-- Load Error Banner -->
      <div
        v-if="loadError"
        class="rounded-xl border border-red-200 dark:border-red-900/70 bg-red-50 dark:bg-red-950/40 px-4 py-2.5 flex items-center justify-between gap-3 text-xs text-red-600 dark:text-red-300"
      >
        <span>同步失败：{{ loadError }}</span>
        <button type="button" class="btn-outline py-1" @click="fetchDashboard(true)">重试</button>
      </div>

      <!-- Main Table Card -->
      <section class="rounded-xl border border-emerald-100/90 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-card overflow-hidden flex flex-col flex-1">
        <!-- Row 3: Strategy Coverage Summary Strip (Screenshot 1) -->
        <div class="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 bg-[#f7fcf9] dark:bg-slate-800/60 border-b border-emerald-100/80 dark:border-slate-800 text-xs">
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1.5">
            <span class="inline-flex items-center gap-1.5 font-semibold text-slate-800 dark:text-slate-100 tabular-nums">
              <span class="w-1.5 h-1.5 rounded-full bg-emerald-500" />
              策略覆盖 {{ scheduler.covered_accounts }} 个账号
            </span>

            <span class="text-slate-400 dark:text-slate-500 tabular-nums">
              {{ scheduler.idle_accounts }} 个账号可检测
            </span>

            <select
              v-model="summaryPlatformFilter"
              class="rounded-md border border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800 px-2 py-0.5 text-[11.5px] text-slate-700 dark:text-slate-200 focus:border-emerald-400 focus:outline-none"
            >
              <option value="">通道: 全部</option>
              <option v-for="p in availablePlatforms" :key="p" :value="p">
                通道: {{ getPlatformMeta(p).label }}
              </option>
            </select>

            <span class="inline-flex items-center gap-1.5 text-slate-500 dark:text-slate-400">
              可用并发
              <span
                class="rounded-md px-2 py-0.5 text-[11px] font-bold tabular-nums"
                :class="
                  concurrencyPct >= 50
                    ? 'bg-emerald-100/80 text-emerald-700 dark:bg-emerald-950/60 dark:text-emerald-300'
                    : 'bg-amber-100/90 text-amber-700 dark:bg-amber-950/60 dark:text-amber-300'
                "
              >
                {{ scheduler.available_concurrency }}/{{ scheduler.total_concurrency }} · {{ concurrencyPct }}%
              </span>
            </span>

            <span class="text-slate-400 dark:text-slate-500 tabular-nums">
              {{ scheduler.unavailable_count }} 个不可用 (冷却 {{ scheduler.quarantined_count }})
            </span>

            <span class="text-slate-500 dark:text-slate-400 tabular-nums">
              检测中 {{ scheduler.running_probes }}/{{ scheduler.max_concurrency }}
            </span>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'upstream_503'
                  ? 'border-orange-500 bg-orange-500 text-white shadow-sm ring-2 ring-orange-500/25'
                  : summary.upstream_503_count > 0
                    ? 'border-orange-300/90 dark:border-orange-700/80 bg-orange-50/90 dark:bg-orange-950/50 text-orange-700 dark:text-orange-300 hover:bg-orange-100/80 dark:hover:bg-orange-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-orange-300 hover:text-orange-600'
              "
              title="点击按「上游 503」筛选账号（再次点击取消筛选）"
              @click="toggleResultFilter('upstream_503')"
            >
              <span
                class="w-1.5 h-1.5 rounded-full"
                :class="selectedResult === 'upstream_503' ? 'bg-white' : 'bg-[#f97316]'"
              />
              上游 503 {{ summary.upstream_503_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'minor_degraded'
                  ? 'border-amber-600 bg-amber-600 text-white shadow-sm ring-2 ring-amber-600/25'
                  : summary.minor_degraded_count > 0
                    ? 'border-amber-300/90 dark:border-amber-700/80 bg-amber-50/90 dark:bg-amber-950/50 text-amber-800 dark:text-amber-300 hover:bg-amber-100/80 dark:hover:bg-amber-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-amber-300 hover:text-amber-700'
              "
              title="点击按「微降智」筛选账号（再次点击取消筛选）"
              @click="toggleResultFilter('minor_degraded')"
            >
              <span
                class="w-1.5 h-1.5 rounded-full"
                :class="selectedResult === 'minor_degraded' ? 'bg-white' : 'bg-[#d97706]'"
              />
              微降智 {{ summary.minor_degraded_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'quota_paused'
                  ? 'border-indigo-500 bg-indigo-500 text-white shadow-sm ring-2 ring-indigo-500/25'
                  : summary.quota_guard_paused_count > 0
                    ? 'border-indigo-300/90 dark:border-indigo-700/80 bg-indigo-50/90 dark:bg-indigo-950/50 text-indigo-700 dark:text-indigo-300 hover:bg-indigo-100/80 dark:hover:bg-indigo-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-indigo-300 hover:text-indigo-600'
              "
              title="点击筛选「额度休眠中」账号（再次点击取消筛选）"
              @click="toggleResultFilter('quota_paused')"
            >
              <PauseCircle
                class="w-3 h-3"
                :class="selectedResult === 'quota_paused' ? 'text-white' : 'text-indigo-500'"
              />
              额度休眠 {{ summary.quota_guard_paused_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'passive_degraded'
                  ? 'border-rose-500 bg-rose-500 text-white shadow-sm ring-2 ring-rose-500/25'
                  : summary.passive_degraded_count > 0
                    ? 'border-rose-300/90 dark:border-rose-700/80 bg-rose-50/90 dark:bg-rose-950/50 text-rose-700 dark:text-rose-300 hover:bg-rose-100/80 dark:hover:bg-rose-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-rose-300 hover:text-rose-600'
              "
              title="点击筛选「被动降智命中」账号（再次点击取消筛选）"
              @click="toggleResultFilter('passive_degraded')"
            >
              <Radar
                class="w-3 h-3"
                :class="selectedResult === 'passive_degraded' ? 'text-white' : 'text-rose-500'"
              />
              被动降智 {{ summary.passive_degraded_count }}
            </button>

            <span
              v-if="summary.keepalive_today_count > 0"
              class="inline-flex items-center gap-1 rounded-full border border-teal-200/90 dark:border-teal-800/70 bg-teal-50/85 dark:bg-teal-950/45 px-2 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300 tabular-nums"
              title="今日已完成至少 1 次隔离期保活养号的账号数"
            >
              <HeartPulse class="w-3 h-3 text-teal-500" />
              今日保活 {{ summary.keepalive_today_count }}
            </span>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'pro100'
                  ? 'border-cyan-500 bg-cyan-600 text-white shadow-sm ring-2 ring-cyan-500/25'
                  : summary.pro100_count > 0
                    ? 'border-cyan-300/90 dark:border-cyan-700/80 bg-cyan-50/90 dark:bg-cyan-950/50 text-cyan-700 dark:text-cyan-300 hover:bg-cyan-100/80 dark:hover:bg-cyan-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-cyan-300 hover:text-cyan-700'
              "
              :title="`点击筛选当前档位为「Pro100」的账号（共 ${summary.pro100_count} 个；再次点击取消筛选）`"
              @click="toggleResultFilter('pro100')"
            >
              <span
                class="w-1.5 h-1.5 rounded-full"
                :class="selectedResult === 'pro100' ? 'bg-white' : 'bg-cyan-500'"
              />
              Pro100 {{ summary.pro100_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'pro200'
                  ? 'border-indigo-500 bg-indigo-600 text-white shadow-sm ring-2 ring-indigo-500/25'
                  : summary.pro200_count > 0
                    ? 'border-indigo-300/90 dark:border-indigo-700/80 bg-indigo-50/90 dark:bg-indigo-950/50 text-indigo-700 dark:text-indigo-300 hover:bg-indigo-100/80 dark:hover:bg-indigo-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-indigo-300 hover:text-indigo-700'
              "
              :title="`点击筛选当前档位为「Pro200」的账号（共 ${summary.pro200_count} 个；再次点击取消筛选）`"
              @click="toggleResultFilter('pro200')"
            >
              <span
                class="w-1.5 h-1.5 rounded-full"
                :class="selectedResult === 'pro200' ? 'bg-white' : 'bg-indigo-500'"
              />
              Pro200 {{ summary.pro200_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'pro500'
                  ? 'border-violet-600 bg-violet-600 text-white shadow-sm ring-2 ring-violet-600/25'
                  : summary.pro500_count > 0
                    ? 'border-violet-300/90 dark:border-violet-700/80 bg-violet-50/90 dark:bg-violet-950/50 text-violet-700 dark:text-violet-300 hover:bg-violet-100/80 dark:hover:bg-violet-950/80'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-violet-300 hover:text-violet-700'
              "
              :title="`点击筛选当前档位为「Pro500」的账号（共 ${summary.pro500_count} 个；再次点击取消筛选）`"
              @click="toggleResultFilter('pro500')"
            >
              <span
                class="w-1.5 h-1.5 rounded-full"
                :class="selectedResult === 'pro500' ? 'bg-white' : 'bg-violet-500'"
              />
              Pro500 {{ summary.pro500_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'pro200_eligible'
                  ? 'border-emerald-500 bg-gradient-to-r from-emerald-500 to-teal-500 text-white shadow-sm ring-2 ring-emerald-500/25'
                  : summary.pro200_eligible_count > 0
                    ? 'border-emerald-300/90 dark:border-emerald-700/80 bg-gradient-to-r from-emerald-50/95 to-amber-50/85 dark:from-emerald-950/55 dark:to-amber-950/35 text-emerald-800 dark:text-emerald-200 hover:from-emerald-100/90 hover:to-amber-100/80 dark:hover:from-emerald-950/80 dark:hover:to-amber-950/55'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-emerald-300 hover:text-emerald-700'
              "
              :title="`点击筛选「可升级 Pro200」达标账号（当前 ${summary.pro200_eligible_count} 个达标，已有 ${summary.pro100_count} 个 Pro100 / ${summary.pro200_count} 个 Pro200；再次点击取消筛选）`"
              @click="toggleResultFilter('pro200_eligible')"
            >
              <Crown
                class="w-3 h-3"
                :class="selectedResult === 'pro200_eligible' ? 'text-white' : 'text-amber-500'"
              />
              可升级 Pro200 {{ summary.pro200_eligible_count }}
            </button>

            <button
              type="button"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold transition-all tabular-nums"
              :class="
                selectedResult === 'pro500_eligible'
                  ? 'border-violet-500 bg-gradient-to-r from-indigo-500 to-violet-600 text-white shadow-sm ring-2 ring-violet-500/25'
                  : summary.pro500_eligible_count > 0
                    ? 'border-violet-300/90 dark:border-violet-700/80 bg-gradient-to-r from-indigo-50/95 to-violet-50/95 dark:from-indigo-950/55 dark:to-violet-950/50 text-violet-800 dark:text-violet-200 hover:from-indigo-100/90 hover:to-violet-100/90 dark:hover:from-indigo-950/80 dark:hover:to-violet-950/75'
                    : 'border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-800/90 text-slate-500 dark:text-slate-400 hover:border-violet-300 hover:text-violet-700'
              "
              :title="`点击筛选「可升级 Pro500」达标账号（当前 ${summary.pro500_eligible_count} 个达标，已有 ${summary.pro500_count} 个 Pro500；再次点击取消筛选）`"
              @click="toggleResultFilter('pro500_eligible')"
            >
              <Crown
                class="w-3 h-3"
                :class="selectedResult === 'pro500_eligible' ? 'text-white' : 'text-violet-500'"
              />
              可升级 Pro500 {{ summary.pro500_eligible_count }}
            </button>

            <button
              type="button"
              class="rounded-md border border-emerald-200/80 dark:border-emerald-800/70 bg-white dark:bg-slate-800/90 px-2 py-0.5 text-[11px] font-medium text-emerald-700 dark:text-emerald-300 hover:bg-emerald-50 dark:hover:bg-emerald-950/40 transition-colors tabular-nums"
              @click="openSettings('schedule')"
            >
              自动调度 · 复测 {{ scheduler.recovering_count }} · 冷却 {{ scheduler.quarantined_count }} · 手动 {{ scheduler.manual_count }}
            </button>
          </div>

          <div class="flex flex-wrap items-center gap-3 shrink-0">
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs font-semibold text-indigo-600 dark:text-indigo-400 hover:text-indigo-700 dark:hover:text-indigo-300 transition-colors"
              @click="openSettings('quota_guard')"
            >
              额度保护 →
            </button>
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs font-semibold text-rose-600 dark:text-rose-400 hover:text-rose-700 dark:hover:text-rose-300 transition-colors"
              @click="openSettings('passive_keepalive')"
            >
              被动/保活 →
            </button>
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs font-semibold text-amber-600 dark:text-amber-400 hover:text-amber-700 dark:hover:text-amber-300 transition-colors"
              @click="openSettings('pro_upgrade')"
            >
              Pro 养号 →
            </button>
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs font-semibold text-orange-600 dark:text-orange-400 hover:text-orange-700 dark:hover:text-orange-300 transition-colors"
              @click="openSettings('upstream_503')"
            >
              503 策略 →
            </button>
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs font-semibold text-emerald-600 dark:text-emerald-400 hover:text-emerald-700 dark:hover:text-emerald-300 transition-colors"
              @click="openSettings('channel')"
            >
              通道策略 →
            </button>
          </div>
        </div>

        <!-- 10-Column Data Table -->
        <div class="overflow-x-auto flex-1">
          <table class="w-full min-w-[1260px] text-left border-collapse">
            <thead>
              <tr class="border-b border-slate-100 dark:border-slate-800 bg-white dark:bg-slate-900 text-[11.5px] font-semibold text-slate-400 dark:text-slate-500">
                <th class="py-3 pl-4 pr-3 w-[196px]">
                  <button type="button" class="inline-flex items-center gap-1 hover:text-slate-700 dark:hover:text-slate-200" @click="toggleSort('name')">
                    账号名称 / 邮箱
                    <ArrowUpDown class="w-3 h-3" :class="sortField === 'name' ? 'text-emerald-500' : 'opacity-50'" />
                  </button>
                </th>
                <th class="py-3 px-2.5 w-[72px]">
                  <button type="button" class="inline-flex items-center gap-1 hover:text-slate-700 dark:hover:text-slate-200" @click="toggleSort('id')">
                    账号 ID
                    <ArrowUpDown class="w-3 h-3" :class="sortField === 'id' ? 'text-emerald-500' : 'opacity-50'" />
                  </button>
                </th>
                <th class="py-3 px-2.5 w-[164px]">平台 / 类型</th>
                <th class="py-3 px-2.5 w-[96px]">账号状态</th>
                <th class="py-3 px-2.5 w-[132px]">分组</th>
                <th class="py-3 px-2.5 w-[138px]">检测策略</th>
                <th class="py-3 px-2.5 w-[195px]">额度 (已用)</th>
                <th class="py-3 px-3 min-w-[270px]">智商检测</th>
                <th class="py-3 px-2.5 w-[86px]">
                  <button type="button" class="inline-flex items-center gap-1 hover:text-slate-700 dark:hover:text-slate-200" @click="toggleSort('last_used_at')">
                    最近使用
                    <ArrowUpDown class="w-3 h-3" :class="sortField === 'last_used_at' ? 'text-emerald-500' : 'opacity-50'" />
                  </button>
                </th>
                <th class="py-3 pl-2.5 pr-4 w-[178px] text-right">操作</th>
              </tr>
            </thead>

            <tbody class="divide-y divide-slate-100/90 dark:divide-slate-800/80 text-xs">
              <!-- Initial loading skeleton -->
              <tr v-if="!initialLoaded && loading">
                <td colspan="10" class="py-20 text-center text-slate-400">
                  <div class="inline-flex flex-col items-center gap-2">
                    <Loader2 class="w-6 h-6 animate-spin text-emerald-500" />
                    <span>正在同步 Sub2API 账号检测面板...</span>
                  </div>
                </td>
              </tr>

              <!-- Empty state -->
              <tr v-else-if="filteredAccounts.length === 0">
                <td colspan="10" class="py-16 text-center text-slate-400">
                  {{ allAccounts.length === 0 ? '暂无同步到的账号数据，请检查检测设置中的 Admin API Key 配置' : '当前筛选条件下没有匹配的账号' }}
                </td>
              </tr>

              <!-- Account Rows -->
              <tr
                v-for="acc in filteredAccounts"
                :key="acc.id"
                class="group hover:bg-emerald-50/25 dark:hover:bg-slate-800/40 transition-colors align-middle"
              >
                <!-- 1. Name / Email -->
                <td class="py-3.5 pl-4 pr-3 max-w-[220px]">
                  <div class="font-semibold text-[13px] text-slate-800 dark:text-slate-100 truncate" :title="acc.name">
                    {{ acc.name }}
                  </div>
                  <div
                    v-if="acc.email"
                    class="mt-0.5 text-[11px] text-slate-400 dark:text-slate-500 truncate"
                    :title="acc.email"
                  >
                    {{ acc.email }}
                  </div>
                  <div
                    v-if="acc.error_message"
                    class="mt-1 text-[10.5px] text-rose-500 truncate"
                    :title="acc.error_message"
                  >
                    {{ acc.error_message }}
                  </div>
                </td>

                <!-- 2. Account ID -->
                <td class="py-3.5 px-2.5 font-mono text-xs text-slate-500 dark:text-slate-400 tabular-nums">
                  #{{ acc.id }}
                </td>

                <!-- 3. Platform / Type / Plan -->
                <td class="py-3.5 px-2.5">
                  <div class="flex flex-col items-start gap-1">
                    <span
                      class="inline-flex items-center rounded-md border px-2 py-0.5 text-[11px] font-semibold leading-none"
                      :class="getPlatformMeta(acc.platform).badgeClass"
                    >
                      {{ getPlatformMeta(acc.platform).label }}
                    </span>
                    <span class="text-[11px] text-slate-500 dark:text-slate-400">
                      {{ formatAccountType(acc.type) }}
                    </span>
                    <div
                      v-if="displayPlanType(acc) || acc.subscription_expires_at"
                      class="flex items-center gap-1 flex-wrap"
                    >
                      <span
                        v-if="displayPlanType(acc)"
                        class="rounded px-1.5 py-0.5 text-[10px] font-semibold leading-none"
                        :class="[
                          getPlanBadgeClass(displayPlanType(acc)),
                          planBadgeTitle(acc) ? 'cursor-help' : ''
                        ]"
                        :title="planBadgeTitle(acc)"
                      >
                        {{ formatPlanBadge(displayPlanType(acc)) }}
                      </span>
                      <span
                        v-if="formatExpiryCountdown(acc.subscription_expires_at, nowMs)"
                        class="text-[10.5px] tabular-nums"
                        :class="
                          formatExpiryCountdown(acc.subscription_expires_at, nowMs)?.urgent
                            ? 'text-amber-600 dark:text-amber-400 font-medium'
                            : 'text-slate-400 dark:text-slate-500'
                        "
                      >
                        {{ formatExpiryCountdown(acc.subscription_expires_at, nowMs)?.text }}
                      </span>
                    </div>

                    <!-- Pro Upgrade Eligibility Badge -->
                    <div
                      v-if="acc.pro_upgrade && acc.pro_upgrade.status !== 'not_applicable'"
                      class="flex items-center gap-1 flex-wrap pt-0.5"
                    >
                      <span
                        v-if="acc.pro_upgrade.status === 'already_pro'"
                        class="inline-flex items-center gap-1 rounded-md border border-violet-400/70 dark:border-violet-600/80 bg-gradient-to-r from-violet-900 via-purple-900 to-amber-900/90 dark:from-violet-950 dark:via-purple-950 dark:to-amber-950/80 px-1.5 py-0.5 text-[10px] font-semibold text-amber-200 leading-none whitespace-nowrap cursor-help shadow-sm"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        <Crown class="w-2.5 h-2.5 text-amber-400 shrink-0" />
                        已是 Pro500
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'eligible' && acc.pro_upgrade.target_tier === 'pro500'"
                        class="inline-flex items-center gap-1 rounded-md border border-violet-300/90 dark:border-violet-700/80 bg-gradient-to-r from-indigo-50/95 to-violet-50/95 dark:from-indigo-950/60 dark:to-violet-950/60 px-1.5 py-0.5 text-[10px] font-semibold text-violet-700 dark:text-violet-200 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        <span class="w-1.5 h-1.5 rounded-full bg-violet-500 shrink-0" />
                        可升级 Pro500 · {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'eligible' && acc.pro_upgrade.current_tier === 'pro100'"
                        class="inline-flex items-center gap-1 rounded-md border border-cyan-300/90 dark:border-cyan-700/80 bg-gradient-to-r from-cyan-50/95 to-emerald-50/95 dark:from-cyan-950/60 dark:to-emerald-950/60 px-1.5 py-0.5 text-[10px] font-semibold text-teal-700 dark:text-cyan-200 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        <span class="w-1.5 h-1.5 rounded-full bg-cyan-500 shrink-0" />
                        Pro100 可升 Pro200 · {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'eligible'"
                        class="inline-flex items-center gap-1 rounded-md border border-emerald-300/90 dark:border-emerald-700/80 bg-emerald-50/95 dark:bg-emerald-950/60 px-1.5 py-0.5 text-[10px] font-semibold text-emerald-700 dark:text-emerald-300 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        <span class="w-1.5 h-1.5 rounded-full bg-emerald-500 shrink-0" />
                        可升级 Pro200 · {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'tracking' && acc.pro_upgrade.target_tier === 'pro500'"
                        class="inline-flex items-center gap-1 rounded-md border border-indigo-200/90 dark:border-indigo-700/70 bg-indigo-50/85 dark:bg-indigo-950/50 px-1.5 py-0.5 text-[10px] font-medium text-indigo-700 dark:text-indigo-300 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        Pro200 养号 {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天{{
                          acc.pro_upgrade.eligible_date_hkt ? ` · ${formatShortMonthDay(acc.pro_upgrade.eligible_date_hkt)}` : ''
                        }}
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'tracking' && acc.pro_upgrade.current_tier === 'pro100'"
                        class="inline-flex items-center gap-1 rounded-md border border-cyan-200/90 dark:border-cyan-700/70 bg-cyan-50/85 dark:bg-cyan-950/50 px-1.5 py-0.5 text-[10px] font-medium text-cyan-700 dark:text-cyan-300 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        Pro100 养号 {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天{{
                          acc.pro_upgrade.eligible_date_hkt ? ` · ${formatShortMonthDay(acc.pro_upgrade.eligible_date_hkt)}` : ''
                        }}
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'tracking'"
                        class="inline-flex items-center gap-1 rounded-md border border-sky-200/90 dark:border-sky-800/70 bg-sky-50/80 dark:bg-sky-950/45 px-1.5 py-0.5 text-[10px] font-medium text-sky-700 dark:text-sky-300 leading-none tabular-nums whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        养号 {{ acc.pro_upgrade.clean_days }}/{{ acc.pro_upgrade.required_days }}天{{
                          acc.pro_upgrade.eligible_date_hkt ? ` · ${formatShortMonthDay(acc.pro_upgrade.eligible_date_hkt)}` : ''
                        }}
                      </span>

                      <span
                        v-else-if="acc.pro_upgrade.status === 'blocked'"
                        class="inline-flex items-center gap-1 rounded-md border border-rose-200/80 dark:border-rose-900/70 bg-rose-50/70 dark:bg-rose-950/35 px-1.5 py-0.5 text-[10px] font-medium text-rose-600/90 dark:text-rose-300/90 leading-none whitespace-nowrap cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        {{
                          acc.pro_upgrade.target_tier === 'pro500'
                            ? 'Pro200 受阻'
                            : acc.pro_upgrade.current_tier === 'pro100'
                              ? 'Pro100 受阻'
                              : '养号受阻'
                        }}
                      </span>

                      <span
                        v-if="
                          acc.pro_upgrade.has_503_warning &&
                          (acc.pro_upgrade.status === 'tracking' || acc.pro_upgrade.status === 'eligible')
                        "
                        class="inline-flex items-center gap-0.5 rounded border border-orange-200/90 dark:border-orange-800/70 bg-orange-50/90 dark:bg-orange-950/55 px-1 py-[1px] text-[9.5px] font-semibold text-orange-600 dark:text-orange-300 leading-none tabular-nums cursor-help"
                        :title="formatProUpgradeTooltip(acc.pro_upgrade, acc.checker.health_state)"
                      >
                        <span class="w-1 h-1 rounded-full bg-[#f97316]" />
                        503
                      </span>
                    </div>
                  </div>
                </td>

                <!-- 4. Account Status (Schedulable switch + concurrency) -->
                <td class="py-3.5 px-2.5">
                  <div class="flex flex-col items-start gap-1">
                    <button
                      type="button"
                      role="switch"
                      :aria-checked="acc.schedulable"
                      :disabled="togglingSchedulableIds[acc.id]"
                      class="relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 focus:outline-none disabled:opacity-50"
                      :class="acc.schedulable ? 'bg-emerald-500' : 'bg-slate-200 dark:bg-slate-700'"
                      :title="acc.schedulable ? '点击暂停接单调度' : '点击开启接单调度'"
                      @click="handleToggleSchedulable(acc)"
                    >
                      <span
                        class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
                        :class="acc.schedulable ? 'translate-x-4' : 'translate-x-0'"
                      />
                    </button>
                    <span
                      class="text-[11px] font-medium"
                      :class="acc.schedulable ? 'text-slate-600 dark:text-slate-300' : 'text-slate-400'"
                    >
                      {{ acc.schedulable ? '调度开启' : '调度关闭' }}
                    </span>
                    <span class="text-[10.5px] text-slate-400 dark:text-slate-500 tabular-nums">
                      并发 {{ acc.current_concurrency }}/{{ acc.concurrency }}
                    </span>
                  </div>
                </td>

                <!-- 5. Groups + Quarantine / Recovery Pills -->
                <td class="py-3.5 px-2.5">
                  <div class="flex flex-col items-start gap-1">
                    <div class="flex flex-wrap gap-1">
                      <span
                        v-for="g in acc.groups"
                        :key="g.id"
                        class="inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium"
                        :class="
                          isMinorDegradedGroup(g)
                            ? 'bg-amber-50 text-amber-800 border border-amber-300/80 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-700/70'
                            : isDegradedGroup(g)
                              ? 'bg-rose-50 text-rose-600 border border-rose-200/80 dark:bg-rose-950/50 dark:text-rose-300 dark:border-rose-800/60'
                              : 'bg-emerald-50/90 text-emerald-700 border border-emerald-200/60 dark:bg-emerald-950/40 dark:text-emerald-300 dark:border-emerald-800/60'
                        "
                      >
                        {{ g.name }}
                      </span>
                      <span v-if="acc.groups.length === 0" class="text-[11px] text-slate-400">未分组</span>
                    </div>

                    <span
                      v-if="acc.checker.health_state === 'minor_degraded' && acc.checker.minor_retest_status === 'passed_stay'"
                      class="inline-flex items-center rounded-md bg-amber-50 dark:bg-amber-950/50 border border-amber-300/80 dark:border-amber-700/70 px-1.5 py-0.5 text-[10.5px] font-semibold text-amber-800 dark:text-amber-300"
                    >
                      微降智 · 复测正常
                    </span>

                    <span
                      v-else-if="acc.checker.health_state === 'minor_degraded'"
                      class="inline-flex items-center rounded-md bg-amber-100/90 dark:bg-amber-950/60 border border-amber-300/80 dark:border-amber-700/70 px-1.5 py-0.5 text-[10.5px] font-semibold text-amber-800 dark:text-amber-300 tabular-nums"
                    >
                      微降智 · 待复测{{ acc.checker.minor_retest_at ? ` · ${formatCooldownRemaining(acc.checker.minor_retest_at, nowMs)}` : '' }}
                    </span>

                    <span
                      v-else-if="acc.checker.health_state === 'quarantined'"
                      class="inline-flex items-center rounded-md bg-amber-100/90 dark:bg-amber-950/60 border border-amber-200/80 dark:border-amber-800/70 px-1.5 py-0.5 text-[10.5px] font-semibold text-amber-800 dark:text-amber-300 tabular-nums"
                    >
                      隔离冷却 · {{ formatCooldownRemaining(acc.checker.quarantine_until, nowMs) }}
                    </span>

                    <span
                      v-else-if="acc.checker.health_state === 'recovering'"
                      class="inline-flex items-center rounded-md bg-amber-100/90 dark:bg-amber-950/60 border border-amber-200/80 dark:border-amber-800/70 px-1.5 py-0.5 text-[10.5px] font-semibold text-amber-800 dark:text-amber-300 tabular-nums"
                    >
                      复测 · {{ acc.checker.recovery_pass_count }}/{{ acc.checker.recovery_required || 1 }}
                    </span>

                    <span
                      v-else-if="acc.checker.health_state === 'manual_hold'"
                      class="inline-flex items-center rounded-md bg-rose-100 dark:bg-rose-950/70 border border-rose-200 dark:border-rose-800 px-1.5 py-0.5 text-[10.5px] font-semibold text-rose-700 dark:text-rose-300"
                    >
                      持续降智 · 待人工
                    </span>

                    <span
                      v-if="acc.checker.isolation_proxy_applied"
                      class="inline-flex items-center gap-1 rounded-md bg-sky-50/95 dark:bg-sky-950/50 border border-sky-200/90 dark:border-sky-800/70 px-1.5 py-0.5 text-[10px] font-medium text-sky-700 dark:text-sky-300 leading-none whitespace-nowrap cursor-help"
                      :title="formatIsolationProxyTooltip(acc.checker)"
                    >
                      <Network class="w-2.5 h-2.5 shrink-0" />
                      已切隔离代理
                    </span>
                  </div>
                </td>

                <!-- 6. Strategy + Countdown -->
                <td class="py-3.5 px-2.5">
                  <div class="flex flex-col items-start gap-1">
                    <span
                      class="inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-semibold"
                      :class="
                        acc.checker.strategy_name
                          ? 'bg-emerald-50 text-emerald-700 dark:bg-emerald-950/50 dark:text-emerald-300'
                          : 'bg-slate-100 text-slate-500 dark:bg-slate-800 dark:text-slate-400'
                      "
                    >
                      {{ acc.checker.strategy_name || '默认策略' }}
                    </span>
                    <span class="text-[11px] text-slate-500 dark:text-slate-400">
                      {{ strategyModeLabel(acc) }}
                    </span>
                    <span
                      class="text-[10.5px] tabular-nums"
                      :class="
                        acc.checker.is_probing || probingAccountIds[acc.id]
                          ? 'text-emerald-600 dark:text-emerald-400 font-medium'
                          : 'text-slate-400 dark:text-slate-500'
                      "
                    >
                      {{ nextCheckLabel(acc) }}
                    </span>
                  </div>
                </td>

                <!-- 7. Quota (5h / 7d) -->
                <td class="py-3.5 px-2.5">
                  <div class="space-y-1">
                    <QuotaCell
                      :quota="acc.quota"
                      :now-ms="nowMs"
                      :refreshing="refreshingUsageIds[acc.id]"
                      @refresh="handleRefreshSingleUsage(acc)"
                    />
                    <span
                      v-if="acc.checker.quota_guard_paused"
                      class="inline-flex items-center gap-1 rounded-md border border-indigo-200/90 dark:border-indigo-700/80 bg-indigo-50/95 dark:bg-indigo-950/60 px-1.5 py-0.5 text-[10.5px] font-semibold text-indigo-700 dark:text-indigo-300 leading-none tabular-nums whitespace-nowrap cursor-help"
                      :title="formatQuotaGuardTooltip(acc.checker)"
                    >
                      <PauseCircle class="w-3 h-3 text-indigo-500 shrink-0" />
                      {{ formatQuotaGuardBadgeLabel(acc.checker, nowMs) }}
                    </span>
                  </div>
                </td>

                <!-- 8. IQ Probe (Status + Timeline + Sparklines) -->
                <td class="py-3.5 px-3">
                  <div class="space-y-0.5">
                    <!-- Main status line -->
                    <div class="flex items-center gap-2 flex-wrap">
                      <span
                        class="text-[13px] font-bold leading-tight"
                        :class="getHealthMeta(acc.checker.health_state).textClass"
                      >
                        {{ healthStatusHeadline(acc) }}
                      </span>
                      <span
                        v-if="acc.checker.is_probing || probingAccountIds[acc.id]"
                        class="inline-flex items-center gap-1 rounded-full bg-emerald-50 dark:bg-emerald-950/60 px-1.5 py-0.5 text-[10px] font-medium text-emerald-600 dark:text-emerald-400"
                      >
                        <Loader2 class="w-2.5 h-2.5 animate-spin" />
                        检测中
                      </span>
                      <span
                        v-if="
                          acc.checker.last_passive_signal_status === 'degraded' ||
                          acc.checker.passive_degraded_streak > 0
                        "
                        class="inline-flex items-center gap-1 rounded-md border border-rose-200/90 dark:border-rose-800/70 bg-rose-50/90 dark:bg-rose-950/55 px-1.5 py-0.5 text-[10px] font-semibold text-rose-700 dark:text-rose-300 leading-none tabular-nums cursor-help"
                        :title="formatPassiveSignalTooltip(acc.checker)"
                      >
                        <Radar class="w-2.5 h-2.5 text-rose-500 shrink-0" />
                        被动降智{{ acc.checker.passive_degraded_streak > 1 ? ` ×${acc.checker.passive_degraded_streak}` : '' }}
                      </span>
                      <span
                        v-if="
                          (acc.checker.health_state === 'quarantined' ||
                            acc.checker.health_state === 'minor_degraded') &&
                          (acc.checker.keepalive_daily_count > 0 ||
                            Boolean(acc.checker.last_keepalive_at) ||
                            Boolean(acc.checker.keepalive_last_status))
                        "
                        class="inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[10px] font-semibold leading-none tabular-nums cursor-help"
                        :class="
                          acc.checker.keepalive_last_status === 'ok'
                            ? 'border-teal-200/90 dark:border-teal-800/70 bg-teal-50/90 dark:bg-teal-950/50 text-teal-700 dark:text-teal-300'
                            : 'border-amber-200/90 dark:border-amber-800/70 bg-amber-50/90 dark:bg-amber-950/50 text-amber-700 dark:text-amber-300'
                        "
                        :title="formatKeepaliveTooltip(acc.checker)"
                      >
                        <HeartPulse class="w-2.5 h-2.5 shrink-0" />
                        保活 {{ acc.checker.keepalive_daily_count }}/{{ acc.checker.keepalive_total_count }}
                      </span>
                    </div>

                    <!-- Upstream 503 streak & retry detail -->
                    <div
                      v-if="acc.checker.health_state === 'upstream_503'"
                      class="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[11px] text-orange-600 dark:text-orange-400 tabular-nums"
                    >
                      <span class="font-semibold">
                        连续 503: {{ acc.checker.consecutive_503 }}{{ upstream503Threshold != null ? ` / ${upstream503Threshold}` : ' 次' }}
                      </span>
                      <span v-if="acc.checker.next_check_at" class="text-orange-500/90 dark:text-orange-300/80">
                        · {{ formatCountdownFuture(acc.checker.next_check_at, nowMs) }}
                      </span>
                    </div>

                    <!-- Minor degraded retest / reason detail -->
                    <div
                      v-else-if="acc.checker.health_state === 'minor_degraded'"
                      class="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[11px] text-amber-700 dark:text-amber-300 tabular-nums"
                    >
                      <span v-if="acc.checker.minor_retest_status === 'passed_stay'" class="font-medium">
                        {{
                          acc.checker.next_check_at
                            ? `定期复检：${formatCountdownFuture(acc.checker.next_check_at, nowMs).replace(/^下次\s*/, '')}`
                            : '已复测通过，停留微降智观察'
                        }}
                      </span>
                      <span v-else-if="acc.checker.minor_retest_at || acc.checker.next_check_at" class="font-medium">
                        复测倒计时：{{
                          formatCountdownFuture(acc.checker.minor_retest_at || acc.checker.next_check_at, nowMs).replace(
                            /^下次\s*/,
                            ''
                          )
                        }}
                      </span>
                      <span
                        v-if="acc.checker.minor_reason"
                        class="text-amber-600/85 dark:text-amber-400/80 truncate max-w-[240px]"
                        :title="acc.checker.minor_reason"
                      >
                        · {{ acc.checker.minor_reason }}
                      </span>
                    </div>

                    <!-- Summary line -->
                    <div class="text-[11px] text-slate-400 dark:text-slate-500 tabular-nums">
                      正常 {{ acc.checker.summary_passed }}/{{ acc.checker.summary_total }} 题
                      <span v-if="acc.checker.strategy_name"> · {{ acc.checker.strategy_name }}</span>
                    </div>

                    <!-- State timeline axis -->
                    <div
                      v-if="acc.checker.state_timeline && acc.checker.state_timeline.length > 0"
                      class="flex items-center flex-wrap gap-x-1 text-[11px] leading-snug"
                    >
                      <span class="text-slate-400 dark:text-slate-500 mr-0.5">状态时长</span>
                      <template v-for="(seg, sIdx) in acc.checker.state_timeline.slice(-4)" :key="sIdx">
                        <span v-if="sIdx > 0" class="text-slate-300 dark:text-slate-600">→</span>
                        <span class="font-medium tabular-nums" :class="formatTimelineSegment(seg).colorClass">
                          {{ formatTimelineSegment(seg).label }}
                        </span>
                      </template>
                    </div>

                    <!-- Per-question sparklines -->
                    <div class="pt-0.5">
                      <SparklineRow
                        v-for="q in sparklineQuestionsForAccount(acc)"
                        :key="q.id"
                        :question-id="q.id"
                        :question-name="q.name"
                        :items="acc.checker.sparklines?.[q.id] || []"
                        @inspect="(qId) => openHistory(acc, qId)"
                      />
                    </div>
                  </div>
                </td>

                <!-- 9. Last Used -->
                <td class="py-3.5 px-2.5 text-xs text-slate-500 dark:text-slate-400 tabular-nums whitespace-nowrap">
                  {{ formatRelativePast(acc.last_used_at, nowMs) }}
                </td>

                <!-- 10. Actions -->
                <td class="py-3.5 pl-2.5 pr-4 text-right whitespace-nowrap">
                  <div class="inline-flex items-center gap-2.5 text-xs font-medium">
                    <button
                      type="button"
                      class="text-emerald-600 dark:text-emerald-400 hover:text-emerald-700 dark:hover:text-emerald-300 disabled:opacity-50 transition-colors"
                      :disabled="testingAccountIds[acc.id]"
                      @click="handleConnectTest(acc)"
                    >
                      {{ testingAccountIds[acc.id] ? '测试中...' : '连接测试' }}
                    </button>
                    <button
                      type="button"
                      class="text-emerald-600 dark:text-emerald-400 hover:text-emerald-700 dark:hover:text-emerald-300 disabled:opacity-50 transition-colors"
                      :disabled="probingAccountIds[acc.id]"
                      @click="handleProbeSingle(acc)"
                    >
                      {{ probingAccountIds[acc.id] ? '检测中...' : '立即检测' }}
                    </button>
                    <button
                      type="button"
                      class="text-slate-600 dark:text-slate-300 hover:text-emerald-600 dark:hover:text-emerald-400 transition-colors"
                      @click="openHistory(acc)"
                    >
                      日志
                    </button>
                    <button
                      type="button"
                      class="text-slate-600 dark:text-slate-300 hover:text-emerald-600 dark:hover:text-emerald-400 transition-colors"
                      @click="openAccountSetting(acc)"
                    >
                      设置
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Bottom Legend Bar (Screenshot 1) -->
        <footer class="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 border-t border-slate-100 dark:border-slate-800 bg-slate-50/50 dark:bg-slate-900/90 text-[11px] text-slate-500 dark:text-slate-400">
          <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
            <span v-for="leg in legendItems" :key="leg.status" class="inline-flex items-center gap-1.5">
              <span
                class="inline-block w-[4px] h-[11px] rounded-[1.5px]"
                :style="{ backgroundColor: STATUS_COLORS[leg.status] }"
              />
              {{ leg.label }}
            </span>
          </div>
          <span class="text-slate-400 dark:text-slate-500">
            最近 20 次 · 悬停看详情 · 点击看完整历史
          </span>
        </footer>
      </section>
    </div>

    <!-- Overlays, Modals & Drawers -->
    <LoginOverlay v-if="showLogin" @authenticated="handleAuthenticated" />

    <SettingsModal
      :open="settingsOpen"
      :initial-tab="settingsInitialTab"
      :accounts="allAccounts"
      :groups="groups"
      @close="settingsOpen = false"
      @saved="checkHealth(); fetchUpstream503Config(); fetchDashboard(false)"
    />

    <HistoryDrawer
      :open="historyOpen"
      :account="historyAccount"
      :questions="dashboard?.questions || []"
      :initial-question-id="historyQuestionId"
      @close="historyOpen = false"
      @probed="fetchDashboard(false)"
    />

    <AccountSettingModal
      :open="accountSettingOpen"
      :account="accountSettingTarget"
      :groups="groups"
      :now-ms="nowMs"
      @close="accountSettingOpen = false"
      @updated="fetchDashboard(false)"
    />

    <ErrorStatsModal
      :open="errorStatsOpen"
      @close="errorStatsOpen = false"
    />

    <PluginLogsDrawer
      :open="pluginLogsOpen"
      @close="pluginLogsOpen = false"
    />

    <ToastContainer />
  </div>
</template>
