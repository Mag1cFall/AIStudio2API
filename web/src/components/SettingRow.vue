<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import HelpHint from './HelpHint.vue'

const props = defineProps<{
  label: string
  controlId?: string
  groupId?: string
  description?: string
  // effect 是保存后的生效时机：立即、重启生成服务、重启程序、下次启动程序
  effect: 'immediate' | 'service' | 'management' | 'launch'
  changed?: boolean
  env?: string | undefined
  // envNote 是部分控件由环境变量决定时的说明，整行控件仍可编辑
  envNote?: string | undefined
  // wide 表示控件列加宽，放得下成对的模型下拉
  wide?: boolean
  // disabled 表示该项当前不可操作，置灰控件与标题但仍可查看说明
  disabled?: boolean
}>()

const { t } = useI18n()

// descriptionParts 是按以连字符开头的词（如 -build）拆开的说明，奇数位是这些词
const descriptionParts = computed(
  () => props.description?.split(/(?<![\p{L}\p{N}_])(-[\p{L}\p{N}]+)/u) ?? [],
)
</script>

<template>
  <div
    class="group/row @container border-b border-line py-3.5 last:border-b-0 last:pb-0 [&:has([role=switch]:not(:disabled))_label]:cursor-pointer"
  >
    <div
      class="flex flex-col gap-3 has-[[role=switch]]:flex-row has-[[role=switch]]:items-center has-[[role=switch]]:justify-between @xl:flex-row @xl:items-start @xl:justify-between @xl:has-[[role=switch]]:items-start"
    >
      <div class="min-w-0 flex-1 @xl:max-w-md @xl:min-w-40 @xl:pt-2">
        <div class="flex flex-wrap items-center gap-2">
          <span
            v-if="groupId"
            :id="`${groupId}-label`"
            class="text-sm font-medium"
            :class="disabled ? 'text-gray-400' : 'text-gray-200'"
            >{{ label }}</span
          >
          <label
            v-else
            :for="controlId"
            class="text-sm font-medium"
            :class="disabled ? 'text-gray-400' : 'text-gray-200'"
            >{{ label }}</label
          >
          <slot name="tag" />
          <HelpHint :label="label">
            <p v-if="description">
              <template v-for="(part, index) in descriptionParts" :key="index">
                <span v-if="index % 2" class="whitespace-nowrap">{{ part }}</span>
                <template v-else>{{ part }}</template>
              </template>
            </p>
            <p :class="description ? 'mt-1.5 text-gray-500' : 'text-gray-500'">
              {{ t(`settings.effect.${effect}`) }}
            </p>
          </HelpHint>
        </div>
        <p v-if="changed && effect !== 'immediate'" class="mt-1 text-xs text-gray-500">
          {{ t(`settings.effect.${effect}`) }}
        </p>
        <p v-if="env ?? envNote" class="mt-1 text-xs text-gray-400">
          {{ t('settings.environmentLocked').replace('{key}', (env ?? envNote)!) }}
        </p>
        <slot name="note" />
      </div>
      <fieldset
        :disabled="env !== undefined || disabled"
        class="w-full min-w-0 disabled:opacity-60 has-[[role=switch]]:flex has-[[role=switch]]:w-auto has-[[role=switch]]:shrink-0 @xl:has-[[role=switch]]:py-[11px]"
        :class="wide ? '@xl:w-[30rem]' : '@xl:w-80 @xl:shrink-0'"
      >
        <slot />
      </fieldset>
    </div>
  </div>
</template>
