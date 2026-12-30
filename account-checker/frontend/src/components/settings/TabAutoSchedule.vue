<script setup lang="ts">
import { computed, ref } from 'vue'
import { Bell, Info, Loader2, Send, ShieldCheck } from 'lucide-vue-next'
import type { AutoScheduleConfig } from '@/types'
import { api } from '@/api'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  schedule: AutoScheduleConfig
}>()

const emit = defineEmits<{
  (e: 'update:schedule', value: AutoScheduleConfig): void
}>()

const toast = useToast()
const sendingTest = ref(false)

const unschedulableIntervalPresets: { minutes: number; label: string }[] = [
  { minutes: 240, label: '4h' },
  { minutes: 360, label: '6h' },
  { minutes: 480, label: '8h' },
  { minutes: 720, label: '12h' },
  { minutes: 1440, label: '24h' }
]

const unschedulableHoursText = computed(() => {
  const mins = Number(props.schedule.unschedulable_interval_min) || 480
  const hrs = mins / 60
  return Number.isInteger(hrs) ? `${hrs} 小时` : `${hrs.toFixed(1)} 小时`
})

function patch(p: Partial<AutoScheduleConfig>) {
  emit('update:schedule', { ...props.schedule, ...p })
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

function handleUnschedulableIntervalInput(e: Event) {
  const el = e.target as HTMLInputElement
  const v = tryIntInRange(el.value, 60, 2880)
  if (v !== null) {
    patch({ unschedulable_interval_min: v })
  }
}

function handleUnschedulableIntervalChange(e: Event) {
  const el = e.target as HTMLInputElement
  const clamped = clampInt(el.value, 60, 2880, 480)
  el.value = String(clamped)
  patch({ unschedulable_interval_min: clamped })
}

async function handleTestWebhook() {
  sendingTest.value = true
  try {
    const res = await api.testWebhook()
    if (res.ok === true) {
      toast.success(res.message || '测试通知发送成功')
    } else {
      toast.error(res.message || '未配置通知渠道或发送失败')
    }
  } catch (err) {
    toast.error('发送测试通知失败', err instanceof Error ? err.message : undefined)
  } finally {
    sendingTest.value = false
  }
}
</script>

<template>
  <div class="space-y-5">
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">自动调度与告警通知</h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          控制全局后台随机抖动探测调度器、并发上限、5 天冷却复测闭环与 Webhook / Telegram 告警推送。
        </p>
      </div>

      <!-- Master Toggle -->
      <label class="inline-flex items-center gap-2 shrink-0 rounded-full border border-emerald-200 dark:border-emerald-800/70 bg-emerald-50/70 dark:bg-emerald-950/40 px-3 py-1.5 cursor-pointer">
        <span class="text-xs font-semibold text-emerald-700 dark:text-emerald-300">
          {{ schedule.enabled ? '自动调度已开启' : '自动调度已暂停' }}
        </span>
        <button
          type="button"
          role="switch"
          :aria-checked="schedule.enabled"
          class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
          :class="schedule.enabled ? 'bg-emerald-500' : 'bg-slate-300 dark:bg-slate-700'"
          @click="patch({ enabled: !schedule.enabled })"
        >
          <span
            class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
            :class="schedule.enabled ? 'translate-x-4' : 'translate-x-0'"
          />
        </button>
      </label>
    </div>

    <!-- Core scheduler numbers -->
    <div class="grid grid-cols-2 sm:grid-cols-3 gap-3.5">
      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">最大探测并发数</label>
        <input
          type="number"
          min="1"
          max="20"
          class="input-base tabular-nums"
          :value="schedule.max_concurrency"
          @input="patch({ max_concurrency: Math.max(1, Number(($event.target as HTMLInputElement).value) || 2) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">默认最小间隔 (分)</label>
        <input
          type="number"
          min="1"
          max="1440"
          class="input-base tabular-nums"
          :value="schedule.min_interval_min"
          @input="patch({ min_interval_min: Math.max(1, Number(($event.target as HTMLInputElement).value) || 20) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">默认最大间隔 (分)</label>
        <input
          type="number"
          min="1"
          max="1440"
          class="input-base tabular-nums"
          :value="schedule.max_interval_min"
          @input="patch({ max_interval_min: Math.max(1, Number(($event.target as HTMLInputElement).value) || 30) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">默认隔离冷却天数</label>
        <input
          type="number"
          min="0.1"
          step="0.5"
          max="90"
          class="input-base tabular-nums"
          :value="schedule.cooldown_days"
          @input="patch({ cooldown_days: Math.max(0.1, Number(($event.target as HTMLInputElement).value) || 5) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">错误 / 限流重试间隔 (分)</label>
        <input
          type="number"
          min="1"
          max="1440"
          class="input-base tabular-nums"
          :value="schedule.error_retry_min"
          @input="patch({ error_retry_min: Math.max(1, Number(($event.target as HTMLInputElement).value) || 30) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">默认触发隔离次数</label>
        <input
          type="number"
          min="1"
          max="20"
          class="input-base tabular-nums"
          :value="schedule.consecutive_degraded_to_quarantine"
          @input="patch({ consecutive_degraded_to_quarantine: Math.max(1, Number(($event.target as HTMLInputElement).value) || 1) })"
        />
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">默认复测通过次数</label>
        <input
          type="number"
          min="1"
          max="10"
          class="input-base tabular-nums"
          :value="schedule.recovery_pass_count"
          @input="patch({ recovery_pass_count: Math.max(1, Number(($event.target as HTMLInputElement).value) || 1) })"
        />
      </div>
    </div>

    <!-- Default Quarantine Actions -->
    <div class="flex flex-wrap items-center gap-5 rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/40 dark:bg-slate-800/40 px-4 py-3 text-xs text-slate-700 dark:text-slate-200">
      <label class="inline-flex items-center gap-2 cursor-pointer">
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
          :checked="schedule.auto_stop_schedulable"
          @change="patch({ auto_stop_schedulable: ($event.target as HTMLInputElement).checked })"
        />
        默认降智自动停止接单
      </label>
      <label class="inline-flex items-center gap-2 cursor-pointer">
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
          :checked="schedule.auto_move_degraded_group"
          @change="patch({ auto_move_degraded_group: ($event.target as HTMLInputElement).checked })"
        />
        默认降智自动移入隔离分组
      </label>
    </div>

    <!-- Retest fail policy -->
    <div class="space-y-2">
      <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
        5 天满冷却期复测仍然降智时的默认策略
      </label>
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
        <label
          class="flex items-start gap-2.5 rounded-xl border p-3 cursor-pointer transition-colors"
          :class="
            schedule.on_retest_fail === 'extend_cooldown'
              ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
              : 'border-slate-200 dark:border-slate-700'
          "
        >
          <input
            type="radio"
            name="global_retest_fail"
            class="mt-0.5 text-emerald-500"
            :checked="schedule.on_retest_fail === 'extend_cooldown'"
            @change="patch({ on_retest_fail: 'extend_cooldown' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">继续再隔离 {{ schedule.cooldown_days }} 天循环复测</div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">保持停单隔离，顺延下一周期自动复测直至恢复。</div>
          </div>
        </label>

        <label
          class="flex items-start gap-2.5 rounded-xl border p-3 cursor-pointer transition-colors"
          :class="
            schedule.on_retest_fail === 'manual_hold'
              ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
              : 'border-slate-200 dark:border-slate-700'
          "
        >
          <input
            type="radio"
            name="global_retest_fail"
            class="mt-0.5 text-emerald-500"
            :checked="schedule.on_retest_fail === 'manual_hold'"
            @change="patch({ on_retest_fail: 'manual_hold' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">转人工处理 (manual_hold)</div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">标记为待人工处理并暂停自动复测，发送告警通知。</div>
          </div>
        </label>
      </div>
    </div>

    <!-- Unschedulable / Paused Account Low-Frequency or Skip Probe Protection -->
    <div class="rounded-xl border border-emerald-200/80 dark:border-emerald-800/60 bg-gradient-to-br from-emerald-50/45 via-white to-white dark:from-emerald-950/20 dark:via-slate-900/70 dark:to-slate-900 p-4 space-y-3.5">
      <div>
        <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800 dark:text-slate-100">
          <ShieldCheck class="w-4 h-4 text-emerald-500 shrink-0" />
          停单账号（<code class="font-mono text-[11px]">schedulable=false</code>）防机械探测保护
        </div>
        <p class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5 leading-relaxed">
          对手动暂停接单且未处于隔离期的账号自动降频或跳过定时探测，避免长期无业务流量却高频发题形成机械 Bot 指纹。
        </p>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-3 gap-2.5">
        <label
          class="flex items-start gap-2.5 rounded-xl border p-3 cursor-pointer transition-colors"
          :class="
            schedule.unschedulable_probe_mode === 'slow'
              ? 'border-emerald-400 bg-emerald-50/70 dark:border-emerald-600 dark:bg-emerald-950/35'
              : 'border-slate-200 dark:border-slate-700 bg-white/80 dark:bg-slate-800/40 hover:border-slate-300'
          "
        >
          <input
            type="radio"
            name="unschedulable_probe_mode"
            value="slow"
            class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
            :checked="schedule.unschedulable_probe_mode === 'slow'"
            @change="patch({ unschedulable_probe_mode: 'slow' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              低频探测（推荐，默认每 8 小时 1 次）
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              兼顾监控与防 Bot 指纹
            </div>
          </div>
        </label>

        <label
          class="flex items-start gap-2.5 rounded-xl border p-3 cursor-pointer transition-colors"
          :class="
            schedule.unschedulable_probe_mode === 'skip'
              ? 'border-emerald-400 bg-emerald-50/70 dark:border-emerald-600 dark:bg-emerald-950/35'
              : 'border-slate-200 dark:border-slate-700 bg-white/80 dark:bg-slate-800/40 hover:border-slate-300'
          "
        >
          <input
            type="radio"
            name="unschedulable_probe_mode"
            value="skip"
            class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
            :checked="schedule.unschedulable_probe_mode === 'skip'"
            @change="patch({ unschedulable_probe_mode: 'skip' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              完全跳过停单号定时探测
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              零请求，仅手动检测
            </div>
          </div>
        </label>

        <label
          class="flex items-start gap-2.5 rounded-xl border p-3 cursor-pointer transition-colors"
          :class="
            schedule.unschedulable_probe_mode === 'normal'
              ? 'border-emerald-400 bg-emerald-50/70 dark:border-emerald-600 dark:bg-emerald-950/35'
              : 'border-slate-200 dark:border-slate-700 bg-white/80 dark:bg-slate-800/40 hover:border-slate-300'
          "
        >
          <input
            type="radio"
            name="unschedulable_probe_mode"
            value="normal"
            class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
            :checked="schedule.unschedulable_probe_mode === 'normal'"
            @change="patch({ unschedulable_probe_mode: 'normal' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              按常规策略频率探测
            </div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
              停单号与在售号保持相同间隔
            </div>
          </div>
        </label>
      </div>

      <div
        v-if="schedule.unschedulable_probe_mode === 'slow'"
        class="rounded-xl border border-emerald-200/70 dark:border-emerald-800/60 bg-white/90 dark:bg-slate-800/50 p-3.5 space-y-2.5"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
            停单号低频探测间隔
            <span class="ml-1 font-normal text-[11px] text-emerald-600 dark:text-emerald-400 tabular-nums">
              （约 {{ unschedulableHoursText }}，含 0~10% 随机抖动）
            </span>
          </label>

          <div class="flex items-center gap-1">
            <button
              v-for="preset in unschedulableIntervalPresets"
              :key="preset.minutes"
              type="button"
              class="rounded-md px-2 py-0.5 text-[11px] font-medium tabular-nums transition-colors"
              :class="
                schedule.unschedulable_interval_min === preset.minutes
                  ? 'bg-emerald-500 text-white'
                  : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-emerald-50 hover:text-emerald-700 dark:hover:bg-emerald-950/50'
              "
              @click="patch({ unschedulable_interval_min: preset.minutes })"
            >
              {{ preset.label }}
            </button>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-3">
          <div class="relative w-40">
            <input
              type="number"
              min="60"
              max="2880"
              step="30"
              class="input-base py-1.5 pr-9 tabular-nums"
              :value="schedule.unschedulable_interval_min"
              @input="handleUnschedulableIntervalInput"
              @change="handleUnschedulableIntervalChange"
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">分钟</span>
          </div>
          <span class="text-[11px] text-slate-400">
            范围 <span class="font-mono">60–2880</span> 分钟（1–48 小时），默认 480 分钟（8 小时）。
          </span>
        </div>
      </div>

      <div class="flex items-start gap-2 rounded-lg border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/70 dark:bg-slate-800/40 px-3 py-2 text-[11px] text-slate-600 dark:text-slate-300 leading-relaxed">
        <Info class="w-3.5 h-3.5 text-emerald-500 mt-0.5 shrink-0" />
        <span>
          此规则<strong>不影响</strong>「微降智」60 分钟到期复测、「降智隔离」5 天到期复测、正常接单账号（<code class="font-mono">schedulable=true</code>）定时巡检或手动点击「立即检测」。
        </span>
      </div>
    </div>

    <!-- Webhook & Telegram Notification -->
    <div class="rounded-xl border border-slate-200/90 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 p-4 space-y-3.5">
      <div class="flex items-center justify-between">
        <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800 dark:text-slate-100">
          <Bell class="w-3.5 h-3.5 text-emerald-500" />
          Telegram / Webhook 状态变更通知
        </div>
        <button
          type="button"
          class="btn-outline py-1 px-2.5"
          :disabled="sendingTest"
          @click="handleTestWebhook"
        >
          <Loader2 v-if="sendingTest" class="w-3 h-3 animate-spin" />
          <Send v-else class="w-3 h-3 text-emerald-500" />
          发送测试通知
        </button>
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">通用 Webhook URL（支持企业微信/飞书/钉钉/自定义）</label>
        <input
          type="url"
          class="input-base font-mono"
          placeholder="https://example.com/webhook/..."
          :value="schedule.webhook_url"
          @input="patch({ webhook_url: ($event.target as HTMLInputElement).value })"
        />
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">Telegram Bot Token</label>
          <input
            type="password"
            autocomplete="off"
            class="input-base font-mono"
            placeholder="123456:ABC-DEF..."
            :value="schedule.telegram_bot_token"
            @input="patch({ telegram_bot_token: ($event.target as HTMLInputElement).value })"
          />
        </div>
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">Telegram Chat ID</label>
          <input
            type="text"
            class="input-base font-mono"
            placeholder="-1001234567890"
            :value="schedule.telegram_chat_id"
            @input="patch({ telegram_chat_id: ($event.target as HTMLInputElement).value })"
          />
        </div>
      </div>

      <div class="flex flex-wrap items-center gap-4 pt-1 text-xs text-slate-600 dark:text-slate-300">
        <label class="inline-flex items-center gap-1.5 cursor-pointer">
          <input
            type="checkbox"
            class="rounded border-slate-300 text-emerald-500"
            :checked="schedule.notify_on_degrade"
            @change="patch({ notify_on_degrade: ($event.target as HTMLInputElement).checked })"
          />
          降智隔离时通知
        </label>
        <label class="inline-flex items-center gap-1.5 cursor-pointer">
          <input
            type="checkbox"
            class="rounded border-slate-300 text-emerald-500"
            :checked="schedule.notify_on_recover"
            @change="patch({ notify_on_recover: ($event.target as HTMLInputElement).checked })"
          />
          复测恢复时通知
        </label>
        <label class="inline-flex items-center gap-1.5 cursor-pointer">
          <input
            type="checkbox"
            class="rounded border-slate-300 text-emerald-500"
            :checked="schedule.notify_on_retest_fail"
            @change="patch({ notify_on_retest_fail: ($event.target as HTMLInputElement).checked })"
          />
          满冷却复测失败时通知
        </label>
      </div>
      <p class="text-[11px] text-slate-400">
        提示：修改 Webhook 或 Telegram 配置后请先点击右下角「保存并完成」，再点击「发送测试通知」。
      </p>
    </div>
  </div>
</template>
