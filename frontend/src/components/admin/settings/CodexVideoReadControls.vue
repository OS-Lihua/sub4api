<template>
  <fieldset :disabled="disabled" class="min-w-0 space-y-3 border-b border-gray-100 pb-5 dark:border-dark-700">
    <legend class="text-base font-semibold text-gray-900 dark:text-white">
      {{ t('admin.settings.codexVideoRead.title') }}
    </legend>
    <div class="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap" aria-describedby="video-read-policy-hint">
      <label
        v-for="option in modes"
        :key="option.value"
        class="flex cursor-pointer items-center justify-center gap-2 rounded-lg border px-3 py-2 text-sm first:col-span-2 focus-within:ring-2 focus-within:ring-primary-500"
        :class="model.mode === option.value
          ? 'border-primary-500 bg-primary-50 text-primary-700 dark:bg-primary-900/20 dark:text-primary-300'
          : 'border-gray-200 text-gray-600 dark:border-dark-600 dark:text-gray-300'"
      >
        <input
          :id="'codex-video-read-' + option.value"
          v-model="model.mode"
          type="radio"
          name="codex-video-read-mode"
          :value="option.value"
          class="h-4 w-4 accent-primary-600"
        />
        {{ t(option.label) }}
      </label>
    </div>
    <p id="video-read-policy-hint" class="text-sm text-gray-500 dark:text-gray-400">
      <template v-if="model.mode === 'inherit'">
        {{ defaults.enabled ? t('admin.settings.codexVideoRead.defaultOn') : t('admin.settings.codexVideoRead.defaultOff') }}
      </template>
      {{ model.mode === 'disabled' ? t('admin.settings.codexVideoRead.stopHint') : t('admin.settings.codexVideoRead.policyHint') }}
    </p>
    <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
      <div>
        <label for="codex-video-read-concurrency" class="input-label">
          {{ t('admin.settings.codexVideoRead.concurrency') }}
        </label>
        <input
          id="codex-video-read-concurrency"
          v-model.number="concurrency"
          type="number"
          min="1"
          step="1"
          :placeholder="String(defaults.max_concurrency)"
          aria-describedby="video-read-limit-hint"
          class="input w-full"
        />
      </div>
      <div>
        <label for="codex-video-read-memory" class="input-label">
          {{ t('admin.settings.codexVideoRead.memory') }}
        </label>
        <input
          id="codex-video-read-memory"
          v-model.number="memoryMiB"
          type="number"
          min="1"
          step="1"
          :placeholder="String(defaults.max_working_bytes / MiB)"
          aria-describedby="video-read-limit-hint"
          class="input w-full"
        />
      </div>
    </div>
    <p id="video-read-limit-hint" class="text-sm text-gray-500 dark:text-gray-400">
      {{ t('admin.settings.codexVideoRead.limitHint', {
        count: defaults.max_concurrency,
        memory: defaults.max_working_bytes / MiB,
      }) }}
    </p>
  </fieldset>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { CodexVideoReadDefaults, CodexVideoReadSettings } from '@/api/admin/settings'

const { t } = useI18n()
defineProps<{ defaults: CodexVideoReadDefaults; disabled: boolean }>()
const model = defineModel<CodexVideoReadSettings>({ required: true })
const MiB = 1024 * 1024
const modes = [
  { value: 'inherit', label: 'admin.settings.codexVideoRead.inherit' },
  { value: 'enabled', label: 'admin.settings.codexVideoRead.enable' },
  { value: 'disabled', label: 'admin.settings.codexVideoRead.disable' },
] as const

const concurrency = computed({
  get: () => model.value.max_concurrency ?? '',
  set: (n: number | '') => { model.value.max_concurrency = n === '' ? null : n },
})
const memoryMiB = computed({
  get: () => model.value.max_working_bytes == null ? '' : model.value.max_working_bytes / MiB,
  set: (n: number | '') => { model.value.max_working_bytes = n === '' ? null : n * MiB },
})
</script>
