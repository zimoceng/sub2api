<script setup lang="ts">
import { ref, watch } from 'vue'
import { Loader2, Play, Server, Cpu } from 'lucide-vue-next'
import type { DashboardAccount, ManualTestResponse, QuestionConfig } from '@/types'
import { api } from '@/api'
import { STATUS_COLORS, STATUS_LABELS } from '@/utils/format'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  accounts: DashboardAccount[]
  questions: QuestionConfig[]
}>()

const toast = useToast()

const selectedAccountId = ref<number | ''>(props.accounts[0]?.id ?? '')
const promptMode = ref<'questions' | 'custom'>('questions')
const selectedQuestionIds = ref<string[]>(props.questions.filter((q) => q.enabled).map((q) => q.id))
const customPrompt = ref('')
const modelOverride = ref('')
const recordToHistory = ref(false)
const running = ref(false)
const result = ref<ManualTestResponse | null>(null)
const errorMsg = ref('')

watch(
  () => props.accounts,
  (list) => {
    if (!selectedAccountId.value && list.length > 0) {
      selectedAccountId.value = list[0].id
    }
  }
)

function toggleQuestionId(id: string) {
  if (selectedQuestionIds.value.includes(id)) {
    selectedQuestionIds.value = selectedQuestionIds.value.filter((x) => x !== id)
  } else {
    selectedQuestionIds.value = [...selectedQuestionIds.value, id]
  }
}

async function runTest() {
  if (!selectedAccountId.value) {
    toast.warning('请先选择测试账号')
    return
  }
  if (promptMode.value === 'questions' && selectedQuestionIds.value.length === 0) {
    toast.warning('请至少勾选一道测试题目')
    return
  }
  if (promptMode.value === 'custom' && !customPrompt.value.trim()) {
    toast.warning('请输入自定义测试 Prompt')
    return
  }

  running.value = true
  errorMsg.value = ''
  result.value = null
  try {
    const res = await api.runManualTest({
      account_id: Number(selectedAccountId.value),
      question_ids: promptMode.value === 'questions' ? selectedQuestionIds.value : undefined,
      custom_prompt: promptMode.value === 'custom' ? customPrompt.value.trim() : undefined,
      model_override: modelOverride.value.trim() || undefined,
      record_to_history: recordToHistory.value
    })
    result.value = res
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '手动测试执行失败'
    toast.error('手动测试失败', errorMsg.value)
  } finally {
    running.value = false
  }
}
</script>

<template>
  <div class="space-y-4">
    <div>
      <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">手动测试</h3>
      <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
        选择任意账号实时发起探测请求，直观查看代理链路、HTTP 响应码、模型原始回复全文及判定依据。
      </p>
    </div>

    <div class="grid grid-cols-1 sm:grid-cols-2 gap-3.5">
      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">目标账号</label>
        <select v-model="selectedAccountId" class="select-base w-full py-2">
          <option value="" disabled>请选择账号...</option>
          <option v-for="acc in accounts" :key="acc.id" :value="acc.id">
            #{{ acc.id }} · {{ acc.name }} [{{ acc.platform }}/{{ acc.type }}]
          </option>
        </select>
      </div>

      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
          模型覆盖（可选）
        </label>
        <input
          v-model="modelOverride"
          type="text"
          class="input-base py-2 font-mono"
          placeholder="留空则使用默认探测模型，如 gpt-6.2-sol 或 auto"
        />
      </div>
    </div>

    <!-- Mode switcher -->
    <div class="flex items-center gap-2">
      <button
        type="button"
        class="rounded-lg px-3 py-1.5 text-xs font-medium border transition-colors"
        :class="
          promptMode === 'questions'
            ? 'border-emerald-400 bg-emerald-50 text-emerald-700 dark:border-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-300'
            : 'border-slate-200 dark:border-slate-700 text-slate-600 dark:text-slate-300'
        "
        @click="promptMode = 'questions'"
      >
        使用题库题目
      </button>
      <button
        type="button"
        class="rounded-lg px-3 py-1.5 text-xs font-medium border transition-colors"
        :class="
          promptMode === 'custom'
            ? 'border-emerald-400 bg-emerald-50 text-emerald-700 dark:border-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-300'
            : 'border-slate-200 dark:border-slate-700 text-slate-600 dark:text-slate-300'
        "
        @click="promptMode = 'custom'"
      >
        临时自定义 Prompt
      </button>
    </div>

    <div v-if="promptMode === 'questions'" class="flex flex-wrap gap-2">
      <label
        v-for="q in questions"
        :key="q.id"
        class="inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs cursor-pointer transition-colors"
        :class="
          selectedQuestionIds.includes(q.id)
            ? 'border-emerald-400 bg-emerald-50/70 text-emerald-700 dark:border-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-300'
            : 'border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 text-slate-600 dark:text-slate-300'
        "
      >
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500"
          :checked="selectedQuestionIds.includes(q.id)"
          @change="toggleQuestionId(q.id)"
        />
        <span class="font-medium">{{ q.name }}</span>
      </label>
    </div>

    <div v-else>
      <textarea
        v-model="customPrompt"
        rows="4"
        class="input-base font-mono text-xs"
        placeholder="输入要实时发送给模型的自定义测试内容..."
      />
    </div>

    <div class="flex flex-wrap items-center justify-between gap-3 pt-1">
      <label class="inline-flex items-center gap-2 text-xs text-slate-600 dark:text-slate-300 cursor-pointer">
        <input
          v-model="recordToHistory"
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500"
        />
        将本次测试结果写入账号历史记录
      </label>

      <button type="button" class="btn-primary py-2 px-4" :disabled="running" @click="runTest">
        <Loader2 v-if="running" class="w-3.5 h-3.5 animate-spin" />
        <Play v-else class="w-3.5 h-3.5" />
        {{ running ? '探测请求中...' : '运行测试' }}
      </button>
    </div>

    <!-- Error alert -->
    <div
      v-if="errorMsg"
      class="rounded-xl border border-red-200 dark:border-red-800/70 bg-red-50 dark:bg-red-950/40 px-4 py-3 text-xs text-red-600 dark:text-red-300"
    >
      {{ errorMsg }}
    </div>

    <!-- Live results -->
    <div v-if="result" class="space-y-3 pt-2">
      <div class="flex flex-wrap items-center gap-3 rounded-xl border border-slate-200/80 dark:border-slate-700 bg-slate-50/70 dark:bg-slate-800/60 px-3.5 py-2.5 text-xs">
        <span v-if="result.model_used" class="inline-flex items-center gap-1 text-slate-700 dark:text-slate-200 font-mono">
          <Cpu class="w-3.5 h-3.5 text-emerald-500" />
          {{ result.model_used }}
        </span>
        <span class="inline-flex items-center gap-1 text-slate-500 dark:text-slate-400 font-mono">
          <Server class="w-3.5 h-3.5 text-slate-400" />
          代理：{{ result.proxy_used || '直连 / 无代理' }}
        </span>
      </div>

      <div
        v-for="(item, idx) in result.results"
        :key="idx"
        class="rounded-xl border border-slate-200/90 dark:border-slate-700 bg-white dark:bg-slate-900/60 overflow-hidden"
      >
        <div class="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 border-b border-slate-100 dark:border-slate-800 bg-slate-50/50 dark:bg-slate-800/50">
          <div class="flex items-center gap-2">
            <span class="text-xs font-bold text-slate-800 dark:text-slate-100">
              {{ item.question_name || '自定义测试' }}
            </span>
            <span
              class="inline-flex items-center rounded-md px-2 py-0.5 text-[10.5px] font-semibold text-white"
              :style="{ backgroundColor: STATUS_COLORS[item.status] || '#94a3b8' }"
            >
              {{ STATUS_LABELS[item.status] || item.status }}
            </span>
          </div>
          <div class="flex items-center gap-3 text-[11px] text-slate-500 dark:text-slate-400 font-mono tabular-nums">
            <span v-if="item.http_status">HTTP {{ item.http_status }}</span>
            <span v-if="item.latency_ms != null">{{ item.latency_ms }} ms</span>
            <span v-if="item.extracted_answer" class="text-emerald-600 dark:text-emerald-400 font-semibold">
              提取答案: {{ item.extracted_answer }}
            </span>
          </div>
        </div>

        <div class="p-4 space-y-2.5 text-xs">
          <div v-if="item.reason" class="text-slate-600 dark:text-slate-300">
            <span class="font-semibold text-slate-500 dark:text-slate-400">判定理由：</span>{{ item.reason }}
          </div>
          <div>
            <div class="text-[11px] font-medium text-slate-500 dark:text-slate-400 mb-1">模型原始回复</div>
            <pre
              class="max-h-56 overflow-auto rounded-lg bg-slate-900 text-slate-100 p-3 text-[11.5px] font-mono whitespace-pre-wrap break-words leading-relaxed"
            >{{ item.raw_answer || '(空回复)' }}</pre>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
