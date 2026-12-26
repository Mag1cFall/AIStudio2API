<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api } from '@/api'
import { desktopPlatform } from '@/desktop'
import { useI18n } from '@/i18n'
import type { CamoufoxInstallation, CamoufoxRelease } from '@/types'
import PathPicker from './PathPicker.vue'
import UiCollapse from './UiCollapse.vue'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'

type Mode = 'builtin' | 'local' | 'path' | 'download'

const props = defineProps<{
  path: string
  version: string
  builtinVersion: string
  // warning 与 features 是已保存的选择与内置版本不一致的提醒与不可用的功能，与内置相同时为空
  warning: string
  features: string[]
  builtinMajor: number
  disabled: boolean
}>()
const emit = defineEmits<{ change: [path: string, version: string] }>()
const { t, errorText, logText } = useI18n()

const fieldClass =
  'w-full min-w-0 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-white transition focus:border-blue-500 focus:outline-none'

// mode 是正在查看的来源；只有选中具体的一项才改动配置，选“内置”直接清空两个字段
const mode = ref<Mode>(props.path ? 'path' : props.version ? 'download' : 'builtin')
const installations = ref<CamoufoxInstallation[] | null>(null)
const localError = ref('')
const releases = ref<CamoufoxRelease[] | null>(null)
const releaseError = ref('')
const picking = ref(false)
const detailsOpen = ref(false)

// conclusion 是控件下方的一行结论：是否与内置版本一致与不可用功能的数量
const conclusion = computed(() =>
  [
    props.warning
      ? t('settings.camoufoxMismatch').replace('{major}', String(props.builtinMajor))
      : '',
    props.features.length > 0
      ? t('settings.camoufoxUnavailableCount').replace('{count}', String(props.features.length))
      : '',
  ]
    .filter(Boolean)
    .join(' · '),
)

// impacts 把不可用的功能写成对使用的影响，两项反检测修复合并为一句
const impacts = computed(() => {
  const lines: string[] = []
  let antidetect = 0
  for (const feature of props.features) {
    if (feature.startsWith('共用浏览器方式')) lines.push(t('settings.camoufoxImpactShared'))
    else if (feature.startsWith('无头空闲降帧')) lines.push(t('settings.camoufoxImpactIdle'))
    else antidetect++
  }
  if (antidetect > 0)
    lines.push(t('settings.camoufoxImpactAntidetect').replace('{count}', String(antidetect)))
  return lines
})

// selected 判断本机列表中的一项是否为当前来源，未指定路径与版本时内置那一项为当前来源
const selected = (item: CamoufoxInstallation) =>
  item.path === props.path || (item.builtin && props.path === '' && props.version === '')

const modes: { value: Mode; label: Parameters<typeof t>[0] }[] = [
  { value: 'builtin', label: 'settings.camoufoxSourceBuiltin' },
  { value: 'local', label: 'settings.camoufoxSourceLocal' },
  { value: 'path', label: 'settings.camoufoxSourcePath' },
  { value: 'download', label: 'settings.camoufoxSourceDownload' },
]

watch(
  () => [props.path, props.version] as const,
  ([path, version]) => {
    if (path && mode.value !== 'local' && mode.value !== 'path') mode.value = 'path'
    else if (!path && version) mode.value = 'download'
  },
)

const current = computed(() => {
  if (props.path) return t('settings.camoufoxUsingPath').replace('{path}', props.path)
  if (props.version) return t('settings.camoufoxUsingVersion').replace('{version}', props.version)
  return t('settings.camoufoxUsingBuiltin').replace('{version}', props.builtinVersion)
})

async function loadLocal(): Promise<void> {
  localError.value = ''
  try {
    installations.value = (await api.camoufoxLocal()).installations
  } catch (error) {
    localError.value = errorText(error)
  }
}

async function loadReleases(): Promise<void> {
  releaseError.value = ''
  try {
    releases.value = (await api.camoufoxVersions()).versions
  } catch (error) {
    releaseError.value = errorText(error)
  }
}

function select(next: Mode): void {
  mode.value = next
  if (next === 'builtin') emit('change', '', '')
}

watch(
  mode,
  (next) => {
    if (next === 'local' && installations.value === null) void loadLocal()
    if (next === 'download' && releases.value === null) void loadReleases()
  },
  { immediate: true },
)

// middle 在中间省略过长的路径，保留开头的盘符与末尾的文件名
function middle(path: string, max = 34): string {
  if (path.length <= max) return path
  const head = Math.floor((max - 1) * 0.4)
  return `${path.slice(0, head)}…${path.slice(path.length - (max - 1 - head))}`
}

function releaseLabel(release: CamoufoxRelease): string {
  const marks: string[] = []
  if (release.builtin) marks.push(t('settings.camoufoxTagBuiltin'))
  if (release.installed) marks.push(t('settings.camoufoxTagInstalled'))
  if (!release.same_major)
    marks.push(
      t('settings.camoufoxTagOtherMajor').replace('{major}', String(release.firefox_major)),
    )
  return [release.tag, ...marks].join(' · ')
}

// browse 在桌面窗口调用系统选择框，浏览器端打开页内路径选择器并列出 Camoufox 可执行文件
async function browse(): Promise<void> {
  if (desktopPlatform === '') {
    picking.value = true
    return
  }
  try {
    const { path } = await api.pickPath(props.path.trim())
    if (path) emit('change', path, '')
  } catch (error) {
    localError.value = errorText(error)
  }
}
</script>

<template>
  <div class="w-full min-w-0 space-y-2">
    <div
      class="inline-flex max-w-full rounded-md border border-line bg-canvas p-0.5"
      role="radiogroup"
      :aria-label="t('settings.camoufoxSource')"
    >
      <button
        v-for="item in modes"
        :key="item.value"
        type="button"
        role="radio"
        :aria-checked="mode === item.value"
        :disabled="disabled"
        class="rounded px-2.5 py-1 text-xs transition-colors disabled:opacity-60"
        :class="mode === item.value ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'"
        @click="select(item.value)"
      >
        {{ t(item.label) }}
      </button>
    </div>
    <p v-tooltip.overflow="current" class="truncate text-xs text-gray-400">{{ current }}</p>

    <template v-if="mode === 'local'">
      <p v-if="localError" class="text-xs text-red-300">
        {{ t('settings.camoufoxLoadFailed').replace('{detail}', localError) }}
      </p>
      <p v-else-if="installations === null" class="text-xs text-gray-500">
        <UiIcon name="spinner" :size="12" class="inline" />
      </p>
      <p v-else-if="installations.length === 0" class="text-xs text-gray-500">
        {{ t('settings.camoufoxLocalEmpty') }}
      </p>
      <ul
        v-else
        class="max-h-48 overflow-y-auto rounded-md border border-line [scrollbar-width:thin]"
      >
        <li
          v-for="item in installations"
          :key="item.path"
          class="border-t border-line first:border-t-0"
        >
          <button
            type="button"
            :disabled="disabled"
            class="flex w-full items-start gap-2 px-2.5 py-1.5 text-left text-xs transition hover:bg-raised"
            :class="selected(item) ? 'bg-raised/60' : ''"
            role="radio"
            :aria-checked="selected(item)"
            @click="emit('change', item.builtin ? '' : item.path, '')"
          >
            <span
              class="mt-1 size-3 shrink-0 rounded-full border"
              :class="
                selected(item)
                  ? 'border-blue-400 bg-blue-400 shadow-[inset_0_0_0_2px_var(--color-canvas)]'
                  : 'border-gray-500'
              "
              aria-hidden="true"
            ></span>
            <span class="min-w-0 flex-1">
              <span class="flex items-center gap-1.5 text-gray-200">
                <span class="tabular-nums">{{ item.version }}</span>
                <span
                  v-if="item.builtin"
                  class="rounded bg-blue-500/15 px-1 text-[11px] text-blue-300"
                  >{{ t('settings.camoufoxTagBuiltin') }}</span
                >
                <span v-else class="rounded bg-amber-500/15 px-1 text-[11px] text-amber-300">{{
                  [
                    ...(item.same_major
                      ? []
                      : [
                          t('settings.camoufoxTagOtherMajor').replace(
                            '{major}',
                            String(item.firefox_major),
                          ),
                        ]),
                    t('settings.camoufoxNotRecommended'),
                  ].join(' · ')
                }}</span>
              </span>
              <code v-tooltip="item.path" class="block truncate text-gray-500">{{
                middle(item.path)
              }}</code>
            </span>
          </button>
        </li>
      </ul>
    </template>

    <div v-else-if="mode === 'path'" class="flex items-center gap-1.5">
      <input
        v-tooltip.overflow="path"
        :value="path"
        :class="fieldClass"
        :placeholder="t('settings.camoufoxPathPlaceholder')"
        :aria-label="t('settings.camoufoxSourcePath')"
        :disabled="disabled"
        autocomplete="off"
        spellcheck="false"
        @input="emit('change', ($event.target as HTMLInputElement).value, '')"
        @blur="emit('change', ($event.target as HTMLInputElement).value.trim(), '')"
      />
      <button
        v-tooltip="t('settings.authPathBrowse')"
        type="button"
        class="shrink-0 rounded-md p-2 text-gray-500 transition hover:text-gray-200"
        :aria-label="t('settings.authPathBrowse')"
        :disabled="disabled"
        @click="browse"
      >
        <UiIcon name="folder" :size="15" />
      </button>
    </div>

    <template v-else-if="mode === 'download'">
      <UiSelect
        v-if="!releaseError"
        :model-value="version"
        :class="fieldClass"
        :aria-label="t('settings.camoufoxSourceDownload')"
        :disabled="disabled"
        @update:model-value="emit('change', '', String($event))"
      >
        <option value="" disabled>{{ t('settings.camoufoxVersionPick') }}</option>
        <option v-if="releases === null" value="loading" disabled>
          {{ t('common.loading') }}
        </option>
        <option v-for="release in releases ?? []" :key="release.tag" :value="release.tag">
          {{ releaseLabel(release) }}
        </option>
      </UiSelect>
      <template v-else>
        <input
          :value="version"
          :class="fieldClass"
          :placeholder="t('settings.camoufoxVersionManual')"
          :aria-label="t('settings.camoufoxSourceDownload')"
          :disabled="disabled"
          autocomplete="off"
          spellcheck="false"
          @input="emit('change', '', ($event.target as HTMLInputElement).value.trim())"
        />
        <p class="text-xs text-gray-500">
          {{ t('settings.camoufoxLoadFailed').replace('{detail}', releaseError) }}
        </p>
      </template>
    </template>

    <div v-if="conclusion">
      <div class="flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
        <span v-tooltip.overflow="conclusion" class="line-clamp-2 min-w-0 flex-1">{{
          conclusion
        }}</span>
        <button
          type="button"
          class="shrink-0 text-blue-400 hover:text-blue-300"
          :aria-expanded="detailsOpen"
          @click="detailsOpen = !detailsOpen"
        >
          {{ t('logs.details') }}
        </button>
      </div>
      <UiCollapse :open="detailsOpen">
        <ul
          class="mt-2 max-h-32 list-disc space-y-0.5 overflow-y-auto rounded-md border border-line py-1.5 pr-2.5 pl-6 text-xs leading-5 text-gray-400 [scrollbar-width:thin]"
        >
          <li v-if="warning">{{ logText(warning) }}</li>
          <li v-for="line in impacts" :key="line">{{ line }}</li>
        </ul>
      </UiCollapse>
    </div>

    <PathPicker
      :open="picking"
      :start="path.trim()"
      kind="camoufox"
      @close="picking = false"
      @choose="
        (chosen) => {
          picking = false
          emit('change', chosen, '')
        }
      "
    />
  </div>
</template>
