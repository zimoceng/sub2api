<script setup lang="ts">
import { computed } from 'vue'
import type { DashboardGroup, NamingConfig } from '@/types'
import { getPlatformMeta } from '@/utils/format'

const props = defineProps<{
  naming: NamingConfig
  groups?: DashboardGroup[]
}>()

const emit = defineEmits<{
  (e: 'update:naming', value: NamingConfig): void
}>()

function patch(p: Partial<NamingConfig>) {
  emit('update:naming', { ...props.naming, ...p })
}

const groupNameById = computed(() => {
  const map = new Map<number, string>()
  for (const g of props.groups || []) {
    map.set(g.id, g.name)
  }
  return map
})

const minorPlatformEntries = computed(() =>
  Object.entries(props.naming.minor_degraded_group_id_by_platform || {})
)

const degradedPlatformEntries = computed(() =>
  Object.entries(props.naming.degraded_group_id_by_platform || {})
)
</script>

<template>
  <div class="space-y-5">
    <div>
      <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">统一命名与降智归类</h3>
      <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
        配置账号判定降智后在 Sub2API 中自动归类的隔离分组名称、分组迁移方式与备注标记规则。
      </p>
    </div>

    <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
      <div>
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1.5">
          降智归类分组名称
        </label>
        <input
          type="text"
          class="input-base py-2"
          placeholder="例如：降智隔离"
          :value="naming.degraded_group_name"
          @input="patch({ degraded_group_name: ($event.target as HTMLInputElement).value })"
        />
        <p class="mt-1 text-[11px] text-slate-400">
          若对应平台下不存在该名称分组，插件会在首次隔离时自动创建。
        </p>
      </div>

      <div>
        <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1.5">
          备注标签前缀
        </label>
        <input
          type="text"
          class="input-base py-2 font-mono"
          placeholder="[降智隔离]"
          :value="naming.note_tag"
          @input="patch({ note_tag: ($event.target as HTMLInputElement).value })"
        />
        <p class="mt-1 text-[11px] text-slate-400">
          触发隔离时写入账号备注开头，便于在 Sub2API 原生后台快速识别。
        </p>
      </div>
    </div>

    <div
      v-if="degradedPlatformEntries.length > 0"
      class="flex flex-wrap items-center gap-2 text-[11px] text-slate-500 dark:text-slate-400"
    >
      <span class="font-medium">已映射降智隔离分组：</span>
      <span
        v-for="[plat, gid] in degradedPlatformEntries"
        :key="`deg_${plat}`"
        class="inline-flex items-center gap-1 rounded-md border border-rose-200/80 dark:border-rose-800/70 bg-rose-50/70 dark:bg-rose-950/40 px-2 py-0.5 text-rose-700 dark:text-rose-300 font-mono"
      >
        {{ getPlatformMeta(plat).label }} → #{{ gid }}{{ groupNameById.get(gid) ? ` (${groupNameById.get(gid)})` : '' }}
      </span>
    </div>

    <!-- Minor-degraded naming & platform mapping -->
    <div class="rounded-xl border border-amber-200/90 dark:border-amber-800/70 bg-amber-50/40 dark:bg-amber-950/20 p-4 space-y-3.5">
      <div>
        <h4 class="text-xs font-bold text-amber-900 dark:text-amber-200">微降智（503 观察）分组与备注</h4>
        <p class="text-[11px] text-amber-800/80 dark:text-amber-300/80 mt-0.5">
          连续触发上游 503 阈值或人工移入微降智时自动使用的观察分组与备注标签。
        </p>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1.5">
            微降智分组名称
          </label>
          <input
            type="text"
            class="input-base py-2"
            placeholder="微降智"
            :value="naming.minor_degraded_group_name"
            @input="patch({ minor_degraded_group_name: ($event.target as HTMLInputElement).value })"
          />
          <p class="mt-1 text-[11px] text-slate-400">
            默认「微降智」；若对应平台尚无该分组，首次触发时自动创建。
          </p>
        </div>

        <div>
          <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200 mb-1.5">
            微降智备注标签
          </label>
          <input
            type="text"
            class="input-base py-2 font-mono"
            placeholder="[微降智-503观察]"
            :value="naming.minor_note_tag"
            @input="patch({ minor_note_tag: ($event.target as HTMLInputElement).value })"
          />
          <p class="mt-1 text-[11px] text-slate-400">
            移入微降智时写入账号备注；恢复原分组或升级转入降智隔离时自动清理。
          </p>
        </div>
      </div>

      <div class="pt-1 border-t border-amber-200/60 dark:border-amber-800/50">
        <div class="text-[11px] font-semibold text-slate-600 dark:text-slate-300 mb-1.5">
          各平台已映射的微降智分组 ID（minor_degraded_group_id_by_platform）
        </div>
        <div v-if="minorPlatformEntries.length > 0" class="flex flex-wrap gap-2">
          <span
            v-for="[plat, gid] in minorPlatformEntries"
            :key="`minor_${plat}`"
            class="inline-flex items-center gap-1 rounded-md border border-amber-300/80 dark:border-amber-700/70 bg-white/90 dark:bg-slate-800/90 px-2.5 py-1 text-[11px] font-mono text-amber-800 dark:text-amber-200"
          >
            <span class="font-sans font-semibold">{{ getPlatformMeta(plat).label }}</span>
            <span class="text-slate-400">→</span>
            <span>#{{ gid }}</span>
            <span v-if="groupNameById.get(gid)" class="font-sans text-slate-500 dark:text-slate-400">
              ({{ groupNameById.get(gid) }})
            </span>
          </span>
        </div>
        <div v-else class="text-[11px] text-slate-400 dark:text-slate-500">
          尚未映射平台分组 ID（首次自动或手动移入「{{ naming.minor_degraded_group_name || '微降智' }}」时将自动按平台绑定）。
        </div>
      </div>
    </div>

    <!-- Group mode radio cards -->
    <div class="space-y-2">
      <label class="block text-[11px] font-semibold text-slate-700 dark:text-slate-200">
        分组迁移方式
      </label>
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
        <label
          class="flex items-start gap-3 rounded-xl border p-3.5 cursor-pointer transition-all"
          :class="
            naming.degraded_group_mode === 'replace'
              ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
              : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
          "
        >
          <input
            type="radio"
            name="degraded_group_mode"
            value="replace"
            class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
            :checked="naming.degraded_group_mode === 'replace'"
            @change="patch({ degraded_group_mode: 'replace' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              移出原分组并移入降智组（推荐）
            </div>
            <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
              自动记录原分组 ID，隔离期间彻底移出业务分组；5 天后复测正常或手动解除时自动还原原分组。
            </p>
          </div>
        </label>

        <label
          class="flex items-start gap-3 rounded-xl border p-3.5 cursor-pointer transition-all"
          :class="
            naming.degraded_group_mode === 'append'
              ? 'border-emerald-400 bg-emerald-50/50 dark:border-emerald-600 dark:bg-emerald-950/30'
              : 'border-slate-200 dark:border-slate-700 hover:border-slate-300'
          "
        >
          <input
            type="radio"
            name="degraded_group_mode"
            value="append"
            class="mt-0.5 text-emerald-500 focus:ring-emerald-500"
            :checked="naming.degraded_group_mode === 'append'"
            @change="patch({ degraded_group_mode: 'append' })"
          />
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">
              保留原分组并追加降智组
            </div>
            <p class="mt-1 text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
              保留原有分组归属关系，仅额外追加至「{{ naming.degraded_group_name || '降智隔离' }}」分组（仍会配合关闭接单调度）。
            </p>
          </div>
        </label>
      </div>
    </div>

    <!-- Notes checkboxes -->
    <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 p-4 space-y-3">
      <label class="flex items-center justify-between gap-4 cursor-pointer">
        <div>
          <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">隔离时自动写入账号备注</div>
          <div class="text-[11px] text-slate-500 dark:text-slate-400">
            在账号 notes 中追加标签「{{ naming.note_tag || '[降智隔离]' }}」或「{{ naming.minor_note_tag || '[微降智-503观察]' }}」及预计复测时间
          </div>
        </div>
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4"
          :checked="naming.annotate_notes"
          @change="patch({ annotate_notes: ($event.target as HTMLInputElement).checked })"
        />
      </label>

      <div class="border-t border-slate-200/60 dark:border-slate-700/60 pt-3">
        <label class="flex items-center justify-between gap-4 cursor-pointer">
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">恢复正常时还原原备注</div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400">
              复测通过或人工解除隔离后，自动移除降智标记并恢复隔离前的原始备注内容
            </div>
          </div>
          <input
            type="checkbox"
            class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4"
            :checked="naming.restore_notes_on_recovery"
            @change="patch({ restore_notes_on_recovery: ($event.target as HTMLInputElement).checked })"
          />
        </label>
      </div>
    </div>
  </div>
</template>
