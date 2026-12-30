<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ChevronDown, ChevronRight, Clock, Cpu, Loader2, Play, RefreshCw, Server, X } from 'lucide-vue-next'
import type {
  DashboardAccount,
  DashboardQuestionSummary,
  NormalizedAccountHistory
} from '@/types'
import { api } from '@/api'
import {
  formatCompactDuration,
  formatDateTime,
  formatTriggerLabel,
  getHealthMeta,
  STATUS_COLORS,
  STATUS_LABELS
} from '@/utils/format'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  open: boolean
  account: DashboardAccount | null
  questions: DashboardQuestionSummary[]
  initialQuestionId?: string
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'probed'): void
}>()

const toast = useToast()

const selectedQuestionId = ref('')
const loading = ref(false)
const probing = ref(false)
const errorMsg = ref('')
const history = ref<NormalizedAccountHistory>({ records: [], transitions: [] })
const expandedKeys = ref<Record<string, boolean>>({})

async function loadHistory() {
  if (!props.account) return
  loading.value = true
  errorMsg.value = ''
  try {
    history.value = await api.getAccountHistory(props.account.id, {
      limit: 100,
      question_id: selectedQuestionId.value || undefined
    })
    // Auto-expand first record for quick inspection
    const first = history.value.records[0]
    if (first) {
      expandedKeys.value = { [String(first.id)]: true }
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '加载历史记录失败'
  } finally {
    loading.value = false
  }
}

watch(
  () => [props.open, props.account?.id, props.initialQuestionId] as const,
  ([isOpen, accId, qId]) => {
    if (isOpen && accId) {
      selectedQuestionId.value = qId || ''
      loadHistory()
    }
  },
  { immediate: true }
)

function selectQuestion(qId: string) {
  selectedQuestionId.value = qId
  loadHistory()
}

function toggleRecord(key: string) {
  expandedKeys.value[key] = !expandedKeys.value[key]
}

async function triggerProbeNow() {
  if (!props.account) return
  probing.value = true
  try {
    await api.probeAccount(props.account.id)
    toast.success('探测完成', `账号 #${props.account.id} 已完成即时检测`)
    await loadHistory()
    emit('probed')
  } catch (err) {
    toast.error('即时检测失败', err instanceof Error ? err.message : undefined)
  } finally {
    probing.value = false
  }
}

const healthMeta = computed(() => getHealthMeta(props.account?.checker.health_state))
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open && account"
        class="fixed inset-0 z-50 flex justify-end bg-slate-900/40 dark:bg-black/65 backdrop-blur-[1px]"
        @click.self="emit('close')"
      >
        <div class="flex flex-col w-full max-w-2xl h-full bg-white dark:bg-slate-900 shadow-2xl border-l border-slate-200 dark:border-slate-800">
          <!-- Header -->
          <div class="flex items-start justify-between gap-3 px-5 py-4 border-b border-slate-200/80 dark:border-slate-800 bg-emerald-50/35 dark:bg-slate-900">
            <div class="min-w-0">
              <div class="flex items-center gap-2 flex-wrap">
                <span class="font-mono text-xs text-slate-400">#{{ account.id }}</span>
                <h3 class="text-sm font-bold text-slate-900 dark:text-white truncate">
                  {{ account.name }}
                </h3>
                <span
                  class="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-semibold"
                  :class="healthMeta.badgeClass"
                >
                  <span class="w-1.5 h-1.5 rounded-full" :class="healthMeta.dotClass" />
                  {{ healthMeta.label }}
                </span>
              </div>
              <div v-if="account.email" class="text-[11px] text-slate-400 mt-0.5 truncate">
                {{ account.email }}
              </div>
            </div>

            <div class="flex items-center gap-1.5 shrink-0">
              <button type="button" class="btn-outline py-1.5" :disabled="probing" @click="triggerProbeNow">
                <Loader2 v-if="probing" class="w-3.5 h-3.5 animate-spin text-emerald-500" />
                <Play v-else class="w-3.5 h-3.5 text-emerald-500" />
                立即检测
              </button>
              <button type="button" class="btn-outline p-1.5" :disabled="loading" @click="loadHistory">
                <RefreshCw class="w-3.5 h-3.5" :class="{ 'animate-spin': loading }" />
              </button>
              <button
                type="button"
                class="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800"
                @click="emit('close')"
              >
                <X class="w-4 h-4" />
              </button>
            </div>
          </div>

          <!-- Question filter pills -->
          <div class="flex items-center gap-1.5 px-5 py-2.5 border-b border-slate-100 dark:border-slate-800 overflow-x-auto bg-slate-50/50 dark:bg-slate-900/70">
            <button
              type="button"
              class="rounded-full px-3 py-1 text-xs font-medium whitespace-nowrap transition-colors"
              :class="
                selectedQuestionId === ''
                  ? 'bg-emerald-500 text-white shadow-sm'
                  : 'bg-white dark:bg-slate-800 border border-slate-200 dark:border-slate-700 text-slate-600 dark:text-slate-300 hover:border-emerald-300'
              "
              @click="selectQuestion('')"
            >
              全部题目
            </button>
            <button
              v-for="q in questions"
              :key="q.id"
              type="button"
              class="rounded-full px-3 py-1 text-xs font-medium whitespace-nowrap transition-colors"
              :class="
                selectedQuestionId === q.id
                  ? 'bg-emerald-500 text-white shadow-sm'
                  : 'bg-white dark:bg-slate-800 border border-slate-200 dark:border-slate-700 text-slate-600 dark:text-slate-300 hover:border-emerald-300'
              "
              @click="selectQuestion(q.id)"
            >
              {{ q.name }}
            </button>
          </div>

          <!-- Body -->
          <div class="flex-1 overflow-y-auto p-5 space-y-5">
            <div v-if="loading" class="flex flex-col items-center justify-center py-16 gap-2 text-xs text-slate-400">
              <Loader2 class="w-5 h-5 animate-spin text-emerald-500" />
              正在加载检测历史...
            </div>

            <div
              v-else-if="errorMsg"
              class="rounded-xl border border-red-200 dark:border-red-800 bg-red-50 dark:bg-red-950/40 p-4 text-xs text-red-600 dark:text-red-300"
            >
              {{ errorMsg }}
            </div>

            <template v-else>
              <!-- State Transition Timeline -->
              <div
                v-if="history.transitions.length > 0"
                class="rounded-xl border border-slate-200/80 dark:border-slate-800 bg-slate-50/60 dark:bg-slate-800/40 p-3.5"
              >
                <div class="flex items-center gap-1.5 text-xs font-bold text-slate-700 dark:text-slate-200 mb-2.5">
                  <Clock class="w-3.5 h-3.5 text-emerald-500" />
                  状态变化时间轴
                </div>
                <div class="space-y-1.5 max-h-36 overflow-y-auto pr-1">
                  <div
                    v-for="(tr, idx) in history.transitions"
                    :key="tr.id ?? idx"
                    class="flex items-center justify-between gap-2 text-[11px]"
                  >
                    <div class="flex items-center gap-1.5 min-w-0">
                      <span class="w-1.5 h-1.5 rounded-full shrink-0" :class="getHealthMeta(tr.to_state || tr.state).dotClass" />
                      <span class="font-medium text-slate-700 dark:text-slate-200 truncate">
                        <template v-if="tr.from_state && tr.to_state">
                          {{ getHealthMeta(tr.from_state).label }} → {{ getHealthMeta(tr.to_state).label }}
                        </template>
                        <template v-else>
                          {{ getHealthMeta(tr.state || tr.to_state).label }}
                          <span v-if="tr.duration_seconds != null" class="text-slate-400 font-normal">
                            ({{ formatCompactDuration(tr.duration_seconds) }})
                          </span>
                        </template>
                      </span>
                      <span v-if="tr.reason" class="text-slate-400 truncate">· {{ tr.reason }}</span>
                    </div>
                    <span class="text-slate-400 font-mono text-[10.5px] shrink-0 tabular-nums">
                      {{ formatDateTime(tr.created_at || tr.started_at) }}
                    </span>
                  </div>
                </div>
              </div>

              <!-- Probe History Records -->
              <div class="space-y-2.5">
                <div class="flex items-center justify-between text-xs">
                  <span class="font-bold text-slate-700 dark:text-slate-200">
                    探测记录明细（{{ history.records.length }} 条）
                  </span>
                  <span class="text-[11px] text-slate-400">点击任意记录展开完整 Prompt 与回复</span>
                </div>

                <div
                  v-if="history.records.length === 0"
                  class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 py-12 text-center text-xs text-slate-400"
                >
                  暂无历史探测记录
                </div>

                <div
                  v-for="rec in history.records"
                  :key="String(rec.id)"
                  class="rounded-xl border border-slate-200/90 dark:border-slate-800 bg-white dark:bg-slate-800/40 overflow-hidden"
                >
                  <button
                    type="button"
                    class="w-full flex items-center justify-between gap-2 px-3.5 py-2.5 text-left hover:bg-slate-50/80 dark:hover:bg-slate-800/70 transition-colors"
                    @click="toggleRecord(String(rec.id))"
                  >
                    <div class="flex items-center gap-2 min-w-0">
                      <ChevronDown v-if="expandedKeys[String(rec.id)]" class="w-3.5 h-3.5 text-emerald-500 shrink-0" />
                      <ChevronRight v-else class="w-3.5 h-3.5 text-slate-400 shrink-0" />
                      <span
                        class="inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-semibold text-white shrink-0"
                        :style="{ backgroundColor: STATUS_COLORS[rec.status] || '#94a3b8' }"
                      >
                        {{ STATUS_LABELS[rec.status] || rec.status }}
                      </span>
                      <span class="text-xs font-semibold text-slate-800 dark:text-slate-100 truncate">
                        {{ rec.question_name }}
                      </span>
                      <span
                        v-if="rec.trigger === 'minor_retest'"
                        class="inline-flex items-center rounded bg-amber-100 dark:bg-amber-950/70 border border-amber-300/70 dark:border-amber-700/70 px-1.5 py-0.5 text-[10px] font-semibold text-amber-800 dark:text-amber-300 shrink-0"
                      >
                        {{ formatTriggerLabel(rec.trigger) }}
                      </span>
                      <span
                        v-if="rec.extracted_answer"
                        class="rounded bg-emerald-50 dark:bg-emerald-950/50 px-1.5 py-0.5 text-[10.5px] font-mono text-emerald-700 dark:text-emerald-300 shrink-0"
                      >
                        答: {{ rec.extracted_answer }}
                      </span>
                    </div>

                    <div class="flex items-center gap-2 text-[10.5px] text-slate-400 font-mono tabular-nums shrink-0">
                      <span v-if="rec.http_status">HTTP {{ rec.http_status }}</span>
                      <span v-if="rec.latency_ms != null">{{ rec.latency_ms }}ms</span>
                      <span>{{ formatDateTime(rec.created_at) }}</span>
                    </div>
                  </button>

                  <!-- Expanded details -->
                  <div
                    v-if="expandedKeys[String(rec.id)]"
                    class="border-t border-slate-100 dark:border-slate-800 px-4 py-3.5 space-y-3 bg-slate-50/40 dark:bg-slate-900/50 text-xs"
                  >
                    <div class="flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-slate-500 dark:text-slate-400">
                      <span v-if="rec.model_used" class="inline-flex items-center gap-1 font-mono">
                        <Cpu class="w-3 h-3 text-emerald-500" /> {{ rec.model_used }}
                      </span>
                      <span class="inline-flex items-center gap-1 font-mono">
                        <Server class="w-3 h-3 text-slate-400" /> 代理: {{ rec.proxy_used || '直连' }}
                      </span>
                      <span v-if="rec.trigger">触发: {{ formatTriggerLabel(rec.trigger) }}</span>
                    </div>

                    <div v-if="rec.reason" class="rounded-lg bg-white dark:bg-slate-800/80 border border-slate-200/70 dark:border-slate-700 px-3 py-2 text-[11.5px] text-slate-700 dark:text-slate-200">
                      <span class="font-semibold text-slate-500 dark:text-slate-400">判定说明：</span>
                      {{ rec.reason }}
                    </div>

                    <div v-if="rec.prompt">
                      <div class="text-[11px] font-semibold text-slate-500 dark:text-slate-400 mb-1">发送 Prompt</div>
                      <pre class="max-h-36 overflow-auto rounded-lg bg-slate-100 dark:bg-slate-800/90 p-2.5 text-[11px] font-mono text-slate-700 dark:text-slate-200 whitespace-pre-wrap break-words">{{ rec.prompt }}</pre>
                    </div>

                    <div>
                      <div class="text-[11px] font-semibold text-slate-500 dark:text-slate-400 mb-1">完整模型回复</div>
                      <pre class="max-h-56 overflow-auto rounded-lg bg-slate-900 text-slate-100 p-3 text-[11px] font-mono whitespace-pre-wrap break-words leading-relaxed">{{ rec.raw_answer || rec.answer_preview || '(无回复内容)' }}</pre>
                    </div>
                  </div>
                </div>
              </div>
            </template>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
