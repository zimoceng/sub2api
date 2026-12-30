<script setup lang="ts">
import { computed } from 'vue'
import { AlertTriangle, ArrowRight, CheckCircle2, Loader2, Network, ShieldAlert, ShieldCheck, Sparkles, Trash2 } from 'lucide-vue-next'
import type {
  IsolationProxySettings,
  NamingConfig,
  ProxyItem,
  QuestionConfig,
  Upstream503Settings
} from '@/types'

const props = defineProps<{
  config: Upstream503Settings
  isolationProxy: IsolationProxySettings
  proxies: ProxyItem[]
  proxiesLoading?: boolean
  questions: QuestionConfig[]
  naming?: NamingConfig
}>()

const emit = defineEmits<{
  (e: 'update:config', value: Upstream503Settings): void
  (e: 'update:isolationProxy', value: IsolationProxySettings): void
}>()

function patch(p: Partial<Upstream503Settings>) {
  emit('update:config', { ...props.config, ...p })
}

function patchIsolation(p: Partial<IsolationProxySettings>) {
  emit('update:isolationProxy', { ...props.isolationProxy, ...p })
}

function tryIntInRange(raw: string, min: number, max: number): number | null {
  if (raw.trim() === '') return null
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n) || n < min || n > max) return null
  return n
}

function clampInt(raw: string, min: number, max: number, fallback: number): number {
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return fallback
  return Math.min(max, Math.max(min, n))
}

const minorGroupName = computed(() => props.naming?.minor_degraded_group_name?.trim() || '微降智')
const degradedGroupName = computed(() => props.naming?.degraded_group_name?.trim() || '降智隔离')

const selectedQuestionName = computed(() => {
  const found = props.questions.find((q) => q.id === props.config.retest_question_id)
  return found ? found.name : props.config.retest_question_id || '糖果推理'
})

const hasSelectedQuestionInList = computed(() =>
  props.questions.some((q) => q.id === props.config.retest_question_id)
)

const selectedProxyIdSet = computed(() => new Set(props.isolationProxy.isolation_proxy_ids || []))
const selectedRecoveryProxyIdSet = computed(() => new Set(props.isolationProxy.recovery_proxy_ids || []))

const badProxies = computed(() => props.proxies.filter((p) => p.name.startsWith('差-')))

const availableRecoveryProxies = computed(() =>
  props.proxies.filter((p) => !selectedProxyIdSet.value.has(p.id))
)

const recommendedRecoveryProxies = computed(() =>
  availableRecoveryProxies.value.filter(
    (p) =>
      (!p.status || p.status.toLowerCase() === 'active') &&
      (p.name.includes('复出') || (p.name.startsWith('优-') && p.account_count === 0))
  )
)

const missingSavedProxyIds = computed(() => {
  const existing = new Set(props.proxies.map((p) => p.id))
  return (props.isolationProxy.isolation_proxy_ids || []).filter((id) => !existing.has(id))
})

const missingSavedRecoveryProxyIds = computed(() => {
  const existing = new Set(props.proxies.map((p) => p.id))
  return (props.isolationProxy.recovery_proxy_ids || []).filter((id) => !existing.has(id))
})

function isBadProxy(p: ProxyItem): boolean {
  return p.name.startsWith('差-')
}

function isRecoveryNamedProxy(p: ProxyItem): boolean {
  return p.name.includes('复出')
}

function isGoodProxy(p: ProxyItem): boolean {
  return p.name.startsWith('优-')
}

function isRecoveryHighlightProxy(p: ProxyItem): boolean {
  return isRecoveryNamedProxy(p) || isGoodProxy(p)
}

function isProxySelected(pid: number): boolean {
  return selectedProxyIdSet.value.has(pid)
}

function isRecoveryProxySelected(pid: number): boolean {
  return selectedRecoveryProxyIdSet.value.has(pid)
}

function toggleProxy(pid: number) {
  const current = props.isolationProxy.isolation_proxy_ids || []
  const adding = !current.includes(pid)
  const next = adding ? [...current, pid] : current.filter((id) => id !== pid)
  if (adding && (props.isolationProxy.recovery_proxy_ids || []).includes(pid)) {
    patchIsolation({
      isolation_proxy_ids: next,
      recovery_proxy_ids: (props.isolationProxy.recovery_proxy_ids || []).filter((id) => id !== pid)
    })
    return
  }
  patchIsolation({ isolation_proxy_ids: next })
}

function selectAllBadProxies() {
  const badIds = badProxies.value.map((p) => p.id)
  if (badIds.length === 0) return
  const merged = Array.from(new Set([...(props.isolationProxy.isolation_proxy_ids || []), ...badIds]))
  const badSet = new Set(merged)
  const cleanedRecovery = (props.isolationProxy.recovery_proxy_ids || []).filter((id) => !badSet.has(id))
  patchIsolation({ isolation_proxy_ids: merged, recovery_proxy_ids: cleanedRecovery })
}

function clearSelectedProxies() {
  patchIsolation({ isolation_proxy_ids: [] })
}

function toggleRecoveryProxy(pid: number) {
  if (selectedProxyIdSet.value.has(pid)) return
  const current = props.isolationProxy.recovery_proxy_ids || []
  const next = current.includes(pid)
    ? current.filter((id) => id !== pid)
    : [...current, pid]
  patchIsolation({ recovery_proxy_ids: next })
}

function selectRecommendedRecoveryProxies() {
  const recIds = recommendedRecoveryProxies.value.map((p) => p.id)
  if (recIds.length === 0) return
  const merged = Array.from(new Set([...(props.isolationProxy.recovery_proxy_ids || []), ...recIds]))
  patchIsolation({ recovery_proxy_ids: merged })
}

function clearSelectedRecoveryProxies() {
  patchIsolation({ recovery_proxy_ids: [] })
}

function formatProxyEndpoint(p: ProxyItem): string {
  if (!p.host) return '-'
  return p.port != null ? `${p.host}:${p.port}` : p.host
}
</script>

<template>
  <div class="space-y-5">
    <!-- Header + Master Toggle -->
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">上游 503 分类与微降智复测策略</h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          将上游 HTTP 503 异常与普通错误独立追踪；连续触发阈值后自动归入「{{ minorGroupName }}」等待指定题目复测，避免误伤又及时隔离真实降智账号。
        </p>
      </div>

      <label
        class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
        :class="
          config.enabled
            ? 'border-orange-200 dark:border-orange-800/70 bg-orange-50/80 dark:bg-orange-950/40'
            : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
        "
      >
        <span
          class="text-xs font-semibold"
          :class="config.enabled ? 'text-orange-700 dark:text-orange-300' : 'text-slate-500 dark:text-slate-400'"
        >
          {{ config.enabled ? '503 自动处置已开启' : '503 自动处置已关闭' }}
        </span>
        <button
          type="button"
          role="switch"
          :aria-checked="config.enabled"
          class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
          :class="config.enabled ? 'bg-[#f97316]' : 'bg-slate-300 dark:bg-slate-700'"
          @click="patch({ enabled: !config.enabled })"
        >
          <span
            class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
            :class="config.enabled ? 'translate-x-4' : 'translate-x-0'"
          />
        </button>
      </label>
    </div>

    <!-- Visual State-Machine Flow Summary Card -->
    <div class="rounded-xl border border-amber-200/90 dark:border-amber-800/60 bg-gradient-to-br from-orange-50/70 via-amber-50/50 to-white dark:from-orange-950/30 dark:via-amber-950/20 dark:to-slate-900/60 p-4 space-y-3">
      <div class="flex items-center justify-between gap-2">
        <span class="inline-flex items-center gap-1.5 text-xs font-bold text-amber-900 dark:text-amber-200">
          <AlertTriangle class="w-3.5 h-3.5 text-[#f97316]" />
          503 → 微降智状态机流程预览
        </span>
        <span
          v-if="!config.enabled"
          class="rounded-full bg-slate-200/80 dark:bg-slate-700 px-2 py-0.5 text-[10.5px] font-medium text-slate-600 dark:text-slate-300"
        >
          当前已关闭自动迁移，仅标记「上游 503」
        </span>
      </div>

      <div class="flex flex-wrap items-center gap-1.5 text-[11.5px] leading-relaxed">
        <span class="inline-flex items-center gap-1 rounded-lg border border-orange-200 dark:border-orange-800/70 bg-white/90 dark:bg-slate-800/90 px-2.5 py-1 font-semibold text-orange-700 dark:text-orange-300 tabular-nums">
          连续 {{ config.consecutive_threshold }} 次 503
          <span class="font-normal text-[10.5px] text-orange-500/90">（每 {{ config.retry_interval_min }} 分重试）</span>
        </span>
        <ArrowRight class="w-3.5 h-3.5 text-amber-500 shrink-0" />
        <span class="inline-flex items-center gap-1 rounded-lg border border-amber-300/80 dark:border-amber-700/70 bg-amber-50 dark:bg-amber-950/50 px-2.5 py-1 font-semibold text-amber-800 dark:text-amber-200 tabular-nums">
          移入「{{ minorGroupName }}」等复测
          <span class="font-normal text-[10.5px] text-amber-700/80 dark:text-amber-300/80">
            （{{ config.retest_wait_min }} 分{{ config.disable_scheduling_while_waiting ? '·停单' : '·保持调度' }}）
          </span>
        </span>
        <ArrowRight class="w-3.5 h-3.5 text-amber-500 shrink-0" />
        <span class="inline-flex items-center gap-1 rounded-lg border border-emerald-200 dark:border-emerald-800/70 bg-white/90 dark:bg-slate-800/90 px-2.5 py-1 font-semibold text-slate-800 dark:text-slate-100">
          {{ selectedQuestionName }} 复测
        </span>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-2 gap-2.5 pt-0.5 text-[11px]">
        <div class="flex items-start gap-2 rounded-lg border border-rose-200/80 dark:border-rose-900/60 bg-rose-50/60 dark:bg-rose-950/25 px-3 py-2 text-rose-800 dark:text-rose-200">
          <ShieldAlert class="w-3.5 h-3.5 text-rose-500 mt-0.5 shrink-0" />
          <div>
            <span class="font-semibold">仍 503 / 判定降智：</span>
            升级转入「{{ degradedGroupName }}」（停单并进入冷却周期，保留原分组记录）
          </div>
        </div>

        <div class="flex items-start gap-2 rounded-lg border border-emerald-200/80 dark:border-emerald-900/60 bg-emerald-50/60 dark:bg-emerald-950/25 px-3 py-2 text-emerald-800 dark:text-emerald-200">
          <CheckCircle2 class="w-3.5 h-3.5 text-emerald-500 mt-0.5 shrink-0" />
          <div>
            <span class="font-semibold">复测正常：</span>
            <template v-if="config.on_retest_pass === 'stay_in_minor'">
              停留在「{{ minorGroupName }}」（{{ config.stay_schedulable ? '开启该分组内接单' : '保持停单观察' }}，每 {{ config.stay_recheck_min }} 分定期复检）
            </template>
            <template v-else>
              自动恢复原分组、清理微降智备注并恢复接单调度
            </template>
          </div>
        </div>
      </div>
    </div>

    <!-- Thresholds & Retest Question -->
    <div
      class="space-y-5 transition-opacity"
      :class="config.enabled ? 'opacity-100' : 'opacity-65'"
    >
      <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3.5">
        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            连续 503 移入微降智阈值
          </label>
          <div class="relative">
            <input
              type="number"
              min="1"
              max="20"
              class="input-base py-2 pr-7 tabular-nums"
              :value="config.consecutive_threshold"
              @input="
                (() => {
                  const v = tryIntInRange(($event.target as HTMLInputElement).value, 1, 20)
                  if (v !== null) patch({ consecutive_threshold: v })
                })()
              "
              @change="
                patch({
                  consecutive_threshold: clampInt(($event.target as HTMLInputElement).value, 1, 20, 3)
                })
              "
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">次</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 1–20，默认 3 次</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            连续 503 期间重试间隔
          </label>
          <div class="relative">
            <input
              type="number"
              min="1"
              max="1440"
              class="input-base py-2 pr-9 tabular-nums"
              :value="config.retry_interval_min"
              @input="
                (() => {
                  const v = tryIntInRange(($event.target as HTMLInputElement).value, 1, 1440)
                  if (v !== null) patch({ retry_interval_min: v })
                })()
              "
              @change="
                patch({
                  retry_interval_min: clampInt(($event.target as HTMLInputElement).value, 1, 1440, 10)
                })
              "
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 1–1440，默认 10 分</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            微降智等待复测时长
          </label>
          <div class="relative">
            <input
              type="number"
              min="5"
              max="10080"
              class="input-base py-2 pr-9 tabular-nums"
              :value="config.retest_wait_min"
              @input="
                (() => {
                  const v = tryIntInRange(($event.target as HTMLInputElement).value, 5, 10080)
                  if (v !== null) patch({ retest_wait_min: v })
                })()
              "
              @change="
                patch({
                  retest_wait_min: clampInt(($event.target as HTMLInputElement).value, 5, 10080, 60)
                })
              "
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 5–10080，默认 60 分</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            复测指定题目
          </label>
          <select
            class="select-base w-full py-2"
            :value="config.retest_question_id"
            @change="patch({ retest_question_id: ($event.target as HTMLSelectElement).value })"
          >
            <option v-if="!hasSelectedQuestionInList && config.retest_question_id" :value="config.retest_question_id">
              {{ config.retest_question_id }}
            </option>
            <option v-for="q in questions" :key="q.id" :value="q.id">
              {{ q.name }} ({{ q.id }})
            </option>
          </select>
          <p class="mt-1 text-[10.5px] text-slate-400">默认糖果推理 (q_candy)</p>
        </div>
      </div>

      <!-- Minor group migration mode -->
      <div class="space-y-2">
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
          移入「{{ minorGroupName }}」时的分组方式
        </label>
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.minor_group_mode === 'replace'
                ? 'border-amber-400 bg-amber-50/50 dark:border-amber-600 dark:bg-amber-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="minor_group_mode"
              value="replace"
              class="mt-0.5 text-amber-600 focus:ring-amber-500"
              :checked="config.minor_group_mode === 'replace'"
              @change="patch({ minor_group_mode: 'replace' })"
            />
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                替换为微降智分组（replace，推荐）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                暂存原业务分组 ID 并仅保留「{{ minorGroupName }}」分组，隔离受 503 影响流量；后续恢复或升级隔离均完整保留原分组记录。
              </p>
            </div>
          </label>

          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.minor_group_mode === 'keep_and_add'
                ? 'border-amber-400 bg-amber-50/50 dark:border-amber-600 dark:bg-amber-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="minor_group_mode"
              value="keep_and_add"
              class="mt-0.5 text-amber-600 focus:ring-amber-500"
              :checked="config.minor_group_mode === 'keep_and_add'"
              @change="patch({ minor_group_mode: 'keep_and_add' })"
            />
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                保留原分组并追加（keep_and_add）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                保留原有业务分组关系，仅额外追加归属至「{{ minorGroupName }}」分组便于统一筛选与追踪。
              </p>
            </div>
          </label>
        </div>
      </div>

      <!-- Waiting scheduling toggle -->
      <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 px-4 py-3">
        <label class="flex items-center justify-between gap-4 cursor-pointer">
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              进入微降智等待复测期间自动停止接单
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              开启后，账号移入「{{ minorGroupName }}」等待 {{ config.retest_wait_min }} 分钟复测期间将自动设置 schedulable=false。
            </div>
          </div>
          <input
            type="checkbox"
            class="rounded border-slate-300 text-amber-600 focus:ring-amber-500 h-4 w-4 shrink-0"
            :checked="config.disable_scheduling_while_waiting"
            @change="patch({ disable_scheduling_while_waiting: ($event.target as HTMLInputElement).checked })"
          />
        </label>
      </div>

      <!-- On retest pass policy -->
      <div class="space-y-2.5">
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
          {{ selectedQuestionName }} 复测通过后的处置策略
        </label>
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.on_retest_pass === 'stay_in_minor'
                ? 'border-amber-400 bg-amber-50/50 dark:border-amber-600 dark:bg-amber-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="on_retest_pass"
              value="stay_in_minor"
              class="mt-0.5 text-amber-600 focus:ring-amber-500"
              :checked="config.on_retest_pass === 'stay_in_minor'"
              @change="patch({ on_retest_pass: 'stay_in_minor' })"
            />
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                正常后停留在微降智（stay_in_minor）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                标记为「已复测正常停留」并按下方间隔持续定期糖果复检；由管理员确认稳定后再手动「恢复原分组」。
              </p>
            </div>
          </label>

          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.on_retest_pass === 'restore_original'
                ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="on_retest_pass"
              value="restore_original"
              class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
              :checked="config.on_retest_pass === 'restore_original'"
              @change="patch({ on_retest_pass: 'restore_original' })"
            />
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                正常后自动恢复原分组（restore_original）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                复测通过后立即归还原分组、移除微降智备注并恢复开启接单调度，回归常规巡检队列。
              </p>
            </div>
          </label>
        </div>

        <!-- Stay-in-minor sub-options (stay_schedulable only shown when stay_in_minor) -->
        <div
          v-if="config.on_retest_pass === 'stay_in_minor'"
          class="rounded-xl border border-amber-200/80 dark:border-amber-800/70 bg-amber-50/40 dark:bg-amber-950/20 p-4 space-y-3.5"
        >
          <label class="flex items-center justify-between gap-4 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                停留微降智时开启该分组内接单
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                允许已通过糖果复测的账号在「{{ minorGroupName }}」分组内承接低优先级/专用渠道请求；关闭则保持停单等待人工放行。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-amber-600 focus:ring-amber-500 h-4 w-4 shrink-0"
              :checked="config.stay_schedulable"
              @change="patch({ stay_schedulable: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <div class="border-t border-amber-200/60 dark:border-amber-800/50 pt-3 flex flex-wrap items-center justify-between gap-3">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                停留微降智后的定期糖果复检间隔
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                范围 10–1440 分钟（默认 60 分钟）；定期复检若再次 503 或降智将自动升级转入「{{ degradedGroupName }}」。
              </div>
            </div>
            <div class="relative w-32 shrink-0">
              <input
                type="number"
                min="10"
                max="1440"
                class="input-base py-1.5 pr-9 tabular-nums"
                :value="config.stay_recheck_min"
                @input="
                  (() => {
                    const v = tryIntInRange(($event.target as HTMLInputElement).value, 10, 1440)
                    if (v !== null) patch({ stay_recheck_min: v })
                  })()
                "
                @change="
                  patch({
                    stay_recheck_min: clampInt(($event.target as HTMLInputElement).value, 10, 1440, 60)
                  })
                "
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Isolation Proxy Auto-Switch Card -->
    <div class="rounded-xl border border-sky-200/90 dark:border-sky-800/60 bg-gradient-to-br from-sky-50/50 via-white to-white dark:from-sky-950/25 dark:via-slate-900/80 dark:to-slate-900 p-4 space-y-4">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-1.5 text-sm font-bold text-slate-800 dark:text-slate-100">
            <Network class="w-4 h-4 text-sky-600 dark:text-sky-400 shrink-0" />
            隔离自动切代理防同 IP 连坐
          </div>
          <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5 leading-relaxed">
            账号转入「{{ minorGroupName }}」或「{{ degradedGroupName }}」时，自动从隔离代理池挑选最少负载节点并记录原代理 PID，防止同 IP 下的正常账号被风控连坐；恢复原分组时自动切回原代理。
          </p>
        </div>

        <label
          class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
          :class="
            isolationProxy.enabled
              ? 'border-sky-200 dark:border-sky-800/70 bg-sky-50/90 dark:bg-sky-950/50'
              : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
          "
        >
          <span
            class="text-xs font-semibold"
            :class="isolationProxy.enabled ? 'text-sky-700 dark:text-sky-300' : 'text-slate-500 dark:text-slate-400'"
          >
            {{ isolationProxy.enabled ? '隔离切代理已开启' : '隔离切代理已关闭' }}
          </span>
          <button
            type="button"
            role="switch"
            :aria-checked="isolationProxy.enabled"
            class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
            :class="isolationProxy.enabled ? 'bg-sky-500' : 'bg-slate-300 dark:bg-slate-700'"
            @click="patchIsolation({ enabled: !isolationProxy.enabled })"
          >
            <span
              class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
              :class="isolationProxy.enabled ? 'translate-x-4' : 'translate-x-0'"
            />
          </button>
        </label>
      </div>

      <div
        class="space-y-3.5 transition-opacity"
        :class="isolationProxy.enabled ? 'opacity-100' : 'opacity-65'"
      >
        <!-- Trigger & Restore Checkboxes -->
        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white/90 dark:bg-slate-800/50 divide-y divide-slate-200/70 dark:divide-slate-700/70">
          <label class="flex items-center justify-between gap-4 px-3.5 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                进入「{{ minorGroupName }}」时自动切换隔离代理
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                连续 503 或手动移入微降智时立即迁出原出口 IP，保护同 IP 其他正常号。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-sky-600 focus:ring-sky-500 h-4 w-4 shrink-0"
              :checked="isolationProxy.apply_on_minor_degraded"
              @change="patchIsolation({ apply_on_minor_degraded: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <label class="flex items-center justify-between gap-4 px-3.5 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                进入「{{ degradedGroupName }}」时自动切换隔离代理
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                确认降智或手动隔离时自动切入隔离代理池（若微降智阶段已切换则复用，不覆盖原代理记录）。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-sky-600 focus:ring-sky-500 h-4 w-4 shrink-0"
              :checked="isolationProxy.apply_on_quarantine"
              @change="patchIsolation({ apply_on_quarantine: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <label class="flex items-center justify-between gap-4 px-3.5 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                恢复原分组 / 解除隔离时自动切回原代理（缺失时走复出兜底池）
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                冷却复测通过、手动立即检测恢复或手动恢复原分组时，优先还原原代理；若无原代理记录或原代理已失效/属隔离代理，自动切至下方复出好代理池。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-sky-600 focus:ring-sky-500 h-4 w-4 shrink-0"
              :checked="isolationProxy.restore_original_on_release"
              @change="patchIsolation({ restore_original_on_release: ($event.target as HTMLInputElement).checked })"
            />
          </label>
        </div>

        <!-- Isolation Proxy Pool Multi-Select -->
        <div class="space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2">
              <span class="text-[11px] font-semibold text-slate-700 dark:text-slate-200">
                隔离代理池（多选）
              </span>
              <span class="rounded-full bg-sky-100/90 dark:bg-sky-900/60 px-2 py-0.5 text-[10.5px] font-semibold text-sky-700 dark:text-sky-300 tabular-nums">
                已选 {{ isolationProxy.isolation_proxy_ids.length }} / {{ proxies.length }}
              </span>
              <span
                v-if="isolationProxy.enabled && isolationProxy.isolation_proxy_ids.length === 0"
                class="text-[10.5px] font-medium text-amber-600 dark:text-amber-400"
              >
                请至少勾选 1 个隔离代理
              </span>
            </div>

            <div class="flex items-center gap-1.5">
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-amber-300/90 dark:border-amber-700/80 bg-amber-50/90 dark:bg-amber-950/50 px-2.5 py-1 text-[11px] font-semibold text-amber-800 dark:text-amber-200 hover:bg-amber-100/90 dark:hover:bg-amber-950/80 transition-colors disabled:opacity-45 disabled:cursor-not-allowed"
                :disabled="badProxies.length === 0"
                @click="selectAllBadProxies"
              >
                <Sparkles class="w-3 h-3 text-amber-500" />
                一键勾选全部『差-』代理
                <span v-if="badProxies.length > 0" class="tabular-nums">({{ badProxies.length }})</span>
              </button>
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-2 py-1 text-[11px] font-medium text-slate-600 dark:text-slate-300 hover:border-rose-300 hover:text-rose-600 dark:hover:text-rose-400 transition-colors disabled:opacity-45 disabled:cursor-not-allowed"
                :disabled="isolationProxy.isolation_proxy_ids.length === 0"
                @click="clearSelectedProxies"
              >
                <Trash2 class="w-3 h-3" />
                清空
              </button>
            </div>
          </div>

          <div
            v-if="proxiesLoading"
            class="flex items-center justify-center gap-2 rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white/80 dark:bg-slate-800/40 py-6 text-xs text-slate-400"
          >
            <Loader2 class="w-4 h-4 animate-spin text-sky-500" />
            正在从 Sub2API 加载代理列表...
          </div>

          <div
            v-else-if="proxies.length === 0"
            class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 bg-white/60 dark:bg-slate-800/30 px-4 py-5 text-center text-xs text-slate-400 dark:text-slate-500"
          >
            暂无可用代理列表（请确认 Sub2API Admin API Key 已配置且系统内已创建代理）。
          </div>

          <div
            v-else
            class="grid grid-cols-1 sm:grid-cols-2 gap-2 max-h-60 overflow-y-auto pr-1"
          >
            <label
              v-for="p in proxies"
              :key="p.id"
              class="flex items-center gap-2.5 rounded-lg border px-3 py-2 cursor-pointer transition-all text-xs"
              :class="
                isProxySelected(p.id)
                  ? isBadProxy(p)
                    ? 'border-amber-400 bg-amber-50/85 dark:border-amber-600 dark:bg-amber-950/45 shadow-sm'
                    : 'border-sky-400 bg-sky-50/80 dark:border-sky-600 dark:bg-sky-950/40 shadow-sm'
                  : isBadProxy(p)
                    ? 'border-amber-200/90 bg-amber-50/40 dark:border-amber-800/60 dark:bg-amber-950/20 hover:border-amber-300'
                    : 'border-slate-200/90 bg-white dark:border-slate-700/80 dark:bg-slate-800/50 hover:border-slate-300 dark:hover:border-slate-600'
              "
            >
              <input
                type="checkbox"
                class="rounded border-slate-300 h-4 w-4 shrink-0"
                :class="isBadProxy(p) ? 'text-amber-600 focus:ring-amber-500' : 'text-sky-600 focus:ring-sky-500'"
                :checked="isProxySelected(p.id)"
                @change="toggleProxy(p.id)"
              />
              <div class="min-w-0 flex-1">
                <div class="flex items-center gap-1.5 flex-wrap">
                  <span class="font-mono text-[11px] font-semibold text-slate-500 dark:text-slate-400 tabular-nums">
                    #{{ p.id }}
                  </span>
                  <span
                    class="font-semibold truncate"
                    :class="isBadProxy(p) ? 'text-amber-900 dark:text-amber-200' : 'text-slate-800 dark:text-slate-100'"
                    :title="p.name"
                  >
                    {{ p.name }}
                  </span>
                  <span
                    v-if="isBadProxy(p)"
                    class="rounded bg-amber-200/80 dark:bg-amber-900/70 px-1.5 py-[1px] text-[9.5px] font-semibold text-amber-900 dark:text-amber-200 shrink-0"
                  >
                    差-隔离池
                  </span>
                  <span
                    v-if="p.status && p.status.toLowerCase() !== 'active'"
                    class="rounded bg-slate-200/80 dark:bg-slate-700 px-1.5 py-[1px] text-[9.5px] font-medium text-slate-600 dark:text-slate-300 shrink-0"
                  >
                    {{ p.status }}
                  </span>
                </div>
                <div class="mt-0.5 flex items-center gap-1.5 text-[10.5px] text-slate-500 dark:text-slate-400 tabular-nums truncate">
                  <span class="font-mono truncate" :title="formatProxyEndpoint(p)">
                    {{ formatProxyEndpoint(p) }}
                  </span>
                  <span class="text-slate-300 dark:text-slate-600">·</span>
                  <span class="font-medium text-slate-600 dark:text-slate-300 shrink-0">
                    {{ p.account_count }}号
                  </span>
                </div>
              </div>
            </label>
          </div>

          <p
            v-if="missingSavedProxyIds.length > 0"
            class="text-[10.5px] text-amber-600 dark:text-amber-400 tabular-nums"
          >
            注意：当前配置还包含 {{ missingSavedProxyIds.length }} 个未在列表中返回的已存代理 PID：{{ missingSavedProxyIds.map((id) => `#${id}`).join('、') }}
          </p>
        </div>

        <!-- Recovery Fallback Good Proxy Pool (recovery_proxy_ids) -->
        <div class="border-t border-sky-200/70 dark:border-sky-800/50 pt-4 space-y-3">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-1.5 flex-wrap">
                <ShieldCheck class="w-3.5 h-3.5 text-emerald-600 dark:text-emerald-400 shrink-0" />
                <span class="text-xs font-bold text-slate-800 dark:text-slate-100">
                  复出兜底好代理池（<code class="font-mono text-[11px] font-semibold text-emerald-700 dark:text-emerald-300">recovery_proxy_ids</code>）
                </span>
                <span class="rounded-full bg-emerald-100/90 dark:bg-emerald-900/60 px-2 py-0.5 text-[10.5px] font-semibold text-emerald-700 dark:text-emerald-300 tabular-nums">
                  已选 {{ (isolationProxy.recovery_proxy_ids || []).length }} / {{ availableRecoveryProxies.length }}
                </span>
                <span
                  v-if="isolationProxy.enabled && isolationProxy.restore_original_on_release && (isolationProxy.recovery_proxy_ids || []).length === 0"
                  class="text-[10.5px] font-medium text-amber-600 dark:text-amber-400"
                >
                  建议勾选复出好代理作为兜底
                </span>
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                当历史隔离号无原代理记录、或原代理已失效/本身就是隔离代理时，复测恢复（含手动立即检测恢复）会自动从这里挑一个负载最轻的好代理切过去，彻底杜绝滞留毒代理！
              </p>
            </div>

            <div class="shrink-0 w-44">
              <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
                单复出代理账号上限
              </label>
              <div class="relative">
                <input
                  type="number"
                  min="1"
                  max="20"
                  class="input-base py-1.5 pr-14 tabular-nums"
                  :value="isolationProxy.recovery_max_accounts_per_proxy"
                  @input="
                    (() => {
                      const v = tryIntInRange(($event.target as HTMLInputElement).value, 1, 20)
                      if (v !== null) patchIsolation({ recovery_max_accounts_per_proxy: v })
                    })()
                  "
                  @change="
                    patchIsolation({
                      recovery_max_accounts_per_proxy: clampInt(
                        ($event.target as HTMLInputElement).value,
                        1,
                        20,
                        3
                      )
                    })
                  "
                />
                <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[10.5px] text-slate-400">号/代理</span>
              </div>
              <p class="mt-0.5 text-[10px] text-slate-400">范围 1–20，默认 3（优先选 &lt; 上限）</p>
            </div>
          </div>

          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="text-[11px] text-slate-500 dark:text-slate-400">
              已自动排除上方勾选的隔离代理；优先选择未满载且当前账号数最少的活跃节点。
            </span>

            <div class="flex items-center gap-1.5">
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-emerald-300/90 dark:border-emerald-700/80 bg-emerald-50/90 dark:bg-emerald-950/50 px-2.5 py-1 text-[11px] font-semibold text-emerald-800 dark:text-emerald-200 hover:bg-emerald-100/90 dark:hover:bg-emerald-950/80 transition-colors disabled:opacity-45 disabled:cursor-not-allowed"
                :disabled="recommendedRecoveryProxies.length === 0"
                @click="selectRecommendedRecoveryProxies"
              >
                <Sparkles class="w-3 h-3 text-emerald-500" />
                一键勾选『复出』/空置『优-』代理
                <span v-if="recommendedRecoveryProxies.length > 0" class="tabular-nums">
                  ({{ recommendedRecoveryProxies.length }})
                </span>
              </button>
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded-lg border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-2 py-1 text-[11px] font-medium text-slate-600 dark:text-slate-300 hover:border-rose-300 hover:text-rose-600 dark:hover:text-rose-400 transition-colors disabled:opacity-45 disabled:cursor-not-allowed"
                :disabled="(isolationProxy.recovery_proxy_ids || []).length === 0"
                @click="clearSelectedRecoveryProxies"
              >
                <Trash2 class="w-3 h-3" />
                清空
              </button>
            </div>
          </div>

          <div
            v-if="proxiesLoading"
            class="flex items-center justify-center gap-2 rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white/80 dark:bg-slate-800/40 py-5 text-xs text-slate-400"
          >
            <Loader2 class="w-4 h-4 animate-spin text-emerald-500" />
            正在从 Sub2API 加载代理列表...
          </div>

          <div
            v-else-if="availableRecoveryProxies.length === 0"
            class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 bg-white/60 dark:bg-slate-800/30 px-4 py-4 text-center text-xs text-slate-400 dark:text-slate-500"
          >
            暂无可选复出代理（所有代理均已被勾选为隔离代理或代理列表为空）。
          </div>

          <div
            v-else
            class="grid grid-cols-1 sm:grid-cols-2 gap-2 max-h-60 overflow-y-auto pr-1"
          >
            <label
              v-for="p in availableRecoveryProxies"
              :key="`rec-${p.id}`"
              class="flex items-center gap-2.5 rounded-lg border px-3 py-2 cursor-pointer transition-all text-xs"
              :class="
                isRecoveryProxySelected(p.id)
                  ? isRecoveryHighlightProxy(p)
                    ? 'border-emerald-400 bg-emerald-50/85 dark:border-emerald-600 dark:bg-emerald-950/45 shadow-sm'
                    : 'border-sky-400 bg-sky-50/80 dark:border-sky-600 dark:bg-sky-950/40 shadow-sm'
                  : isRecoveryHighlightProxy(p)
                    ? 'border-emerald-200/90 bg-emerald-50/40 dark:border-emerald-800/60 dark:bg-emerald-950/20 hover:border-emerald-300'
                    : 'border-slate-200/90 bg-white dark:border-slate-700/80 dark:bg-slate-800/50 hover:border-slate-300 dark:hover:border-slate-600'
              "
            >
              <input
                type="checkbox"
                class="rounded border-slate-300 h-4 w-4 shrink-0"
                :class="
                  isRecoveryHighlightProxy(p)
                    ? 'text-emerald-600 focus:ring-emerald-500'
                    : 'text-sky-600 focus:ring-sky-500'
                "
                :checked="isRecoveryProxySelected(p.id)"
                @change="toggleRecoveryProxy(p.id)"
              />
              <div class="min-w-0 flex-1">
                <div class="flex items-center gap-1.5 flex-wrap">
                  <span class="font-mono text-[11px] font-semibold text-slate-500 dark:text-slate-400 tabular-nums">
                    #{{ p.id }}
                  </span>
                  <span
                    class="font-semibold truncate"
                    :class="
                      isRecoveryHighlightProxy(p)
                        ? 'text-emerald-900 dark:text-emerald-200'
                        : 'text-slate-800 dark:text-slate-100'
                    "
                    :title="p.name"
                  >
                    {{ p.name }}
                  </span>
                  <span
                    v-if="isRecoveryNamedProxy(p)"
                    class="rounded bg-emerald-200/85 dark:bg-emerald-900/75 px-1.5 py-[1px] text-[9.5px] font-semibold text-emerald-900 dark:text-emerald-200 shrink-0"
                  >
                    复出专池
                  </span>
                  <span
                    v-else-if="isGoodProxy(p)"
                    class="rounded bg-teal-100/90 dark:bg-teal-900/70 px-1.5 py-[1px] text-[9.5px] font-semibold text-teal-800 dark:text-teal-200 shrink-0"
                  >
                    优-好代理
                  </span>
                  <span
                    v-if="isGoodProxy(p) && p.account_count === 0"
                    class="rounded bg-emerald-100/90 dark:bg-emerald-900/60 px-1.5 py-[1px] text-[9.5px] font-medium text-emerald-700 dark:text-emerald-300 shrink-0"
                  >
                    空置
                  </span>
                  <span
                    v-if="p.status && p.status.toLowerCase() !== 'active'"
                    class="rounded bg-slate-200/80 dark:bg-slate-700 px-1.5 py-[1px] text-[9.5px] font-medium text-slate-600 dark:text-slate-300 shrink-0"
                  >
                    {{ p.status }}
                  </span>
                </div>
                <div class="mt-0.5 flex items-center gap-1.5 text-[10.5px] text-slate-500 dark:text-slate-400 tabular-nums truncate">
                  <span class="font-mono truncate" :title="formatProxyEndpoint(p)">
                    {{ formatProxyEndpoint(p) }}
                  </span>
                  <span class="text-slate-300 dark:text-slate-600">·</span>
                  <span
                    class="font-medium shrink-0"
                    :class="
                      p.account_count >= (isolationProxy.recovery_max_accounts_per_proxy || 3)
                        ? 'text-amber-600 dark:text-amber-400'
                        : 'text-slate-600 dark:text-slate-300'
                    "
                  >
                    {{ p.account_count }}号
                  </span>
                </div>
              </div>
            </label>
          </div>

          <p
            v-if="missingSavedRecoveryProxyIds.length > 0"
            class="text-[10.5px] text-amber-600 dark:text-amber-400 tabular-nums"
          >
            注意：当前复出兜底池还包含 {{ missingSavedRecoveryProxyIds.length }} 个未在列表中返回的已存代理 PID：{{ missingSavedRecoveryProxyIds.map((id) => `#${id}`).join('、') }}
          </p>
        </div>
      </div>
    </div>
  </div>
</template>
