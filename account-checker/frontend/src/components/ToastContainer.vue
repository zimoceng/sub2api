<script setup lang="ts">
import { CheckCircle2, AlertCircle, AlertTriangle, Info, X } from 'lucide-vue-next'
import { useToast } from '@/composables/useToast'

const { toasts, remove } = useToast()
</script>

<template>
  <Teleport to="body">
    <div class="fixed top-4 right-4 z-[90] flex flex-col gap-2 w-80 max-w-[calc(100vw-2rem)] pointer-events-none">
      <TransitionGroup name="fade">
        <div
          v-for="t in toasts"
          :key="t.id"
          class="pointer-events-auto flex items-start gap-2.5 rounded-xl border px-3.5 py-2.5 shadow-popover backdrop-blur-md transition-all"
          :class="{
            'bg-white/95 dark:bg-slate-900/95 border-emerald-200 dark:border-emerald-800/80': t.type === 'success',
            'bg-white/95 dark:bg-slate-900/95 border-red-200 dark:border-red-800/80': t.type === 'error',
            'bg-white/95 dark:bg-slate-900/95 border-amber-200 dark:border-amber-800/80': t.type === 'warning',
            'bg-white/95 dark:bg-slate-900/95 border-slate-200 dark:border-slate-700': t.type === 'info'
          }"
        >
          <CheckCircle2 v-if="t.type === 'success'" class="w-4 h-4 text-emerald-500 shrink-0 mt-0.5" />
          <AlertCircle v-else-if="t.type === 'error'" class="w-4 h-4 text-red-500 shrink-0 mt-0.5" />
          <AlertTriangle v-else-if="t.type === 'warning'" class="w-4 h-4 text-amber-500 shrink-0 mt-0.5" />
          <Info v-else class="w-4 h-4 text-sky-500 shrink-0 mt-0.5" />

          <div class="flex-1 min-w-0">
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100 leading-snug">
              {{ t.title }}
            </div>
            <div v-if="t.message" class="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400 break-words leading-relaxed">
              {{ t.message }}
            </div>
          </div>

          <button
            type="button"
            class="text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 p-0.5 rounded"
            @click="remove(t.id)"
          >
            <X class="w-3.5 h-3.5" />
          </button>
        </div>
      </TransitionGroup>
    </div>
  </Teleport>
</template>
