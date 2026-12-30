<script setup lang="ts">
import { ref } from 'vue'
import { GripVertical, Trash2 } from 'lucide-vue-next'
import type { JudgeType, QuestionConfig, QuestionRole } from '@/types'

const props = defineProps<{
  questions: QuestionConfig[]
}>()

const emit = defineEmits<{
  (e: 'update:questions', value: QuestionConfig[]): void
}>()

const expandedIds = ref<Record<string, boolean>>({})
const selectedTemplate = ref<'custom' | 'ciallo' | 'math'>('custom')
const draggingIndex = ref<number | null>(null)
const dragOverIndex = ref<number | null>(null)

function toggleExpand(id: string) {
  expandedIds.value[id] = !expandedIds.value[id]
}

function updateQuestion(idx: number, patch: Partial<QuestionConfig>) {
  const next = props.questions.map((q, i) => (i === idx ? { ...q, ...patch } : q))
  emit('update:questions', next)
}

function updateJudgeConfig(idx: number, patch: Record<string, unknown>) {
  const target = props.questions[idx]
  if (!target) return
  updateQuestion(idx, {
    judge_config: {
      ...(target.judge_config || {}),
      ...patch
    }
  })
}

function listToText(arr?: string[]): string {
  return Array.isArray(arr) ? arr.join('\n') : ''
}

function textToList(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean)
}

function onDragStart(idx: number, e: DragEvent) {
  draggingIndex.value = idx
  if (e.dataTransfer) {
    e.dataTransfer.effectAllowed = 'move'
    e.dataTransfer.setData('text/plain', String(idx))
  }
}

function onDragOver(idx: number, e: DragEvent) {
  e.preventDefault()
  if (e.dataTransfer) e.dataTransfer.dropEffect = 'move'
  dragOverIndex.value = idx
}

function onDrop(targetIdx: number, e: DragEvent) {
  e.preventDefault()
  const fromIdx = draggingIndex.value
  draggingIndex.value = null
  dragOverIndex.value = null
  if (fromIdx === null || fromIdx === targetIdx) return
  const list = [...props.questions]
  const [moved] = list.splice(fromIdx, 1)
  if (!moved) return
  list.splice(targetIdx, 0, moved)
  const reordered = list.map((q, i) => ({ ...q, sort_order: i }))
  emit('update:questions', reordered)
}

function onDragEnd() {
  draggingIndex.value = null
  dragOverIndex.value = null
}

function addQuestion() {
  const id = `q_${Date.now().toString(36)}`
  let newQ: QuestionConfig

  if (selectedTemplate.value === 'ciallo') {
    newQ = {
      id,
      name: 'Ciallo 暗号',
      enabled: true,
      role: 'judge',
      sort_order: props.questions.length,
      prompt: 'ciallo',
      judge_type: 'ciallo',
      judge_config: {
        normal_patterns: ['c・w<', '∠・ω<', '∠・w<', '⌒★', '★', '☆', '(∠', '(c・'],
        degraded_patterns: ['^\\s*ciallo!?\\s*$'],
        case_sensitive: false
      },
      model_override: '',
      builtin: false
    }
  } else if (selectedTemplate.value === 'math') {
    newQ = {
      id,
      name: '数学推理测试',
      enabled: true,
      role: 'judge',
      sort_order: props.questions.length,
      prompt: '不使用任何外部工具，请直接推理并给出最终阿拉伯数字答案：\n一个袋子里有红球 7 个、蓝球 9 个、白球 8 个，最少摸出几个球才能保证拿到至少 1 个红球和 1 个蓝球？',
      judge_type: 'number_answer',
      judge_config: {
        expected_number: '18'
      },
      model_override: '',
      builtin: false
    }
  } else {
    newQ = {
      id,
      name: `自定义题目 ${props.questions.length + 1}`,
      enabled: true,
      role: 'observe',
      sort_order: props.questions.length,
      prompt: '',
      judge_type: 'keyword_include',
      judge_config: {
        keywords: [],
        match_all: false,
        case_sensitive: false
      },
      model_override: '',
      builtin: false
    }
  }

  emit('update:questions', [...props.questions, newQ])
  expandedIds.value[id] = true
}

function deleteQuestion(idx: number) {
  const next = props.questions.filter((_, i) => i !== idx).map((q, i) => ({ ...q, sort_order: i }))
  emit('update:questions', next)
}

function roleLabel(role: QuestionRole): string {
  return role === 'judge' ? '判定降智' : '仅观察'
}
</script>

<template>
  <div class="space-y-4">
    <div>
      <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">题库</h3>
      <p class="text-xs text-slate-500 dark:text-slate-400 mt-1">
        拖动题目右侧手柄排序。手动和定时检测都从上往下执行已选题目。
      </p>
    </div>

    <!-- Draggable question list matching Screenshot 2 -->
    <div class="space-y-2.5">
      <div
        v-for="(q, idx) in questions"
        :key="q.id"
        :draggable="!expandedIds[q.id]"
        class="rounded-xl border bg-white dark:bg-slate-800/60 transition-all"
        :class="[
          dragOverIndex === idx && draggingIndex !== idx
            ? 'border-emerald-400 ring-2 ring-emerald-500/20'
            : 'border-slate-200/90 dark:border-slate-700/80',
          draggingIndex === idx ? 'opacity-50' : 'opacity-100'
        ]"
        @dragstart="onDragStart(idx, $event)"
        @dragover="onDragOver(idx, $event)"
        @drop="onDrop(idx, $event)"
        @dragend="onDragEnd"
      >
        <!-- Card header row -->
        <div
          class="flex items-center justify-between gap-3 px-4 py-3.5 cursor-pointer select-none hover:bg-slate-50/70 dark:hover:bg-slate-800/80 rounded-xl"
          @click="toggleExpand(q.id)"
        >
          <div class="flex items-center gap-2.5 min-w-0">
            <span
              class="inline-block text-[10px] text-slate-600 dark:text-slate-300 transition-transform duration-150"
              :class="{ 'rotate-90 text-emerald-600 dark:text-emerald-400': expandedIds[q.id] }"
            >
              ▶
            </span>
            <span class="text-[13px] font-semibold text-slate-800 dark:text-slate-100 truncate">
              {{ q.name || '未命名题目' }}
              <span class="mx-1 text-slate-300 dark:text-slate-600">·</span>
              <span :class="q.enabled ? 'text-slate-700 dark:text-slate-200' : 'text-slate-400'">
                {{ q.enabled ? '启用' : '禁用' }}
              </span>
              <span class="mx-1 text-slate-300 dark:text-slate-600">·</span>
              <span
                :class="
                  q.role === 'judge'
                    ? 'text-slate-700 dark:text-slate-200'
                    : 'text-amber-600 dark:text-amber-400'
                "
              >
                {{ roleLabel(q.role) }}
              </span>
            </span>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <div
              draggable="true"
              class="p-1 rounded text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 cursor-grab active:cursor-grabbing"
              title="按住拖动排序"
              @click.stop
              @dragstart.stop="onDragStart(idx, $event)"
            >
              <GripVertical class="w-4 h-4" />
            </div>
          </div>
        </div>

        <!-- Expanded editor -->
        <div
          v-if="expandedIds[q.id]"
          class="border-t border-slate-100 dark:border-slate-700/80 px-4 py-4 space-y-3.5 bg-slate-50/50 dark:bg-slate-900/40 rounded-b-xl"
        >
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">题目名称</label>
              <input
                type="text"
                class="input-base"
                :value="q.name"
                @input="updateQuestion(idx, { name: ($event.target as HTMLInputElement).value })"
              />
            </div>

            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">启用与判定角色</label>
              <div class="grid grid-cols-3 gap-1 p-0.5 rounded-lg bg-slate-100 dark:bg-slate-800 border border-slate-200/70 dark:border-slate-700">
                <button
                  type="button"
                  class="rounded-md py-1 text-[11px] font-medium transition-colors"
                  :class="
                    q.enabled && q.role === 'judge'
                      ? 'bg-emerald-500 text-white shadow-sm'
                      : 'text-slate-600 dark:text-slate-300 hover:bg-white/60 dark:hover:bg-slate-700'
                  "
                  @click="updateQuestion(idx, { enabled: true, role: 'judge' })"
                >
                  判定降智
                </button>
                <button
                  type="button"
                  class="rounded-md py-1 text-[11px] font-medium transition-colors"
                  :class="
                    q.enabled && q.role === 'observe'
                      ? 'bg-amber-500 text-white shadow-sm'
                      : 'text-slate-600 dark:text-slate-300 hover:bg-white/60 dark:hover:bg-slate-700'
                  "
                  @click="updateQuestion(idx, { enabled: true, role: 'observe' })"
                >
                  仅观察
                </button>
                <button
                  type="button"
                  class="rounded-md py-1 text-[11px] font-medium transition-colors"
                  :class="
                    !q.enabled
                      ? 'bg-slate-600 text-white shadow-sm'
                      : 'text-slate-600 dark:text-slate-300 hover:bg-white/60 dark:hover:bg-slate-700'
                  "
                  @click="updateQuestion(idx, { enabled: false })"
                >
                  禁用
                </button>
              </div>
            </div>

            <div>
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
                单独模型覆盖（可选）
              </label>
              <input
                type="text"
                class="input-base font-mono"
                placeholder="留空则跟随平台默认模型"
                :value="q.model_override"
                @input="updateQuestion(idx, { model_override: ($event.target as HTMLInputElement).value })"
              />
            </div>
          </div>

          <div>
            <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">探测 Prompt</label>
            <textarea
              rows="4"
              class="input-base font-mono text-[11.5px] leading-relaxed"
              placeholder="输入发送给模型的探测题面..."
              :value="q.prompt"
              @input="updateQuestion(idx, { prompt: ($event.target as HTMLTextAreaElement).value })"
            />
          </div>

          <!-- Judge Type & Dynamic Config -->
          <div class="rounded-lg border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-800/70 p-3 space-y-3">
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">评判规则类型</label>
                <select
                  class="select-base w-full"
                  :value="q.judge_type"
                  @change="updateQuestion(idx, { judge_type: ($event.target as HTMLSelectElement).value as JudgeType })"
                >
                  <option value="ciallo">Ciallo 暗号规则（颜文字识别）</option>
                  <option value="number_answer">精确数字答案（推理题提取数字）</option>
                  <option value="keyword_include">关键词包含（包含则正常）</option>
                  <option value="keyword_exclude">关键词排除（包含则判降智）</option>
                  <option value="regex">正则表达式匹配</option>
                </select>
              </div>

              <!-- Number answer expected value -->
              <div v-if="q.judge_type === 'number_answer'">
                <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">期望正确答案数字</label>
                <input
                  type="text"
                  class="input-base font-mono"
                  placeholder="例如：21"
                  :value="String(q.judge_config?.expected_number ?? '')"
                  @input="updateJudgeConfig(idx, { expected_number: ($event.target as HTMLInputElement).value.trim() })"
                />
              </div>

              <!-- Regex pattern -->
              <div v-else-if="q.judge_type === 'regex'">
                <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">正则表达式</label>
                <input
                  type="text"
                  class="input-base font-mono"
                  placeholder="例如：\\b21\\b"
                  :value="String(q.judge_config?.pattern ?? '')"
                  @input="updateJudgeConfig(idx, { pattern: ($event.target as HTMLInputElement).value })"
                />
              </div>
            </div>

            <!-- Ciallo config -->
            <div v-if="q.judge_type === 'ciallo'" class="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
                  正常特征列表（每行一个，命中任意即判正常）
                </label>
                <textarea
                  rows="3"
                  class="input-base font-mono text-[11px]"
                  :value="listToText(q.judge_config?.normal_patterns)"
                  @input="updateJudgeConfig(idx, { normal_patterns: textToList(($event.target as HTMLTextAreaElement).value) })"
                />
              </div>
              <div>
                <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
                  降智特征正则（每行一个，命中即判降智）
                </label>
                <textarea
                  rows="3"
                  class="input-base font-mono text-[11px]"
                  :value="listToText(q.judge_config?.degraded_patterns)"
                  @input="updateJudgeConfig(idx, { degraded_patterns: textToList(($event.target as HTMLTextAreaElement).value) })"
                />
              </div>
            </div>

            <!-- Keyword include / exclude -->
            <div v-else-if="q.judge_type === 'keyword_include' || q.judge_type === 'keyword_exclude'" class="space-y-2">
              <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300">
                关键词列表（每行一个）
              </label>
              <textarea
                rows="3"
                class="input-base font-mono text-[11px]"
                :value="listToText(q.judge_config?.keywords)"
                @input="updateJudgeConfig(idx, { keywords: textToList(($event.target as HTMLTextAreaElement).value) })"
              />
              <div class="flex flex-wrap items-center gap-4 text-[11px] text-slate-600 dark:text-slate-300">
                <label v-if="q.judge_type === 'keyword_include'" class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input
                    type="checkbox"
                    class="rounded border-slate-300 text-emerald-500"
                    :checked="Boolean(q.judge_config?.match_all)"
                    @change="updateJudgeConfig(idx, { match_all: ($event.target as HTMLInputElement).checked })"
                  />
                  需同时包含全部关键词
                </label>
                <label class="inline-flex items-center gap-1.5 cursor-pointer">
                  <input
                    type="checkbox"
                    class="rounded border-slate-300 text-emerald-500"
                    :checked="Boolean(q.judge_config?.case_sensitive)"
                    @change="updateJudgeConfig(idx, { case_sensitive: ($event.target as HTMLInputElement).checked })"
                  />
                  区分大小写
                </label>
              </div>
            </div>

            <!-- Regex extra flags -->
            <div v-else-if="q.judge_type === 'regex'" class="flex flex-wrap items-center gap-4 text-[11px] text-slate-600 dark:text-slate-300">
              <label class="inline-flex items-center gap-1.5 cursor-pointer">
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500"
                  :checked="q.judge_config?.must_match !== false"
                  @change="updateJudgeConfig(idx, { must_match: ($event.target as HTMLInputElement).checked })"
                />
                命中正则视为正常（取消勾选则命中视为降智）
              </label>
              <label class="inline-flex items-center gap-1.5 cursor-pointer">
                <input
                  type="checkbox"
                  class="rounded border-slate-300 text-emerald-500"
                  :checked="Boolean(q.judge_config?.case_sensitive)"
                  @change="updateJudgeConfig(idx, { case_sensitive: ($event.target as HTMLInputElement).checked })"
                />
                区分大小写
              </label>
            </div>
          </div>

          <div class="flex items-center justify-between pt-1">
            <span class="text-[11px] text-slate-400 font-mono">ID: {{ q.id }}</span>
            <button
              type="button"
              class="inline-flex items-center gap-1 text-xs text-red-500 hover:text-red-600 px-2 py-1 rounded-lg hover:bg-red-50 dark:hover:bg-red-950/40 transition-colors"
              @click="deleteQuestion(idx)"
            >
              <Trash2 class="w-3.5 h-3.5" />
              删除题目
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- Bottom add bar matching Screenshot 2 -->
    <div class="flex flex-wrap items-center gap-2.5 pt-2">
      <select v-model="selectedTemplate" class="select-base py-2 min-w-[144px]">
        <option value="custom">自定义题目</option>
        <option value="ciallo">Ciallo 模板</option>
        <option value="math">数学推理模板</option>
      </select>
      <button type="button" class="btn-outline py-2 px-3.5" @click="addQuestion">
        新增题目
      </button>
      <span class="text-xs text-slate-400 tabular-nums">
        {{ questions.length }} 道题目 · 每组最多选择 8 道
      </span>
    </div>
  </div>
</template>
