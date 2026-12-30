<script setup lang="ts">
import { computed } from 'vue'
import { ArrowRight, Clock, Gauge, PauseCircle, ShieldCheck } from 'lucide-vue-next'
import type { QuotaGuardSettings } from '@/types'

const props = defineProps<{
  config: QuotaGuardSettings
}>()

const emit = defineEmits<{
  (e: 'update:config', value: QuotaGuardSettings): void
}>()

const presets5h: { value: number; label: string }[] = [
  { value: 80, label: '80%' },
  { value: 85, label: '85%' },
  { value: 90, label: '90%' },
  { value: 0, label: '关闭' }
]

const presets7d: { value: number; label: string }[] = [
  { value: 90, label: '90%' },
  { value: 92, label: '92%' },
  { value: 95, label: '95%' },
  { value: 0, label: '关闭' }
]

const presetsHighUsage: { value: number; label: string }[] = [
  { value: 90, label: '90%' },
  { value: 95, label: '95%' },
  { value: 99, label: '99%' },
  { value: 0, label: '关闭' }
]

function patch(p: Partial<QuotaGuardSettings>) {
  emit('update:config', { ...props.config, ...p })
}

function tryIntInRange(raw: string, min: number, max: number): number | null {
  if (raw.trim() === '') return null
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n) || n < min || n > max) return null
  return n
}

function clampInt(raw: string, min: number, max: number, fallback: number): number {
  if (raw.trim() === '') return fallback
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return fallback
  return Math.min(max, Math.max(min, n))
}

function tryThresholdPercent(raw: string): number | null {
  if (raw.trim() === '') return null
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return null
  if (n === 0 || (n >= 50 && n <= 99)) return n
  return null
}

function clampThresholdPercent(raw: string, fallback: number): number {
  if (raw.trim() === '') return fallback
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return fallback
  if (n <= 0) return 0
  return Math.min(99, Math.max(50, n))
}

function handleThresholdInput(field: 'max_5h_percent' | 'max_7d_percent', e: Event) {
  const el = e.target as HTMLInputElement
  const v = tryThresholdPercent(el.value)
  if (v !== null) {
    patch({ [field]: v })
  }
}

function handleThresholdChange(field: 'max_5h_percent' | 'max_7d_percent', fallback: number, e: Event) {
  const el = e.target as HTMLInputElement
  const clamped = clampThresholdPercent(el.value, fallback)
  el.value = String(clamped)
  patch({ [field]: clamped })
}

function tryHighUsagePercent(raw: string): number | null {
  if (raw.trim() === '') return null
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return null
  if (n === 0 || (n >= 50 && n <= 100)) return n
  return null
}

function clampHighUsagePercent(raw: string, fallback: number): number {
  if (raw.trim() === '') return fallback
  const n = Math.round(Number(raw))
  if (!Number.isFinite(n)) return fallback
  if (n <= 0) return 0
  return Math.min(100, Math.max(50, n))
}

function handleHighUsageInput(
  field: 'high_usage_skip_5h_percent' | 'high_usage_skip_7d_percent',
  e: Event
) {
  const el = e.target as HTMLInputElement
  const v = tryHighUsagePercent(el.value)
  if (v !== null) {
    patch({ [field]: v })
  }
}

function handleHighUsageChange(
  field: 'high_usage_skip_5h_percent' | 'high_usage_skip_7d_percent',
  fallback: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const clamped = clampHighUsagePercent(el.value, fallback)
  el.value = String(clamped)
  patch({ [field]: clamped })
}

function handleIntInput(
  field: 'poll_interval_sec' | 'resume_buffer_sec' | 'resume_below_5h_percent' | 'resume_below_7d_percent',
  min: number,
  max: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const v = tryIntInRange(el.value, min, max)
  if (v !== null) {
    patch({ [field]: v })
  }
}

function handleIntChange(
  field: 'poll_interval_sec' | 'resume_buffer_sec' | 'resume_below_5h_percent' | 'resume_below_7d_percent',
  min: number,
  max: number,
  fallback: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const clamped = clampInt(el.value, min, max, fallback)
  el.value = String(clamped)
  patch({ [field]: clamped })
}

const activeThresholdLabel = computed(() => {
  const p5 = props.config.max_5h_percent
  const p7 = props.config.max_7d_percent
  if (p5 > 0 && p7 > 0) return `5h ≥ ${p5}% 或 7d ≥ ${p7}%`
  if (p5 > 0) return `5h ≥ ${p5}%（7d 已关闭）`
  if (p7 > 0) return `7d ≥ ${p7}%（5h 已关闭）`
  return '5h / 7d 阈值均已关闭'
})

const bothThresholdsDisabled = computed(
  () => props.config.max_5h_percent === 0 && props.config.max_7d_percent === 0
)
</script>

<template>
  <div class="space-y-5">
    <!-- Header + Master Toggle -->
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">
          5h / 7d 额度软上限防封号保护
        </h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          后台定时轮询各账号 5 小时与 7 天官方额度水位；达到软上限时提前自动休眠并切换至其他账号接单，避免撞满 100% 触发限流或风控，窗口重置后自动恢复。
        </p>
      </div>

      <label
        class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
        :class="
          config.enabled
            ? 'border-indigo-200 dark:border-indigo-800/70 bg-indigo-50/85 dark:bg-indigo-950/45'
            : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
        "
      >
        <span
          class="text-xs font-semibold"
          :class="config.enabled ? 'text-indigo-700 dark:text-indigo-300' : 'text-slate-500 dark:text-slate-400'"
        >
          {{ config.enabled ? '额度保护已开启' : '额度保护已关闭' }}
        </span>
        <button
          type="button"
          role="switch"
          :aria-checked="config.enabled"
          class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
          :class="config.enabled ? 'bg-indigo-500' : 'bg-slate-300 dark:bg-slate-700'"
          @click="patch({ enabled: !config.enabled })"
        >
          <span
            class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
            :class="config.enabled ? 'translate-x-4' : 'translate-x-0'"
          />
        </button>
      </label>
    </div>

    <!-- Dynamic Flow Summary Card -->
    <div class="rounded-xl border border-indigo-200/90 dark:border-indigo-800/60 bg-gradient-to-br from-indigo-50/75 via-sky-50/35 to-white dark:from-indigo-950/35 dark:via-slate-900/60 dark:to-slate-900/80 p-4 space-y-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="inline-flex items-center gap-1.5 text-xs font-bold text-indigo-900 dark:text-indigo-200">
          <Gauge class="w-3.5 h-3.5 text-indigo-500" />
          额度软上限自动休眠流程预览
        </span>
        <span
          v-if="!config.enabled"
          class="rounded-full bg-slate-200/80 dark:bg-slate-700 px-2 py-0.5 text-[10.5px] font-medium text-slate-600 dark:text-slate-300"
        >
          当前已关闭，不会自动暂停接单
        </span>
        <span
          v-else-if="bothThresholdsDisabled"
          class="rounded-full bg-amber-100 dark:bg-amber-950/70 px-2 py-0.5 text-[10.5px] font-medium text-amber-800 dark:text-amber-300"
        >
          5h 与 7d 阈值均为 0（未生效）
        </span>
        <span
          v-else
          class="inline-flex items-center gap-1 rounded-full bg-indigo-100/90 dark:bg-indigo-900/60 px-2 py-0.5 text-[10.5px] font-semibold text-indigo-700 dark:text-indigo-300 tabular-nums"
        >
          <Clock class="w-3 h-3" />
          每 {{ config.poll_interval_sec }} 秒轮询 · {{ config.only_oauth_openai ? '仅 OpenAI OAuth' : '全部平台账号' }}
        </span>
      </div>

      <div class="flex flex-wrap items-center gap-1.5 text-[11.5px] leading-relaxed">
        <span class="inline-flex items-center gap-1 rounded-lg border border-indigo-200 dark:border-indigo-800/70 bg-white/95 dark:bg-slate-800/90 px-2.5 py-1 font-semibold text-indigo-700 dark:text-indigo-300 tabular-nums">
          {{ activeThresholdLabel }}
        </span>
        <ArrowRight class="w-3.5 h-3.5 text-indigo-400 shrink-0" />
        <span class="inline-flex items-center gap-1 rounded-lg border border-indigo-300/80 dark:border-indigo-700/70 bg-indigo-50 dark:bg-indigo-950/60 px-2.5 py-1 font-semibold text-indigo-800 dark:text-indigo-200">
          <PauseCircle class="w-3.5 h-3.5 text-indigo-500 shrink-0" />
          自动休眠切去下个号
          <span class="font-normal text-[10.5px] text-indigo-600/85 dark:text-indigo-300/80">
            （停单{{ config.skip_probes_while_cooling ? '·跳过探测' : '' }}）
          </span>
        </span>
        <ArrowRight class="w-3.5 h-3.5 text-indigo-400 shrink-0" />
        <span class="inline-flex items-center gap-1 rounded-lg border border-emerald-200 dark:border-emerald-800/70 bg-white/95 dark:bg-slate-800/90 px-2.5 py-1 font-semibold text-emerald-700 dark:text-emerald-300 tabular-nums">
          <ShieldCheck class="w-3.5 h-3.5 text-emerald-500 shrink-0" />
          官方重置 + {{ config.resume_buffer_sec }} 秒自动恢复
        </span>
      </div>

      <p class="text-[11px] text-slate-600 dark:text-slate-300 leading-relaxed">
        若实时水位提前回落至
        <span class="font-semibold text-indigo-700 dark:text-indigo-300 tabular-nums">5h ≤ {{ config.resume_below_5h_percent }}%</span>
        或
        <span class="font-semibold text-indigo-700 dark:text-indigo-300 tabular-nums">7d ≤ {{ config.resume_below_7d_percent }}%</span>
        （且账号不处于隔离/微降智状态），也会提前自动恢复调度；管理员手动打开调度或解除休眠时，当前周期自动静默不反复关停。
      </p>
    </div>

    <!-- Settings Body -->
    <div
      class="space-y-5 transition-opacity"
      :class="config.enabled ? 'opacity-100' : 'opacity-60'"
    >
      <!-- 5h & 7d Soft-Limit Thresholds with Presets -->
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
        <!-- max_5h_percent -->
        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/40 p-3.5 space-y-2.5">
          <div class="flex items-center justify-between gap-2">
            <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              5h 窗口触发软上限阈值
            </label>
            <div class="flex items-center gap-1">
              <button
                v-for="preset in presets5h"
                :key="preset.value"
                type="button"
                class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                :class="
                  config.max_5h_percent === preset.value
                    ? 'bg-indigo-500 text-white'
                    : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-indigo-50 hover:text-indigo-700 dark:hover:bg-indigo-950/50'
                "
                @click="patch({ max_5h_percent: preset.value })"
              >
                {{ preset.label }}
              </button>
            </div>
          </div>

          <div class="relative">
            <input
              type="number"
              min="0"
              max="99"
              class="input-base py-2 pr-8 tabular-nums"
              :value="config.max_5h_percent"
              @input="handleThresholdInput('max_5h_percent', $event)"
              @change="handleThresholdChange('max_5h_percent', 85, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">
              {{ config.max_5h_percent === 0 ? '关闭' : '%' }}
            </span>
          </div>
          <p class="text-[10.5px] text-slate-400">
            填 <span class="font-mono">0</span> 关闭 5h 拦截；有效范围 <span class="font-mono">50–99%</span>，推荐 85%。
          </p>
        </div>

        <!-- max_7d_percent -->
        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/40 p-3.5 space-y-2.5">
          <div class="flex items-center justify-between gap-2">
            <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              7d 窗口触发软上限阈值
            </label>
            <div class="flex items-center gap-1">
              <button
                v-for="preset in presets7d"
                :key="preset.value"
                type="button"
                class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                :class="
                  config.max_7d_percent === preset.value
                    ? 'bg-indigo-500 text-white'
                    : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-indigo-50 hover:text-indigo-700 dark:hover:bg-indigo-950/50'
                "
                @click="patch({ max_7d_percent: preset.value })"
              >
                {{ preset.label }}
              </button>
            </div>
          </div>

          <div class="relative">
            <input
              type="number"
              min="0"
              max="99"
              class="input-base py-2 pr-8 tabular-nums"
              :value="config.max_7d_percent"
              @input="handleThresholdInput('max_7d_percent', $event)"
              @change="handleThresholdChange('max_7d_percent', 92, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">
              {{ config.max_7d_percent === 0 ? '关闭' : '%' }}
            </span>
          </div>
          <p class="text-[10.5px] text-slate-400">
            填 <span class="font-mono">0</span> 关闭 7d 拦截；有效范围 <span class="font-mono">50–99%</span>，推荐 92%。
          </p>
        </div>
      </div>

      <!-- Poll Interval, Resume Buffer & Early Resume Thresholds -->
      <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3.5">
        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            额度巡检轮询间隔
          </label>
          <div class="relative">
            <input
              type="number"
              min="10"
              max="300"
              class="input-base py-2 pr-7 tabular-nums"
              :value="config.poll_interval_sec"
              @input="handleIntInput('poll_interval_sec', 10, 300, $event)"
              @change="handleIntChange('poll_interval_sec', 10, 300, 30, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">秒</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 10–300，默认 30 秒</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            重置后恢复缓冲时间
          </label>
          <div class="relative">
            <input
              type="number"
              min="0"
              max="1800"
              class="input-base py-2 pr-7 tabular-nums"
              :value="config.resume_buffer_sec"
              @input="handleIntInput('resume_buffer_sec', 0, 1800, $event)"
              @change="handleIntChange('resume_buffer_sec', 0, 1800, 60, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">秒</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 0–1800，默认 60 秒</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            5h 提前恢复水位
          </label>
          <div class="relative">
            <input
              type="number"
              min="0"
              max="95"
              class="input-base py-2 pr-7 tabular-nums"
              :value="config.resume_below_5h_percent"
              @input="handleIntInput('resume_below_5h_percent', 0, 95, $event)"
              @change="handleIntChange('resume_below_5h_percent', 0, 95, 20, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">%</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 0–95%，默认 20%</p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            7d 提前恢复水位
          </label>
          <div class="relative">
            <input
              type="number"
              min="0"
              max="95"
              class="input-base py-2 pr-7 tabular-nums"
              :value="config.resume_below_7d_percent"
              @input="handleIntInput('resume_below_7d_percent', 0, 95, $event)"
              @change="handleIntChange('resume_below_7d_percent', 0, 95, 85, $event)"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">%</span>
          </div>
          <p class="mt-1 text-[10.5px] text-slate-400">范围 0–95%，默认 85%</p>
        </div>
      </div>

      <!-- Behavior Toggles -->
      <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 divide-y divide-slate-200/70 dark:divide-slate-700/70">
        <label class="flex items-center justify-between gap-4 px-4 py-3 cursor-pointer">
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              额度休眠冷却期间跳过定时智商探测
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              开启后，处于额度休眠中的账号不再发起自动探测请求，避免额外消耗临界额度或触发上游 429 限流。
            </div>
          </div>
          <input
            type="checkbox"
            class="rounded border-slate-300 text-indigo-500 focus:ring-indigo-500 h-4 w-4 shrink-0"
            :checked="config.skip_probes_while_cooling"
            @change="patch({ skip_probes_while_cooling: ($event.target as HTMLInputElement).checked })"
          />
        </label>

        <label class="flex items-center justify-between gap-4 px-4 py-3 cursor-pointer">
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              仅对 OpenAI OAuth 账号启用额度保护
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              推荐开启；仅监控具备官方 5h/7d 滑动窗口额度的 OpenAI OAuth 订阅账号，忽略 API Key 与其他平台账号。
            </div>
          </div>
          <input
            type="checkbox"
            class="rounded border-slate-300 text-indigo-500 focus:ring-indigo-500 h-4 w-4 shrink-0"
            :checked="config.only_oauth_openai"
            @change="patch({ only_oauth_openai: ($event.target as HTMLInputElement).checked })"
          />
        </label>
      </div>
    </div>

    <!-- High-Usage Active Probe / Keepalive Skip Section (Works even when soft-pause is off) -->
    <div class="rounded-2xl border border-amber-200/80 dark:border-amber-800/60 bg-amber-50/35 dark:bg-amber-950/15 p-4 space-y-4">
      <div class="flex items-start justify-between gap-4">
        <div>
          <h4 class="text-xs font-bold text-slate-800 dark:text-slate-100">
            高用量跳过主动探测与保活（独立底线保护）
          </h4>
          <p class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
            即使关闭上方额度软上限休眠，当账号实时 5h 或 7d 用量达到高水位阈值（如 95% / 99%）时，仍自动跳过定时智商探测与隔离期保活并顺延至重置后，避免撞满 100% 触发 429。过期快照绝不误拦截，手动「立即检测」不受限。
          </p>
        </div>

        <button
          type="button"
          role="switch"
          :aria-checked="config.high_usage_probe_skip_enabled"
          class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200 mt-0.5"
          :class="config.high_usage_probe_skip_enabled ? 'bg-amber-500' : 'bg-slate-300 dark:bg-slate-700'"
          @click="patch({ high_usage_probe_skip_enabled: !config.high_usage_probe_skip_enabled })"
        >
          <span
            class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
            :class="config.high_usage_probe_skip_enabled ? 'translate-x-4' : 'translate-x-0'"
          />
        </button>
      </div>

      <div
        class="space-y-3.5 transition-opacity"
        :class="config.high_usage_probe_skip_enabled ? 'opacity-100' : 'opacity-55'"
      >
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3.5">
          <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/60 p-3 space-y-2">
            <div class="flex items-center justify-between gap-2">
              <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                5h 高用量跳过探测阈值
              </label>
              <div class="flex items-center gap-1">
                <button
                  v-for="preset in presetsHighUsage"
                  :key="`hu5-${preset.value}`"
                  type="button"
                  class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                  :class="
                    config.high_usage_skip_5h_percent === preset.value
                      ? 'bg-amber-500 text-white'
                      : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-amber-50'
                  "
                  @click="patch({ high_usage_skip_5h_percent: preset.value })"
                >
                  {{ preset.label }}
                </button>
              </div>
            </div>
            <div class="relative">
              <input
                type="number"
                min="0"
                max="100"
                class="input-base py-1.5 pr-8 tabular-nums"
                :value="config.high_usage_skip_5h_percent"
                @input="handleHighUsageInput('high_usage_skip_5h_percent', $event)"
                @change="handleHighUsageChange('high_usage_skip_5h_percent', 95, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">
                {{ config.high_usage_skip_5h_percent === 0 ? '关闭' : '%' }}
              </span>
            </div>
            <p class="text-[10.5px] text-slate-400">
              填 <span class="font-mono">0</span> 关闭；有效范围 <span class="font-mono">50–100%</span>，推荐 95% 或 99%。
            </p>
          </div>

          <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/60 p-3 space-y-2">
            <div class="flex items-center justify-between gap-2">
              <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                7d 高用量跳过探测阈值
              </label>
              <div class="flex items-center gap-1">
                <button
                  v-for="preset in presetsHighUsage"
                  :key="`hu7-${preset.value}`"
                  type="button"
                  class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                  :class="
                    config.high_usage_skip_7d_percent === preset.value
                      ? 'bg-amber-500 text-white'
                      : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-amber-50'
                  "
                  @click="patch({ high_usage_skip_7d_percent: preset.value })"
                >
                  {{ preset.label }}
                </button>
              </div>
            </div>
            <div class="relative">
              <input
                type="number"
                min="0"
                max="100"
                class="input-base py-1.5 pr-8 tabular-nums"
                :value="config.high_usage_skip_7d_percent"
                @input="handleHighUsageInput('high_usage_skip_7d_percent', $event)"
                @change="handleHighUsageChange('high_usage_skip_7d_percent', 95, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">
                {{ config.high_usage_skip_7d_percent === 0 ? '关闭' : '%' }}
              </span>
            </div>
            <p class="text-[10.5px] text-slate-400">
              填 <span class="font-mono">0</span> 关闭；有效范围 <span class="font-mono">50–100%</span>，推荐 95% 或 99%。
            </p>
          </div>
        </div>

        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white/80 dark:bg-slate-800/40 divide-y divide-slate-200/70 dark:divide-slate-700/70">
          <label class="flex items-center justify-between gap-4 px-3.5 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                高用量期间同时跳过隔离期保活
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                推荐开启；账号达高用量或限流时不发送保活对话，重置后再继续。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-amber-500 focus:ring-amber-500 h-4 w-4 shrink-0"
              :checked="config.high_usage_skip_keepalive"
              @change="patch({ high_usage_skip_keepalive: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <label class="flex items-center justify-between gap-4 px-3.5 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                冷却期满 / 微降智复测遇高用量短顺延（绝不延长 5 天冷却）
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                开启后，若复测到期瞬间账号 5h/7d 仍处高用量或限流状态，仅短顺延复测至重置后，不重置冷却截止时间。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-amber-500 focus:ring-amber-500 h-4 w-4 shrink-0"
              :checked="config.high_usage_defer_retest"
              @change="patch({ high_usage_defer_retest: ($event.target as HTMLInputElement).checked })"
            />
          </label>
        </div>
      </div>
    </div>
  </div>
</template>
