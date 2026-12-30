<script setup lang="ts">
import { ref } from 'vue'
import { ChevronRight, Plus, Trash2 } from 'lucide-vue-next'
import type { QuestionConfig, StrategyConfig } from '@/types'

const props = defineProps<{
  strategies: StrategyConfig[]
  questions: QuestionConfig[]
}>()

const emit = defineEmits<{
  (e: 'update:strategies', value: StrategyConfig[]): void
}>()

const expandedId = ref<string>(props.strategies[0]?.id || '')

function toggleExpand(id: string) {
  expandedId.value = expandedId.value === id ? '' : id
}

function updateStrategy(idx: number, patch: Partial<StrategyConfig>) {
  const next = props.strategies.map((s, i) => (i === idx ? { ...s, ...patch } : s))
  emit('update:strategies', next)
}

function toggleQuestion(idx: number, qId: string) {
  const st = props.strategies[idx]
  if (!st) return
  const exists = st.question_ids.includes(qId)
  let nextIds: string[]
  if (exists) {
    nextIds = st.question_ids.filter((id) => id !== qId)
  } else {
    if (st.question_ids.length >= 8) return
    nextIds = [...st.question_ids, qId]
  }
  updateStrategy(idx, { question_ids: nextIds })
}

function addStrategy() {
  const id = `strategy_${Date.now().toString(36)}`
  const defaultQIds = props.questions.filter((q) => q.enabled).slice(0, 8).map((q) => q.id)
  const newStrategy: StrategyConfig = {
    id,
    name: `自定义策略 ${props.strategies.length + 1}`,
    description: '20-30分钟随机探测，降智自动隔离冷却5天',
    enabled: true,
    min_interval_min: 20,
    max_interval_min: 30,
    question_ids: defaultQIds,
    consecutive_degraded_to_quarantine: 1,
    cooldown_days: 5,
    recovery_pass_count: 1,
    auto_stop_schedulable: true,
    auto_move_degraded_group: true,
    on_retest_fail: 'extend_cooldown'
  }
  emit('update:strategies', [...props.strategies, newStrategy])
  expandedId.value = id
}

function removeStrategy(idx: number) {
  const target = props.strategies[idx]
  if (!target || props.strategies.length <= 1) return
  const next = props.strategies.filter((_, i) => i !== idx)
  emit('update:strategies', next)
  if (expandedId.value === target.id) {
    expandedId.value = next[0]?.id || ''
  }
}
</script>

<template>
  <div class="space-y-4">
    <div class="flex items-start justify-between gap-4">
      <div>
        <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">策略库</h3>
        <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
          定义检测间隔、关联题目、触发降智隔离阈值、冷却天数以及 5 天后自动复测恢复规则。
        </p>
      </div>
      <button type="button" class="btn-outline shrink-0" @click="addStrategy">
        <Plus class="w-3.5 h-3.5" />
        新增策略
      </button>
    </div>

    <div class="space-y-2.5">
      <div
        v-for="(st, idx) in strategies"
        :key="st.id"
        class="rounded-xl border border-slate-200/90 dark:border-slate-700/80 bg-white dark:bg-slate-800/50 overflow-hidden transition-colors"
      >
        <!-- Header -->
        <div
          class="flex items-center justify-between gap-3 px-4 py-3 cursor-pointer hover:bg-slate-50/70 dark:hover:bg-slate-800/80 select-none"
          @click="toggleExpand(st.id)"
        >
          <div class="flex items-center gap-2.5 min-w-0">
            <ChevronRight
              class="w-4 h-4 text-slate-400 shrink-0 transition-transform duration-150"
              :class="{ 'rotate-90 text-emerald-500': expandedId === st.id }"
            />
            <div class="min-w-0">
              <div class="flex items-center gap-2 flex-wrap">
                <span class="text-xs font-bold text-slate-800 dark:text-slate-100">{{ st.name }}</span>
                <span
                  class="rounded-md px-1.5 py-0.5 text-[10px] font-medium"
                  :class="
                    st.enabled
                      ? 'bg-emerald-50 text-emerald-700 dark:bg-emerald-950/60 dark:text-emerald-300'
                      : 'bg-slate-100 text-slate-500 dark:bg-slate-700 dark:text-slate-400'
                  "
                >
                  {{ st.enabled ? '启用' : '停用' }}
                </span>
                <span class="text-[11px] text-slate-400 tabular-nums">
                  {{ st.min_interval_min }}-{{ st.max_interval_min }} 分钟 · {{ st.question_ids.length }} 题 · 冷却 {{ st.cooldown_days }} 天
                </span>
              </div>
            </div>
          </div>

          <button
            v-if="strategies.length > 1 && st.id !== 'default'"
            type="button"
            class="p-1.5 rounded-lg text-slate-400 hover:text-red-500 hover:bg-red-50 dark:hover:bg-red-950/40 transition-colors"
            title="删除策略"
            @click.stop="removeStrategy(idx)"
          >
            <Trash2 class="w-3.5 h-3.5" />
          </button>
        </div>

        <!-- Body -->
        <div
          v-if="expandedId === st.id"
          class="border-t border-slate-100 dark:border-slate-700/80 px-4 py-4 space-y-4 bg-slate-50/40 dark:bg-slate-900/30"
        >
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3.5">
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">策略名称</label>
              <input
                type="text"
                class="input-base"
                :value="st.name"
                @input="updateStrategy(idx, { name: ($event.target as HTMLInputElement).value })"
              />
            </div>
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">策略说明</label>
              <input
                type="text"
                class="input-base"
                :value="st.description"
                @input="updateStrategy(idx, { description: ($event.target as HTMLInputElement).value })"
              />
            </div>
          </div>

          <div class="grid grid-cols-2 sm:grid-cols-5 gap-3">
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">最小间隔 (分)</label>
              <input
                type="number"
                min="1"
                max="1440"
                class="input-base tabular-nums"
                :value="st.min_interval_min"
                @input="updateStrategy(idx, { min_interval_min: Math.max(1, Number(($event.target as HTMLInputElement).value) || 20) })"
              />
            </div>
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">最大间隔 (分)</label>
              <input
                type="number"
                min="1"
                max="1440"
                class="input-base tabular-nums"
                :value="st.max_interval_min"
                @input="updateStrategy(idx, { max_interval_min: Math.max(1, Number(($event.target as HTMLInputElement).value) || 30) })"
              />
            </div>
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">触发隔离次数</label>
              <input
                type="number"
                min="1"
                max="20"
                class="input-base tabular-nums"
                :value="st.consecutive_degraded_to_quarantine"
                @input="updateStrategy(idx, { consecutive_degraded_to_quarantine: Math.max(1, Number(($event.target as HTMLInputElement).value) || 1) })"
              />
            </div>
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">隔离冷却 (天)</label>
              <input
                type="number"
                min="0.1"
                step="0.5"
                max="90"
                class="input-base tabular-nums"
                :value="st.cooldown_days"
                @input="updateStrategy(idx, { cooldown_days: Math.max(0.1, Number(($event.target as HTMLInputElement).value) || 5) })"
              />
            </div>
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">复测通过次数</label>
              <input
                type="number"
                min="1"
                max="10"
                class="input-base tabular-nums"
                :value="st.recovery_pass_count"
                @input="updateStrategy(idx, { recovery_pass_count: Math.max(1, Number(($event.target as HTMLInputElement).value) || 1) })"
              />
            </div>
          </div>

          <!-- Question Selection -->
          <div>
            <div class="flex items-center justify-between mb-1.5">
              <label class="text-[11px] font-medium text-slate-600 dark:text-slate-300">
                关联探测题目（最多 8 道，按题库顺序执行）
              </label>
              <span class="text-[11px] text-slate-400 tabular-nums">已选 {{ st.question_ids.length }} / 8</span>
            </div>
            <div class="flex flex-wrap gap-2">
              <label
                v-for="q in questions"
                :key="q.id"
                class="inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs cursor-pointer transition-colors"
                :class="
                  st.question_ids.includes(q.id)
                    ? 'border-emerald-400 bg-emerald-50/70 text-emerald-700 dark:border-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-300'
                    : 'border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 text-slate-600 dark:text-slate-300 hover:border-slate-300'
                "
              >
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
                  :checked="st.question_ids.includes(q.id)"
                  @change="toggleQuestion(idx, q.id)"
                />
                <span class="font-medium">{{ q.name }}</span>
                <span class="text-[10px] opacity-70">({{ q.role === 'judge' ? '判定' : '观察' }})</span>
              </label>
            </div>
          </div>

          <!-- Toggles & Retest Fail Policy -->
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 pt-1">
            <div class="space-y-2 rounded-lg border border-slate-200/70 dark:border-slate-700/70 bg-white dark:bg-slate-800/60 p-3">
              <label class="flex items-center justify-between text-xs cursor-pointer">
                <span class="text-slate-700 dark:text-slate-200">启用本策略</span>
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
                  :checked="st.enabled"
                  @change="updateStrategy(idx, { enabled: ($event.target as HTMLInputElement).checked })"
                />
              </label>
              <label class="flex items-center justify-between text-xs cursor-pointer">
                <span class="text-slate-700 dark:text-slate-200">判定降智后自动停止接单</span>
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
                  :checked="st.auto_stop_schedulable"
                  @change="updateStrategy(idx, { auto_stop_schedulable: ($event.target as HTMLInputElement).checked })"
                />
              </label>
              <label class="flex items-center justify-between text-xs cursor-pointer">
                <span class="text-slate-700 dark:text-slate-200">判定降智后自动移入隔离分组</span>
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
                  :checked="st.auto_move_degraded_group"
                  @change="updateStrategy(idx, { auto_move_degraded_group: ($event.target as HTMLInputElement).checked })"
                />
              </label>
            </div>

            <div class="rounded-lg border border-slate-200/70 dark:border-slate-700/70 bg-white dark:bg-slate-800/60 p-3">
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1.5">
                满冷却期复测仍降智时的处理方式
              </label>
              <select
                class="select-base w-full"
                :value="st.on_retest_fail"
                @change="updateStrategy(idx, { on_retest_fail: ($event.target as HTMLSelectElement).value as StrategyConfig['on_retest_fail'] })"
              >
                <option value="extend_cooldown">继续再隔离 {{ st.cooldown_days }} 天并循环复测</option>
                <option value="manual_hold">标记「待人工处理」并停止自动复测</option>
              </select>
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
