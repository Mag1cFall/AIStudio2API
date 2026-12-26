<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from '@/i18n'
import {
  emptyProxy,
  parseImport,
  parseProxy,
  protocols,
  proxyIdentity,
  proxyURL,
  validFields,
} from '@/proxyPool'
import DetailDialog from './DetailDialog.vue'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'

const props = defineProps<{
  action: 'add' | 'batch' | 'edit' | 'credentials'
  entries: string[]
  targets: string[]
}>()
const emit = defineEmits<{ close: []; apply: [values: string[]] }>()
const { t } = useI18n()
const batch = props.action === 'batch'
const auth = props.action === 'credentials'
const title = computed(() =>
  t(
    props.action === 'edit'
      ? 'common.edit'
      : batch
        ? 'proxy.batch'
        : auth
          ? 'proxy.credentials'
          : 'proxy.add',
  ),
)
const fields = ref((props.action === 'edit' && parseProxy(props.targets[0]!)) || emptyProxy())
const revealed = ref(false)
const draft = ref('')
const attempted = ref(false)
const invalidPaste = ref(false)
const field =
  'w-full rounded-md border border-line bg-canvas px-3 py-2 text-sm text-white focus:border-blue-500 focus:outline-none'
const imported = computed(() => parseImport(draft.value, fields.value.protocol, props.entries))
const preview = computed(() => {
  if (batch) return [...props.entries, ...imported.value.added]
  if (auth) {
    if (!fields.value.username || !fields.value.password) return null
    const result: string[] = []
    for (const raw of props.entries) {
      if (!props.targets.includes(raw)) {
        result.push(raw)
        continue
      }
      const parsed = parseProxy(raw)
      if (!parsed) return null
      result.push(
        proxyURL({ ...parsed, username: fields.value.username, password: fields.value.password }),
      )
    }
    return result
  }
  if (!validFields(fields.value) || invalidPaste.value) return null
  const url = proxyURL(fields.value)
  return props.action === 'edit'
    ? props.entries.map((raw) => (raw === props.targets[0] ? url : raw))
    : [...props.entries, url]
})
const validation = computed(() => {
  if (batch) {
    if (imported.value.invalid.length)
      return t('proxy.badRows').replace('{rows}', imported.value.invalid.join(', '))
    if (!imported.value.added.length)
      return t(imported.value.duplicates ? 'proxy.nothing' : 'proxy.invalid')
    return ''
  }
  if (!preview.value) return t('proxy.invalid')
  const identities = new Set<string>()
  for (const url of preview.value) {
    const id = proxyIdentity(url)
    if (identities.has(id)) return t('proxy.duplicate')
    identities.add(id)
  }
  return ''
})

function paste(event: ClipboardEvent) {
  const text = event.clipboardData?.getData('text')?.trim()
  if (!text || (!text.includes('://') && !text.includes('@') && !text.includes(':'))) return
  event.preventDefault()
  const result = parseImport(text, fields.value.protocol, [])
  const parsed =
    result.added.length === 1 && !result.invalid.length ? parseProxy(result.added[0]!) : null
  invalidPaste.value = !parsed
  if (parsed) fields.value = parsed
  else attempted.value = true
}
function pasteList(event: ClipboardEvent) {
  const input = event.target as HTMLInputElement
  const text = event.clipboardData?.getData('text')
  if (!text) return
  event.preventDefault()
  input.setRangeText(
    text.split(/\r?\n/).join(','),
    input.selectionStart ?? 0,
    input.selectionEnd ?? 0,
    'end',
  )
  draft.value = input.value
}
function submit() {
  attempted.value = true
  if (!validation.value && preview.value) emit('apply', preview.value)
}
</script>

<template>
  <DetailDialog open narrow :title="title" @close="emit('close')">
    <form class="space-y-4" autocomplete="off" @submit.prevent="submit">
      <template v-if="batch">
        <p class="text-sm text-gray-400">{{ t('proxy.pasteHelp') }}</p>
        <label class="block text-xs text-gray-400"
          >{{ t('proxy.protocol') }}
          <UiSelect v-model="fields.protocol" :class="[field, 'mt-1.5']"
            ><option v-for="item in protocols" :key="item" :value="item">
              {{ item.toUpperCase() }}
            </option></UiSelect
          >
        </label>
        <div>
          <div class="mb-1.5 flex items-center justify-between gap-2 text-xs text-gray-400">
            <label for="proxy-import">{{ t('proxy.address') }}</label>
            <button
              type="button"
              class="flex items-center gap-1 text-blue-400"
              @click="revealed = !revealed"
            >
              <UiIcon name="eye" :size="14" />{{
                t(revealed ? 'auth.hidePassword' : 'auth.showPassword')
              }}
            </button>
          </div>
          <textarea
            v-if="revealed"
            id="proxy-import"
            v-model="draft"
            rows="5"
            :class="[field, 'font-mono']"
            spellcheck="false"
            placeholder="socks5://host:1080"
          ></textarea>
          <input
            v-else
            id="proxy-import"
            v-model="draft"
            type="password"
            autocomplete="new-password"
            :class="field"
            placeholder="socks5://host:1080"
            @paste="pasteList"
          />
          <p class="mt-1.5 text-xs leading-5 text-gray-500">{{ t('proxy.formats') }}</p>
        </div>
        <div v-if="draft" class="rounded-md border border-line bg-canvas p-3">
          <p class="text-sm text-gray-300">
            {{
              t('proxy.preview')
                .replace('{valid}', String(imported.added.length))
                .replace('{duplicates}', String(imported.duplicates))
            }}
          </p>
          <ul
            v-if="imported.added.length"
            class="mt-2 max-h-36 space-y-1 overflow-y-auto font-mono text-xs break-all text-gray-400"
          >
            <li v-for="(raw, i) in imported.added" :key="i">
              {{ parseProxy(raw)?.protocol.toUpperCase() }} · {{ parseProxy(raw)?.host
              }}<template v-if="parseProxy(raw)?.port">:{{ parseProxy(raw)?.port }}</template>
            </li>
          </ul>
        </div>
      </template>
      <template v-else>
        <template v-if="!auth">
          <label class="block text-xs text-gray-400"
            >{{ t('proxy.address') }}
            <input
              id="proxy-host"
              v-model.trim="fields.host"
              :class="[field, 'mt-1.5']"
              :placeholder="t('proxy.badInput')"
              spellcheck="false"
              @paste="paste"
              @input="invalidPaste = false"
            />
          </label>
          <div class="grid grid-cols-2 gap-3">
            <label class="min-w-0 text-xs text-gray-400"
              >{{ t('proxy.protocol')
              }}<UiSelect v-model="fields.protocol" :class="[field, 'mt-1.5']"
                ><option v-for="item in protocols" :key="item" :value="item">
                  {{ item.toUpperCase() }}
                </option></UiSelect
              ></label
            >
            <label class="min-w-0 text-xs text-gray-400"
              >{{ t('proxy.port')
              }}<input
                id="proxy-port"
                v-model.trim="fields.port"
                :class="[field, 'mt-1.5']"
                inputmode="numeric"
                :placeholder="
                  fields.protocol === 'http' ? '80' : fields.protocol === 'https' ? '443' : '1080'
                "
            /></label>
          </div>
        </template>
        <p v-else class="text-sm text-gray-400">
          {{ t('proxy.selected').replace('{count}', String(targets.length)) }}
        </p>
        <div class="grid gap-3 sm:grid-cols-2">
          <label class="min-w-0 text-xs text-gray-400"
            >{{ t('proxy.user')
            }}<input
              id="proxy-user"
              v-model="fields.username"
              :class="[field, 'mt-1.5']"
              spellcheck="false"
              autocomplete="off"
          /></label>
          <div class="min-w-0 text-xs text-gray-400">
            <label for="proxy-password">{{ t('proxy.secret') }}</label>
            <div class="relative mt-1.5">
              <input
                id="proxy-password"
                v-model="fields.password"
                :type="revealed ? 'text' : 'password'"
                :class="[field, 'pr-10']"
                autocomplete="new-password"
                spellcheck="false"
              />
              <button
                type="button"
                class="absolute inset-y-0 right-0 px-3 hover:text-white"
                :aria-label="t(revealed ? 'auth.hidePassword' : 'auth.showPassword')"
                :aria-pressed="revealed"
                @click="revealed = !revealed"
              >
                <UiIcon name="eye" :size="16" />
              </button>
            </div>
          </div>
        </div>
        <p v-if="!auth" class="text-xs text-gray-500">{{ t('proxy.authHelp') }}</p>
      </template>
      <p
        v-if="validation && (attempted || (batch && draft))"
        role="alert"
        class="text-sm text-red-400"
      >
        {{ validation }}
      </p>
      <div class="flex justify-end gap-2 border-t border-line pt-4">
        <button
          type="button"
          class="rounded-md px-3 py-2 text-gray-400 hover:bg-raised hover:text-white"
          @click="emit('close')"
        >
          {{ t('common.cancel') }}
        </button>
        <button
          type="submit"
          class="rounded-md bg-blue-600 px-4 py-2 font-medium text-white hover:bg-blue-500 disabled:opacity-50"
          :disabled="batch && !imported.added.length"
        >
          {{ t('proxy.apply') }}
        </button>
      </div>
    </form>
  </DetailDialog>
</template>
