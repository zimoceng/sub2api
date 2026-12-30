<script setup lang="ts">
import { computed, ref } from 'vue'
import type { SparklineItem } from '@/types'
import { formatDateTime, STATUS_COLORS, STATUS_LABELS } from '@/utils/format'

const props = defineProps<{
  questionId: string
  questionName: string
  items: SparklineItem[]
}>()

const emit = defineEmits<{
  (e: 'inspect', questionId: string): void
}>()

const recentItems = computed(() => {
  const list = props.items || []
  return list.slice(-20)
})

const hoveredItem = ref<SparklineItem | null>(null)
const tooltipStyle = ref<Record<string, string>>({})

function onEnter(item: SparklineItem, event: MouseEvent) {
  hoveredItem.value = item
  const target = event.currentTarget as HTMLElement | null
  if (!target) return
  const rect = target.getBoundingClientRect()
  const cardWidth = 276
  const margin = 12
  let left = rect.left + rect.width / 2 - cardWidth / 2
  if (left < margin) left = margin
  if (left + cardWidth > window.innerWidth - margin) {
    left = window.innerWidth - margin - cardWidth
  }
  const showBelow = rect.top < 175
  if (showBelow) {
    tooltipStyle.value = {
      left: `${Math.round(left)}px`,
      top: `${Math.round(rect.bottom + 8)}px`,
      width: `${cardWidth}px`
    }
  } else {
    tooltipStyle.value = {
      left: `${Math.round(left)}px`,
      bottom: `${Math.round(window.innerHeight - rect.top + 8)}px`,
      width: `${cardWidth}px`
    }
  }
}

function onLeave() {
  hoveredItem.value = null
}

function barColor(item: SparklineItem): string {
  return STATUS_COLORS[item.status] || '#94a3b8'
}
</script>

<template>
  <div class="flex items-center gap-2 py-0.5 group/row">
    <button
      type="button"
      class="w-[62px] shrink-0 text-left text-[11px] text-slate-500 dark:text-slate-400 hover:text-emerald-600 dark:hover:text-emerald-400 truncate transition-colors"
      :title="`点击查看「${questionName}」完整历史`"
      @click="emit('inspect', questionId)"
    >
      {{ questionName }}
    </button>

    <div
      v-if="recentItems.length > 0"
      class="flex items-center gap-[2.5px] cursor-pointer"
      @click="emit('inspect', questionId)"
    >
      <span
        v-for="(item, idx) in recentItems"
        :key="`${item.run_id}_${idx}`"
        class="inline-block w-[4.5px] h-[13px] rounded-[1.5px] transition-transform duration-100 hover:scale-y-125 hover:brightness-110"
        :style="{ backgroundColor: barColor(item) }"
        @mouseenter="onEnter(item, $event)"
        @mouseleave="onLeave"
      />
    </div>
    <span v-else class="text-[10.5px] text-slate-300 dark:text-slate-600 italic">暂无记录</span>

    <Teleport to="body">
      <div
        v-if="hoveredItem"
        class="fixed z-[95] pointer-events-none rounded-xl border border-slate-200/90 dark:border-slate-700 bg-white/98 dark:bg-slate-900/98 p-3 shadow-popover backdrop-blur-md text-xs"
        :style="tooltipStyle"
      >
        <div class="flex items-center justify-between gap-2 pb-1.5 border-b border-slate-100 dark:border-slate-800">
          <span class="font-semibold text-slate-800 dark:text-slate-100 truncate">
            {{ questionName }}
          </span>
          <span
            class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded-md text-[10.5px] font-semibold text-white shrink-0"
            :style="{ backgroundColor: barColor(hoveredItem) }"
          >
            {{ STATUS_LABELS[hoveredItem.status] || hoveredItem.status }}
          </span>
        </div>

        <div class="mt-2 space-y-1 text-[11px]">
          <div class="flex items-center justify-between text-slate-500 dark:text-slate-400 tabular-nums">
            <span>{{ formatDateTime(hoveredItem.created_at) }}</span>
            <span class="flex items-center gap-1.5 font-mono">
              <span v-if="hoveredItem.http_status">HTTP {{ hoveredItem.http_status }}</span>
              <span v-if="hoveredItem.latency_ms != null">{{ hoveredItem.latency_ms }}ms</span>
            </span>
          </div>

          <div
            v-if="hoveredItem.answer_preview"
            class="rounded-md bg-slate-50 dark:bg-slate-800/80 px-2 py-1 text-slate-700 dark:text-slate-200 font-mono text-[10.5px] line-clamp-3 break-all"
          >
            {{ hoveredItem.answer_preview }}
          </div>

          <div v-if="hoveredItem.reason" class="text-slate-600 dark:text-slate-300 leading-snug">
            <span class="text-slate-400">判定：</span>{{ hoveredItem.reason }}
          </div>

          <div class="pt-0.5 text-[10px] text-emerald-600 dark:text-emerald-400">
            点击查看完整历史与原始回复 →
          </div>
        </div>
      </div>
    </Teleport>
  </div>
</template>
