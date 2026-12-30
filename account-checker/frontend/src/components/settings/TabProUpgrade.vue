<script setup lang="ts">
import { computed } from 'vue'
import { Calendar, CheckCircle2, Clock, Crown, ShieldAlert, Sparkles } from 'lucide-vue-next'
import type { ProUpgradeSettings } from '@/types'

const props = defineProps<{
  config: ProUpgradeSettings
}>()

const emit = defineEmits<{
  (e: 'update:config', value: ProUpgradeSettings): void
}>()

const dayPresets = [7, 8, 14, 30] as const

function patch(p: Partial<ProUpgradeSettings>) {
  emit('update:config', { ...props.config, ...p })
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

const totalHoursPro200 = computed(() => props.config.required_days * 24)
const totalHoursPro500 = computed(() => (props.config.pro500_required_days || 8) * 24)
</script>

<template>
  <div class="space-y-5">
    <!-- Header + Master Toggle -->
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">
          Pro 升级阶梯追踪（Plus → Pro100 / Pro200 → Pro500 · 香港时间 HKT）
        </h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          针对 OpenAI OAuth 账号按香港时间（HKT）分阶段统计无降智、无真实上游 502 的连续洁净天数：Plus → Pro100 / Pro200 与 Pro100 → Pro200 满 {{ config.required_days }} 天即达标可升 Pro200（$200），Pro200 满 {{ config.pro500_required_days }} 天 → 可升级 Pro500（$500）。
        </p>
      </div>

      <label
        class="inline-flex items-center gap-2 shrink-0 rounded-full border px-3 py-1.5 cursor-pointer transition-colors"
        :class="
          config.enabled
            ? 'border-emerald-200 dark:border-emerald-800/70 bg-emerald-50/80 dark:bg-emerald-950/40'
            : 'border-slate-200 dark:border-slate-700 bg-slate-50 dark:bg-slate-800/60'
        "
      >
        <span
          class="text-xs font-semibold"
          :class="config.enabled ? 'text-emerald-700 dark:text-emerald-300' : 'text-slate-500 dark:text-slate-400'"
        >
          {{ config.enabled ? 'Pro 资格追踪已开启' : 'Pro 资格追踪已关闭' }}
        </span>
        <button
          type="button"
          role="switch"
          :aria-checked="config.enabled"
          class="relative inline-flex h-5 w-9 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200"
          :class="config.enabled ? 'bg-emerald-500' : 'bg-slate-300 dark:bg-slate-700'"
          @click="patch({ enabled: !config.enabled })"
        >
          <span
            class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow transition duration-200"
            :class="config.enabled ? 'translate-x-4' : 'translate-x-0'"
          />
        </button>
      </label>
    </div>

    <!-- Live Rule Preview Card -->
    <div class="rounded-xl border border-emerald-200/90 dark:border-emerald-800/60 bg-gradient-to-br from-emerald-50/75 via-amber-50/35 to-white dark:from-emerald-950/35 dark:via-amber-950/15 dark:to-slate-900/60 p-4 space-y-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="inline-flex items-center gap-1.5 text-xs font-bold text-emerald-900 dark:text-emerald-200">
          <Crown class="w-3.5 h-3.5 text-amber-500" />
          当前达标规则预览
        </span>
        <span
          v-if="!config.enabled"
          class="rounded-full bg-slate-200/80 dark:bg-slate-700 px-2 py-0.5 text-[10.5px] font-medium text-slate-600 dark:text-slate-300"
        >
          已关闭追踪，表格不显示养号标签
        </span>
        <span
          v-else
          class="inline-flex items-center gap-1.5 rounded-full bg-emerald-100/90 dark:bg-emerald-900/60 px-2.5 py-0.5 text-[10.5px] font-semibold text-emerald-700 dark:text-emerald-300 tabular-nums"
        >
          <Sparkles class="w-3 h-3 text-amber-500 shrink-0" />
          Plus/Pro100→Pro200：{{ config.required_days }}天 · Pro200→Pro500：{{ config.pro500_required_days }}天 ({{ config.timezone || 'Asia/Hong_Kong' }})
        </span>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-2 gap-2.5 text-[11px]">
        <div class="flex items-start gap-2 rounded-lg border border-emerald-200/80 dark:border-emerald-800/60 bg-white/85 dark:bg-slate-800/70 px-3 py-2 text-slate-700 dark:text-slate-200">
          <CheckCircle2 class="w-3.5 h-3.5 text-emerald-500 mt-0.5 shrink-0" />
          <div class="space-y-1">
            <div class="font-semibold text-emerald-800 dark:text-emerald-200">阶梯达标判定（Plus → Pro100/Pro200 → Pro500）：</div>
            <div class="flex items-center gap-1.5 flex-wrap">
              <span class="rounded bg-emerald-100/90 dark:bg-emerald-950/60 px-1.5 py-0.5 text-[10px] font-semibold text-emerald-700 dark:text-emerald-300">
                Plus / Pro100 → Pro200
              </span>
              <span class="tabular-nums">
                <template v-if="config.day_calc_mode === 'calendar_days'">
                  跨过 {{ config.required_days }} 个香港自然日（00:00 跨日）
                </template>
                <template v-else>
                  精确满 {{ totalHoursPro200 }}h（{{ config.required_days }}×24h）
                </template>
              </span>
            </div>
            <div class="flex items-center gap-1.5 flex-wrap">
              <span class="rounded bg-violet-100/90 dark:bg-violet-950/60 px-1.5 py-0.5 text-[10px] font-semibold text-violet-700 dark:text-violet-300">
                Pro200 → Pro500
              </span>
              <span class="tabular-nums">
                <template v-if="config.day_calc_mode === 'calendar_days'">
                  跨过 {{ config.pro500_required_days }} 个香港自然日（00:00 跨日）
                </template>
                <template v-else>
                  精确满 {{ totalHoursPro500 }}h（{{ config.pro500_required_days }}×24h）
                </template>
              </span>
            </div>
            <div class="text-[10.5px] text-slate-500 dark:text-slate-400">
              自动识别 <span class="font-mono">prolite</span> (Pro100) / <span class="font-mono">pro</span> (Pro200) / <span class="font-mono">promax</span> (Pro500)，支持 Pro100 → Pro200 → Pro500 连续阶梯，且要求当前账号健康（非降智 / 隔离 / 微降智）。
            </div>
          </div>
        </div>

        <div class="flex items-start gap-2 rounded-lg border border-amber-200/80 dark:border-amber-800/60 bg-white/85 dark:bg-slate-800/70 px-3 py-2 text-slate-700 dark:text-slate-200">
          <ShieldAlert class="w-3.5 h-3.5 text-amber-500 mt-0.5 shrink-0" />
          <div class="space-y-1">
            <div><span class="font-semibold text-amber-800 dark:text-amber-200">触发重置项：</span></div>
            <div class="flex flex-wrap gap-1">
              <span
                class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  config.reset_on_degraded
                    ? 'bg-rose-100/90 text-rose-700 dark:bg-rose-950/60 dark:text-rose-300'
                    : 'bg-slate-100 text-slate-400 dark:bg-slate-800 dark:text-slate-500 line-through'
                "
              >
                确认降智
              </span>
              <span
                class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  config.reset_on_502
                    ? 'bg-rose-100/90 text-rose-700 dark:bg-rose-950/60 dark:text-rose-300'
                    : 'bg-slate-100 text-slate-400 dark:bg-slate-800 dark:text-slate-500 line-through'
                "
              >
                探测 502
              </span>
              <span
                class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  config.reset_on_502 && config.include_sub2api_ops_502
                    ? 'bg-amber-100/90 text-amber-800 dark:bg-amber-950/60 dark:text-amber-300'
                    : 'bg-slate-100 text-slate-400 dark:bg-slate-800 dark:text-slate-500 line-through'
                "
              >
                生产上游 502
              </span>
              <span
                class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                :class="
                  config.reset_on_503
                    ? 'bg-orange-100/90 text-orange-700 dark:bg-orange-950/60 dark:text-orange-300'
                    : 'bg-orange-50 text-orange-600/80 dark:bg-orange-950/30 dark:text-orange-300/80'
                "
              >
                {{ config.reset_on_503 ? '上游 503 重置' : '上游 503 仅预警' }}
              </span>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Settings Body -->
    <div
      class="space-y-5 transition-opacity"
      :class="config.enabled ? 'opacity-100' : 'opacity-60'"
    >
      <!-- Two-Stage Required Days -->
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
        <div class="rounded-xl border border-emerald-200/80 dark:border-emerald-800/60 bg-white dark:bg-slate-800/40 p-3.5 space-y-2.5">
          <div class="flex items-center justify-between gap-2">
            <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              Plus / Pro100 → Pro200 所需连续洁净天数
            </label>
            <div class="flex items-center gap-1 shrink-0">
              <button
                v-for="preset in dayPresets"
                :key="`pro200-${preset}`"
                type="button"
                class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                :class="
                  config.required_days === preset
                    ? 'bg-emerald-500 text-white'
                    : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-emerald-50 hover:text-emerald-700 dark:hover:bg-emerald-950/50'
                "
                @click="patch({ required_days: preset })"
              >
                {{ preset }}天
              </button>
            </div>
          </div>

          <div class="relative">
            <input
              type="number"
              min="1"
              max="90"
              class="input-base py-2 pr-8 tabular-nums"
              :value="config.required_days"
              @input="
                (() => {
                  const v = tryIntInRange(($event.target as HTMLInputElement).value, 1, 90)
                  if (v !== null) patch({ required_days: v })
                })()
              "
              @change="
                patch({
                  required_days: clampInt(($event.target as HTMLInputElement).value, 1, 90, 8)
                })
              "
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">天</span>
          </div>
          <p class="text-[10.5px] text-slate-400">
            范围 1–90 天，默认 8 天；Plus 与 Pro100 账号达标后标记为「可升级 Pro200」。
          </p>
        </div>

        <div class="rounded-xl border border-violet-200/80 dark:border-violet-800/60 bg-white dark:bg-slate-800/40 p-3.5 space-y-2.5">
          <div class="flex items-center justify-between gap-2">
            <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              Pro200 → Pro500 所需连续洁净天数
            </label>
            <div class="flex items-center gap-1 shrink-0">
              <button
                v-for="preset in dayPresets"
                :key="`pro500-${preset}`"
                type="button"
                class="rounded-md px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums transition-colors"
                :class="
                  config.pro500_required_days === preset
                    ? 'bg-violet-600 text-white'
                    : 'bg-slate-100 dark:bg-slate-700/80 text-slate-600 dark:text-slate-300 hover:bg-violet-50 hover:text-violet-700 dark:hover:bg-violet-950/50'
                "
                @click="patch({ pro500_required_days: preset })"
              >
                {{ preset }}天
              </button>
            </div>
          </div>

          <div class="relative">
            <input
              type="number"
              min="1"
              max="90"
              class="input-base py-2 pr-8 tabular-nums"
              :value="config.pro500_required_days"
              @input="
                (() => {
                  const v = tryIntInRange(($event.target as HTMLInputElement).value, 1, 90)
                  if (v !== null) patch({ pro500_required_days: v })
                })()
              "
              @change="
                patch({
                  pro500_required_days: clampInt(($event.target as HTMLInputElement).value, 1, 90, 8)
                })
              "
            />
            <span class="absolute right-2.5 top-1/2 -translate-y-1/2 text-[11px] text-slate-400">天</span>
          </div>
          <p class="text-[10.5px] text-slate-400">
            范围 1–90 天，默认 8 天；Pro200 账号达标后标记为「可升级 Pro500」。
          </p>
        </div>
      </div>

      <!-- Timezone -->
      <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/40 p-3.5 space-y-2">
        <div class="flex items-center justify-between gap-2">
          <label class="text-xs font-semibold text-slate-800 dark:text-slate-100">
            统计基准时区
          </label>
          <span class="rounded-md bg-sky-50 dark:bg-sky-950/60 px-2 py-0.5 text-[10.5px] font-semibold text-sky-700 dark:text-sky-300">
            UTC+8 · HKT
          </span>
        </div>
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 items-center">
          <input
            type="text"
            class="input-base py-2 font-mono bg-slate-50/70 dark:bg-slate-800/70"
            :value="config.timezone || 'Asia/Hong_Kong'"
            placeholder="Asia/Hong_Kong"
            @change="
              patch({
                timezone: ($event.target as HTMLInputElement).value.trim() || 'Asia/Hong_Kong'
              })
            "
          />
          <p class="text-[10.5px] text-slate-400 leading-relaxed">
            默认 <span class="font-mono">Asia/Hong_Kong</span>（香港时间），用于自然日 00:00 跨日与预计达标日期换算；单个账号可在「设置 → Pro 升级养号校准」手动调整档位或起算时间。
          </p>
        </div>
      </div>

      <!-- Day Calculation Mode -->
      <div class="space-y-2">
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
          连续天数计算方式
        </label>
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.day_calc_mode === 'calendar_days'
                ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="pro_day_calc_mode"
              value="calendar_days"
              class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
              :checked="config.day_calc_mode === 'calendar_days'"
              @change="patch({ day_calc_mode: 'calendar_days' })"
            />
            <div class="min-w-0">
              <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-800 dark:text-slate-100">
                <Calendar class="w-3.5 h-3.5 text-emerald-500 shrink-0" />
                香港自然日 00:00 跨日（推荐）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                按香港时间自然日日期相减，每跨过香港零点 00:00 计满 1 天（例：12-01 起算，12-09 00:00 HKT 满 8 天达标）。
              </p>
            </div>
          </label>

          <label
            class="flex items-start gap-2.5 rounded-xl border p-3.5 cursor-pointer transition-all"
            :class="
              config.day_calc_mode === 'exact_hours'
                ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
                : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
            "
          >
            <input
              type="radio"
              name="pro_day_calc_mode"
              value="exact_hours"
              class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
              :checked="config.day_calc_mode === 'exact_hours'"
              @change="patch({ day_calc_mode: 'exact_hours' })"
            />
            <div class="min-w-0">
              <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-800 dark:text-slate-100">
                <Clock class="w-3.5 h-3.5 text-sky-500 shrink-0" />
                精确满 N×24 小时（{{ totalHoursPro200 }}h / {{ totalHoursPro500 }}h）
              </div>
              <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
                严格按起始时刻起满每 24 小时计 1 天，Plus/Pro100→Pro200 需满 {{ totalHoursPro200 }}h、Pro200→Pro500 需满 {{ totalHoursPro500 }}h 无重置事件才达标。
              </p>
            </div>
          </label>
        </div>
      </div>

      <!-- Reset Triggers -->
      <div class="space-y-2.5">
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
          养号重置条件与数据源
        </label>

        <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 divide-y divide-slate-200/70 dark:divide-slate-700/70">
          <!-- reset_on_degraded -->
          <label class="flex items-center justify-between gap-4 px-4 py-3 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                确认降智重置天数
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                探测结果判定为降智（degraded）时，以该降智时间作为新的起点重新累计连续干净天数。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4 shrink-0"
              :checked="config.reset_on_degraded"
              @change="patch({ reset_on_degraded: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <!-- reset_on_502 -->
          <label class="flex items-center justify-between gap-4 px-4 py-3 cursor-pointer">
            <div>
              <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
                上游 502 重置天数
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                探测记录出现上游 HTTP 502 错误时重置连续天数（建议保持开启，避免 502 异常号升级浪费 $200 / $500 订阅费用）。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4 shrink-0"
              :checked="config.reset_on_502"
              @change="patch({ reset_on_502: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <!-- include_sub2api_ops_502 -->
          <label
            class="flex items-center justify-between gap-4 px-4 py-3 pl-7 cursor-pointer transition-opacity"
            :class="config.reset_on_502 ? 'bg-emerald-50/30 dark:bg-emerald-950/15 opacity-100' : 'opacity-55'"
          >
            <div>
              <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-800 dark:text-slate-100">
                同步读取 Sub2API 生产上游 502
                <span class="rounded bg-emerald-100/90 dark:bg-emerald-900/60 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
                  自动排除并发 502
                </span>
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                通过 Sub2API 运维接口同步最近 30 天真实生产上游 502（60s 缓存，自动忽略本地并发限制导致的 502）。
                <span v-if="!config.reset_on_502" class="text-amber-600 dark:text-amber-400">
                  （需同时开启上方「上游 502 重置天数」才会触发重置）
                </span>
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4 shrink-0"
              :checked="config.include_sub2api_ops_502"
              @change="patch({ include_sub2api_ops_502: ($event.target as HTMLInputElement).checked })"
            />
          </label>

          <!-- reset_on_503 -->
          <label class="flex items-center justify-between gap-4 px-4 py-3 cursor-pointer">
            <div>
              <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-800 dark:text-slate-100">
                上游 503 重置天数
                <span class="rounded bg-orange-100/90 dark:bg-orange-950/60 px-1.5 py-0.5 text-[10px] font-medium text-orange-700 dark:text-orange-300">
                  默认关闭 · 保留 503 预警提示
                </span>
              </div>
              <div class="text-[11px] text-slate-500 dark:text-slate-400 mt-0.5">
                关闭时 503 仅在表格「养号」标签旁展示橙色 503 预警提示而不清零天数；勾选后任何上游 503 均重置连续天数。
              </div>
            </div>
            <input
              type="checkbox"
              class="rounded border-slate-300 text-orange-500 focus:ring-orange-500 h-4 w-4 shrink-0"
              :checked="config.reset_on_503"
              @change="patch({ reset_on_503: ($event.target as HTMLInputElement).checked })"
            />
          </label>
        </div>
      </div>
    </div>
  </div>
</template>
