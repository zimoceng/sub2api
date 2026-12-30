<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  Check,
  Copy,
  Eye,
  EyeOff,
  HeartPulse,
  Radar,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Sparkles,
  Trash2
} from 'lucide-vue-next'
import type {
  KeepaliveReasoningEffort,
  PassiveDegradedAction,
  PassiveDegradedSettings,
  QuarantineKeepaliveSettings
} from '@/types'

const props = defineProps<{
  passiveConfig: PassiveDegradedSettings
  keepaliveConfig: QuarantineKeepaliveSettings
}>()

const emit = defineEmits<{
  (e: 'update:passiveConfig', value: PassiveDegradedSettings): void
  (e: 'update:keepaliveConfig', value: QuarantineKeepaliveSettings): void
}>()

const showIngestToken = ref(false)
const copiedToken = ref(false)
const isPromptsEditing = ref(false)
const localPromptsText = ref((props.keepaliveConfig.prompts || []).join('\n'))

const draftPlaintextToken = computed(() => (props.passiveConfig.ingest_token || '').trim())
const hasDraftPlaintextToken = computed(
  () => draftPlaintextToken.value.length > 0 && !draftPlaintextToken.value.includes('****')
)
const isClearTokenMarked = computed(() => Boolean(props.passiveConfig.clear_ingest_token))
const hasSavedIngestToken = computed(
  () => Boolean(props.passiveConfig.has_ingest_token) && !isClearTokenMarked.value
)
const maskedSavedToken = computed(
  () => (props.passiveConfig.ingest_token_masked || '').trim() || '********'
)
const canRevealOrCopyToken = computed(() => hasDraftPlaintextToken.value)
const ingestTokenPlaceholder = computed(() => {
  if (isClearTokenMarked.value) {
    return '保存后将清空 Token（回退为 Admin API Key）'
  }
  if (hasSavedIngestToken.value) {
    return `已配置（${maskedSavedToken.value}），留空保持不变`
  }
  return '留空则使用 Admin API Key'
})

watch(
  () => props.passiveConfig.ingest_token,
  (val) => {
    if (!(val || '').trim()) {
      showIngestToken.value = false
    }
  }
)

watch(
  () => props.keepaliveConfig.prompts,
  (nextPrompts) => {
    if (!isPromptsEditing.value) {
      localPromptsText.value = (nextPrompts || []).join('\n')
    }
  },
  { deep: true }
)

function patchPassive(p: Partial<PassiveDegradedSettings>) {
  emit('update:passiveConfig', { ...props.passiveConfig, ...p })
}

function patchKeepalive(p: Partial<QuarantineKeepaliveSettings>) {
  emit('update:keepaliveConfig', { ...props.keepaliveConfig, ...p })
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

function handlePassiveIntInput(
  field: 'consecutive_threshold' | 'probe_cooldown_min',
  min: number,
  max: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const val = tryIntInRange(el.value, min, max)
  if (val !== null) {
    patchPassive({ [field]: val })
  }
}

function handlePassiveIntChange(
  field: 'consecutive_threshold' | 'probe_cooldown_min',
  min: number,
  max: number,
  fallback: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const val = clampInt(el.value, min, max, fallback)
  el.value = String(val)
  patchPassive({ [field]: val })
}

function handleKeepaliveIntInput(
  field: 'interval_min' | 'max_daily_turns' | 'max_history_messages' | 'timeout_seconds',
  min: number,
  max: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const val = tryIntInRange(el.value, min, max)
  if (val !== null) {
    patchKeepalive({ [field]: val })
  }
}

function handleKeepaliveIntChange(
  field: 'interval_min' | 'max_daily_turns' | 'max_history_messages' | 'timeout_seconds',
  min: number,
  max: number,
  fallback: number,
  e: Event
) {
  const el = e.target as HTMLInputElement
  const val = clampInt(el.value, min, max, fallback)
  el.value = String(val)
  patchKeepalive({ [field]: val })
}

function handleTimeChange(field: 'window_start' | 'window_end', fallback: string, e: Event) {
  const el = e.target as HTMLInputElement
  const raw = (el.value || '').trim()
  const match = raw.match(/^(\d{1,2}):(\d{2})$/)
  let normalized = fallback
  if (match) {
    const h = Number(match[1])
    const m = Number(match[2])
    if (h >= 0 && h <= 23 && m >= 0 && m <= 59) {
      normalized = `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`
    }
  }
  el.value = normalized
  patchKeepalive({ [field]: normalized })
}

function handleTimezoneBlur(e: Event) {
  const el = e.target as HTMLInputElement
  const cleaned = el.value.trim() || 'Asia/Shanghai'
  el.value = cleaned
  patchKeepalive({ timezone: cleaned })
}

function parsePromptLines(raw: string): string[] {
  return raw
    .split(/\r?\n/)
    .map((s) => s.trim().slice(0, 200))
    .filter(Boolean)
    .slice(0, 20)
}

function handlePromptsInput(e: Event) {
  const raw = (e.target as HTMLTextAreaElement).value
  localPromptsText.value = raw
  const parsed = parsePromptLines(raw)
  if (parsed.length > 0) {
    patchKeepalive({ prompts: parsed })
  }
}

function handlePromptsBlur() {
  isPromptsEditing.value = false
  const parsed = parsePromptLines(localPromptsText.value)
  const finalPrompts = parsed.length > 0 ? parsed : ['hello']
  localPromptsText.value = finalPrompts.join('\n')
  patchKeepalive({ prompts: finalPrompts })
}

function handleIngestTokenInput(e: Event) {
  const value = (e.target as HTMLInputElement).value
  if (!value.trim()) {
    showIngestToken.value = false
  }
  patchPassive({
    ingest_token: value,
    clear_ingest_token: false
  })
}

function toggleRevealIngestToken() {
  if (!canRevealOrCopyToken.value) return
  showIngestToken.value = !showIngestToken.value
}

async function copyIngestToken() {
  if (!canRevealOrCopyToken.value) return
  const token = draftPlaintextToken.value
  if (!token || token.includes('****')) return
  try {
    await navigator.clipboard.writeText(token)
    copiedToken.value = true
    window.setTimeout(() => {
      copiedToken.value = false
    }, 1800)
  } catch {
    // ignore clipboard permission errors
  }
}

function generateIngestToken() {
  const bytes = new Uint8Array(24)
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes)
  } else {
    for (let i = 0; i < bytes.length; i += 1) {
      bytes[i] = Math.floor(Math.random() * 256)
    }
  }
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
  patchPassive({
    ingest_token: `chk_${hex}`,
    clear_ingest_token: false
  })
  showIngestToken.value = true
}

function markClearIngestToken() {
  showIngestToken.value = false
  copiedToken.value = false
  patchPassive({
    ingest_token: '',
    clear_ingest_token: true
  })
}

function cancelClearIngestToken() {
  patchPassive({
    clear_ingest_token: false
  })
}

const actionOptions: { value: PassiveDegradedAction; label: string; desc: string }[] = [
  {
    value: 'observe',
    label: '仅观察记录',
    desc: '累计连续命中次数并展示标记，不自动改状态'
  },
  {
    value: 'trigger_probe',
    label: '触发立即复测（推荐）',
    desc: '达到连续阈值后立即派发一次智商复测确认，零误杀'
  },
  {
    value: 'quarantine',
    label: '直接自动隔离',
    desc: '达到连续阈值后立即停单并移入降智隔离分组'
  }
]

const effortOptions: { value: KeepaliveReasoningEffort; label: string }[] = [
  { value: 'low', label: 'low（推荐・低开销）' },
  { value: 'minimal', label: 'minimal（极简）' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: '', label: '跟随全局请求配置' }
]

const commonTimezones = [
  'Asia/Shanghai',
  'Asia/Hong_Kong',
  'Asia/Taipei',
  'Asia/Tokyo',
  'Asia/Singapore',
  'UTC',
  'America/Los_Angeles',
  'America/New_York',
  'Europe/London'
]
</script>

<template>
  <div class="space-y-6">
    <!-- Section 1: Passive Codex Degradation Detection -->
    <div class="rounded-2xl border border-rose-200/80 dark:border-rose-800/60 bg-white dark:bg-slate-800/35 p-4 sm:p-5 space-y-4">
      <div class="flex items-start justify-between gap-4">
        <div class="space-y-1">
          <div class="flex items-center gap-2">
            <Radar class="w-4 h-4 text-rose-500 shrink-0" />
            <h3 class="text-sm font-bold text-slate-900 dark:text-white">
              Codex 被动降智检测（零额外 Token 成本）
            </h3>
          </div>
          <p class="text-xs text-slate-500 dark:text-slate-400 leading-relaxed">
            从 OpenAI OAuth Codex 2xx 响应中提取双信号：<span class="font-mono text-[11px]">x-codex-safety-buffering-enabled</span> 响应头与未传 <span class="font-mono text-[11px]">top_p</span> 时的返回 <span class="font-mono text-[11px]">top_p=0.98</span> 指纹。内置零误报不变量：<span class="font-mono text-[11px]">*-sol</span> 绝不单凭 <span class="font-mono text-[11px]">top_p=0.98</span> 误判，<span class="font-mono text-[11px]">top_p=1.0</span> 保守否决缺头误报，<span class="font-mono text-[11px]">*-luna</span> / 轻量模型自动跳过。
          </p>
        </div>

        <label
          class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
          :class="
            passiveConfig.enabled
              ? 'border-rose-200 dark:border-rose-800/70 bg-rose-50/85 dark:bg-rose-950/45'
              : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
          "
        >
          <span
            class="text-xs font-semibold"
            :class="passiveConfig.enabled ? 'text-rose-700 dark:text-rose-300' : 'text-slate-500 dark:text-slate-400'"
          >
            {{ passiveConfig.enabled ? '已开启' : '已关闭' }}
          </span>
          <button
            type="button"
            role="switch"
            :aria-checked="passiveConfig.enabled"
            class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
            :class="passiveConfig.enabled ? 'bg-rose-500' : 'bg-slate-300 dark:bg-slate-700'"
            @click="patchPassive({ enabled: !passiveConfig.enabled })"
          >
            <span
              class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
              :class="passiveConfig.enabled ? 'translate-x-4' : 'translate-x-0'"
            />
          </button>
        </label>
      </div>

      <div class="space-y-4 transition-opacity" :class="passiveConfig.enabled ? 'opacity-100' : 'opacity-55'">
        <!-- Action Policy -->
        <div class="space-y-1.5">
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
            连续命中后的处置策略
          </label>
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-2.5">
            <button
              v-for="opt in actionOptions"
              :key="opt.value"
              type="button"
              class="rounded-xl border p-3 text-left transition-all"
              :class="
                passiveConfig.action === opt.value
                  ? 'border-rose-400 bg-rose-50/80 dark:bg-rose-950/40 dark:border-rose-600 shadow-sm'
                  : 'border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-900/40 hover:border-slate-300'
              "
              @click="patchPassive({ action: opt.value })"
            >
              <div
                class="text-xs font-semibold"
                :class="
                  passiveConfig.action === opt.value
                    ? 'text-rose-700 dark:text-rose-300'
                    : 'text-slate-800 dark:text-slate-100'
                "
              >
                {{ opt.label }}
              </div>
              <div class="mt-1 text-[10.5px] text-slate-500 dark:text-slate-400 leading-snug">
                {{ opt.desc }}
              </div>
            </button>
          </div>
        </div>

        <!-- Threshold & Cooldown & Ingest Token -->
        <div class="grid grid-cols-1 sm:grid-cols-3 gap-3.5">
          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              连续命中阈值
            </label>
            <div class="relative">
              <input
                type="number"
                min="1"
                max="10"
                class="input-base py-2 pr-7 tabular-nums"
                :value="passiveConfig.consecutive_threshold"
                @input="handlePassiveIntInput('consecutive_threshold', 1, 10, $event)"
                @change="handlePassiveIntChange('consecutive_threshold', 1, 10, 2, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">次</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">范围 1–10，正常信号自动清零</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              被动触发复测冷却
            </label>
            <div class="relative">
              <input
                type="number"
                min="1"
                max="1440"
                class="input-base py-2 pr-9 tabular-nums"
                :value="passiveConfig.probe_cooldown_min"
                @input="handlePassiveIntInput('probe_cooldown_min', 1, 1440, $event)"
                @change="handlePassiveIntChange('probe_cooldown_min', 1, 1440, 15, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">防止同一账号被网关高频重复触发复测</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              网关推送专用 Token（可选）
            </label>
            <div class="flex items-center gap-1">
              <div class="relative flex-1 min-w-0">
                <input
                  :type="showIngestToken && canRevealOrCopyToken ? 'text' : 'password'"
                  autocomplete="off"
                  spellcheck="false"
                  class="input-base py-2 pr-14 font-mono text-[11.5px]"
                  :value="passiveConfig.ingest_token"
                  :placeholder="ingestTokenPlaceholder"
                  @input="handleIngestTokenInput"
                />
                <div class="absolute right-1.5 top-1/2 -translate-y-1/2 flex items-center gap-0.5">
                  <button
                    type="button"
                    class="p-1 rounded text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 disabled:opacity-40 disabled:cursor-not-allowed"
                    :disabled="!canRevealOrCopyToken"
                    :title="
                      canRevealOrCopyToken
                        ? showIngestToken
                          ? '隐藏 Token'
                          : '显示 Token'
                        : '已保存 Token 已脱敏隐藏，如需复制请点击「随机生成」后复制并保存'
                    "
                    @click="toggleRevealIngestToken"
                  >
                    <EyeOff v-if="showIngestToken && canRevealOrCopyToken" class="w-3.5 h-3.5" />
                    <Eye v-else class="w-3.5 h-3.5" />
                  </button>
                  <button
                    type="button"
                    class="p-1 rounded text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 disabled:opacity-40 disabled:cursor-not-allowed"
                    :disabled="!canRevealOrCopyToken"
                    :title="
                      canRevealOrCopyToken
                        ? '复制新明文 Token'
                        : '已保存 Token 已脱敏隐藏，如需复制请点击「随机生成」后复制并保存'
                    "
                    @click="copyIngestToken"
                  >
                    <Check v-if="copiedToken" class="w-3.5 h-3.5 text-emerald-500" />
                    <Copy v-else class="w-3.5 h-3.5" />
                  </button>
                </div>
              </div>
              <button
                type="button"
                class="btn-outline px-2 py-2 shrink-0"
                title="随机生成高熵 Token"
                @click="generateIngestToken"
              >
                <RefreshCw class="w-3.5 h-3.5" />
              </button>
              <button
                v-if="hasSavedIngestToken && !isClearTokenMarked"
                type="button"
                class="btn-outline px-2 py-2 shrink-0 text-rose-600 dark:text-rose-400 border-rose-200 dark:border-rose-800/70 hover:bg-rose-50 dark:hover:bg-rose-950/40"
                title="清空 Token（保存后生效）"
                @click="markClearIngestToken"
              >
                <Trash2 class="w-3.5 h-3.5" />
              </button>
              <button
                v-else-if="isClearTokenMarked"
                type="button"
                class="btn-outline px-2 py-2 shrink-0 text-amber-600 dark:text-amber-400 border-amber-300 dark:border-amber-700 hover:bg-amber-50 dark:hover:bg-amber-950/40"
                title="撤销清空 Token"
                @click="cancelClearIngestToken"
              >
                <RotateCcw class="w-3.5 h-3.5" />
              </button>
            </div>
            <p v-if="isClearTokenMarked" class="mt-1 text-[10.5px] text-amber-600 dark:text-amber-400">
              已标记清空 Token，点击「保存并完成」后生效（或点右侧撤销保留原 Token）
            </p>
            <p v-else-if="hasDraftPlaintextToken" class="mt-1 text-[10.5px] text-emerald-600 dark:text-emerald-400">
              已填入新明文 Token，可点击上方复制按钮复制并点击「保存并完成」生效
            </p>
            <p v-else-if="hasSavedIngestToken" class="mt-1 text-[10.5px] text-slate-500 dark:text-slate-400">
              已保存 Token（<span class="font-mono">{{ maskedSavedToken }}</span>）已脱敏隐藏，留空保存保持不变；如需复制请点「随机生成」后复制并保存
            </p>
            <p v-else class="mt-1 text-[10.5px] text-slate-400">
              供 <span class="font-mono">POST /api/passive-signals/codex</span> 携带 <span class="font-mono">X-Passive-Token</span>
            </p>
          </div>
        </div>

        <!-- Source Toggles -->
        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 divide-y divide-slate-200/70 dark:divide-slate-700/70">
          <label class="flex items-center justify-between gap-4 px-4 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                主动探测响应顺带提取被动信号
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                每次 OpenAI OAuth 定时/手动探测均零成本检查上游响应头与 SSE <span class="font-mono">top_p</span>。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-rose-500 focus:ring-rose-500 h-4 w-4 shrink-0"
              :checked="passiveConfig.detect_on_probes"
              @change="patchPassive({ detect_on_probes: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <label class="flex items-center justify-between gap-4 px-4 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                隔离期保活响应顺带提取被动信号
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                保活期间同步观测账号是否恢复 <span class="font-mono">safety-buffering-enabled: true</span>（仅记录，不延长冷却期）。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-rose-500 focus:ring-rose-500 h-4 w-4 shrink-0"
              :checked="passiveConfig.detect_on_keepalive"
              @change="patchPassive({ detect_on_keepalive: ($event.target as HTMLInputElement).checked })"
            />
          </label>
        </div>
      </div>
    </div>

    <!-- Section 2: Quarantine Keep-Alive Nurturing -->
    <div class="rounded-2xl border border-teal-200/80 dark:border-teal-800/60 bg-white dark:bg-slate-800/35 p-4 sm:p-5 space-y-4">
      <div class="flex items-start justify-between gap-4">
        <div class="space-y-1">
          <div class="flex items-center gap-2">
            <HeartPulse class="w-4 h-4 text-teal-600 dark:text-teal-400 shrink-0" />
            <h3 class="text-sm font-bold text-slate-900 dark:text-white">
              隔离期保活养号（Quarantine Keep-Alive）
            </h3>
          </div>
          <p class="text-xs text-slate-500 dark:text-slate-400 leading-relaxed">
            在账号处于 5 天降智隔离期间，保持 <span class="font-mono text-[11px]">schedulable=false</span> 不接业务流量，仅在指定活跃时段内通过绑定代理与 TLS Bridge 发送低频轻量日常多轮对话，避免“完全静默 5 天”并持续采集零成本被动恢复信号。
          </p>
        </div>

        <label
          class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
          :class="
            keepaliveConfig.enabled
              ? 'border-teal-200 dark:border-teal-800/70 bg-teal-50/85 dark:bg-teal-950/45'
              : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
          "
        >
          <span
            class="text-xs font-semibold"
            :class="keepaliveConfig.enabled ? 'text-teal-700 dark:text-teal-300' : 'text-slate-500 dark:text-slate-400'"
          >
            {{ keepaliveConfig.enabled ? '保活已开启' : '保活已关闭' }}
          </span>
          <button
            type="button"
            role="switch"
            :aria-checked="keepaliveConfig.enabled"
            class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
            :class="keepaliveConfig.enabled ? 'bg-teal-500' : 'bg-slate-300 dark:bg-slate-700'"
            @click="patchKeepalive({ enabled: !keepaliveConfig.enabled })"
          >
            <span
              class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
              :class="keepaliveConfig.enabled ? 'translate-x-4' : 'translate-x-0'"
            />
          </button>
        </label>
      </div>

      <!-- Safety Invariants Notice -->
      <div class="rounded-xl border border-teal-200/70 dark:border-teal-800/50 bg-teal-50/60 dark:bg-teal-950/30 px-3.5 py-2.5 flex items-start gap-2.5 text-[11px] text-teal-900 dark:text-teal-200">
        <ShieldAlert class="w-4 h-4 text-teal-600 dark:text-teal-400 shrink-0 mt-0.5" />
        <div class="leading-relaxed">
          安全硬约束：保活绝不开启业务接单调度；遇高用量/限流自动跳过；临时 429/503/超时绝不延长 5 天冷却截止时间；会话上下文持久化于 SQLite，重启不丢。
        </div>
      </div>

      <div class="space-y-4 transition-opacity" :class="keepaliveConfig.enabled ? 'opacity-100' : 'opacity-55'">
        <!-- Window & Timezone -->
        <div class="grid grid-cols-1 sm:grid-cols-3 gap-3.5">
          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              活跃窗口开始 (HH:MM)
            </label>
            <input
              type="time"
              class="input-base py-2 tabular-nums"
              :value="keepaliveConfig.window_start"
              @change="handleTimeChange('window_start', '14:00', $event)"
            />
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              活跃窗口结束 (HH:MM)
            </label>
            <input
              type="time"
              class="input-base py-2 tabular-nums"
              :value="keepaliveConfig.window_end"
              @change="handleTimeChange('window_end', '18:00', $event)"
            />
            <p class="mt-1 text-[10.5px] text-slate-400">支持跨午夜（如 22:00-02:00）；起止相同表示全天</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              窗口时区 (IANA)
            </label>
            <input
              type="text"
              list="keepalive-iana-timezones"
              class="input-base py-2 font-mono text-[11.5px]"
              :value="keepaliveConfig.timezone"
              placeholder="Asia/Shanghai"
              @input="patchKeepalive({ timezone: ($event.target as HTMLInputElement).value })"
              @blur="handleTimezoneBlur"
            />
            <datalist id="keepalive-iana-timezones">
              <option v-for="tz in commonTimezones" :key="tz" :value="tz" />
            </datalist>
            <p class="mt-1 text-[10.5px] text-slate-400">留空失焦自动恢复为 Asia/Shanghai</p>
          </div>
        </div>

        <!-- Cadence & History & Timeout -->
        <div class="grid grid-cols-2 sm:grid-cols-4 gap-3.5">
          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              保活基础间隔
            </label>
            <div class="relative">
              <input
                type="number"
                min="15"
                max="1440"
                class="input-base py-2 pr-9 tabular-nums"
                :value="keepaliveConfig.interval_min"
                @input="handleKeepaliveIntInput('interval_min', 15, 1440, $event)"
                @change="handleKeepaliveIntChange('interval_min', 15, 1440, 120, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">15–1440，自动叠加 0.85x–1.35x 抖动</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              单号每日上限
            </label>
            <div class="relative">
              <input
                type="number"
                min="1"
                max="12"
                class="input-base py-2 pr-7 tabular-nums"
                :value="keepaliveConfig.max_daily_turns"
                @input="handleKeepaliveIntInput('max_daily_turns', 1, 12, $event)"
                @change="handleKeepaliveIntChange('max_daily_turns', 1, 12, 2, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">次</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">范围 1–12，推荐 2–3 次/天</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              多轮历史上限
            </label>
            <div class="relative">
              <input
                type="number"
                min="0"
                max="48"
                class="input-base py-2 pr-7 tabular-nums"
                :value="keepaliveConfig.max_history_messages"
                @input="handleKeepaliveIntInput('max_history_messages', 0, 48, $event)"
                @change="handleKeepaliveIntChange('max_history_messages', 0, 48, 16, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">条</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">0–48，0 表示单轮无记忆</p>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              单次请求超时
            </label>
            <div class="relative">
              <input
                type="number"
                min="10"
                max="180"
                class="input-base py-2 pr-7 tabular-nums"
                :value="keepaliveConfig.timeout_seconds"
                @input="handleKeepaliveIntInput('timeout_seconds', 10, 180, $event)"
                @change="handleKeepaliveIntChange('timeout_seconds', 10, 180, 60, $event)"
              />
              <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">秒</span>
            </div>
            <p class="mt-1 text-[10.5px] text-slate-400">范围 10–180 秒</p>
          </div>
        </div>

        <!-- Model & Effort -->
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3.5">
          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              保活推理强度 (reasoning.effort)
            </label>
            <select
              class="select-base w-full py-2"
              :value="keepaliveConfig.reasoning_effort"
              @change="
                patchKeepalive({
                  reasoning_effort: ($event.target as HTMLSelectElement).value as KeepaliveReasoningEffort
                })
              "
            >
              <option v-for="opt in effortOptions" :key="opt.value || 'default'" :value="opt.value">
                {{ opt.label }}
              </option>
            </select>
          </div>

          <div>
            <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
              保活指定模型（可选）
            </label>
            <input
              type="text"
              class="input-base py-2 font-mono"
              :value="keepaliveConfig.model_override"
              placeholder="留空则跟随请求配置的 OpenAI OAuth 模型"
              @input="patchKeepalive({ model_override: ($event.target as HTMLInputElement).value })"
            />
          </div>
        </div>

        <!-- Prompts -->
        <div>
          <label class="flex items-center justify-between gap-2 text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1">
            <span class="inline-flex items-center gap-1.5">
              <Sparkles class="w-3.5 h-3.5 text-teal-500" />
              保活对话词池（每行一条，轮询随机挑选并避开连续重复）
            </span>
            <span class="text-[10.5px] font-normal text-slate-400">最多 20 条 · 单条 ≤ 200 字符</span>
          </label>
          <textarea
            :value="localPromptsText"
            rows="3"
            class="input-base py-2 font-mono text-xs"
            placeholder="hello&#10;hi&#10;你好"
            @focus="isPromptsEditing = true"
            @input="handlePromptsInput"
            @blur="handlePromptsBlur"
          />
        </div>

        <!-- Scope Toggles -->
        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 divide-y divide-slate-200/70 dark:divide-slate-700/70">
          <label class="flex items-center justify-between gap-4 px-4 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                仅对 OpenAI OAuth 账号执行保活
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                推荐开启；隔离期保活面向 ChatGPT/Codex OAuth 订阅账号。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-teal-500 focus:ring-teal-500 h-4 w-4 shrink-0"
              :checked="keepaliveConfig.only_oauth_openai"
              @change="patchKeepalive({ only_oauth_openai: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <label class="flex items-center justify-between gap-4 px-4 py-2.5 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                同时对「微降智」状态账号启用保活
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400">
                默认关闭，仅保活 5 天降智隔离账号；开启后也会对停留在微降智的账号按活跃窗口低频保活。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-teal-500 focus:ring-teal-500 h-4 w-4 shrink-0"
              :checked="keepaliveConfig.apply_to_minor_degraded"
              @change="patchKeepalive({ apply_to_minor_degraded: ($event.target as HTMLInputElement).checked })"
            />
          </label>
        </div>
      </div>
    </div>
  </div>
</template>
