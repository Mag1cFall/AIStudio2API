<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import { parseProxy, proxyList } from '@/proxyPool'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'

const proxy = defineModel<string>({ required: true })
const { config } = useConsole()
const { t } = useI18n()
const custom = ref(false)
const show = ref(false)
const pool = computed(() => proxyList(config.value?.proxy ?? ''))
const choices = computed(() =>
  pool.value.map((raw, index) => {
    const address = parseProxy(raw)
    const name = address
      ? address.protocol.toUpperCase() +
        ' · ' +
        address.host +
        (address.port ? ':' + address.port : '')
      : t('proxy.invalid')
    return { id: String(index), name: index + 1 + '. ' + name }
  }),
)
const selected = computed({
  get() {
    if (custom.value) return 'custom'
    if (!proxy.value) return 'auto'
    const index = pool.value.indexOf(proxy.value)
    return index < 0 ? 'custom' : String(index)
  },
  set(key: string) {
    const current = proxy.value
    custom.value = key === 'custom'
    proxy.value = custom.value ? current : (pool.value[Number(key)] ?? '')
    show.value = false
  },
})
watch(selected, () => {
  show.value = false
})
</script>
<template>
  <div class="space-y-1.5" data-account-proxy>
    <p class="text-sm font-medium text-gray-400">{{ t('accounts.proxy') }}</p>
    <UiSelect
      v-model="selected"
      :aria-label="t('accounts.proxy')"
      class="w-full min-w-0 rounded border border-line bg-canvas px-3 py-2 text-white"
    >
      <option value="auto">{{ t('proxy.auto') }}</option>
      <option v-for="choice in choices" :key="choice.id" :value="choice.id">
        {{ choice.name }}
      </option>
      <option value="custom">{{ t('pg.samplingCustom') }}</option>
    </UiSelect>
    <div v-if="selected === 'custom'" class="relative">
      <input
        v-model.trim="proxy"
        :aria-label="t('proxy.address')"
        :type="show ? 'text' : 'password'"
        autocomplete="new-password"
        spellcheck="false"
        class="w-full rounded border border-line bg-canvas py-2 pr-10 pl-3 text-white transition focus:border-blue-500 focus:outline-none"
        placeholder="socks5://127.0.0.1:1080"
      />
      <button
        type="button"
        class="absolute inset-y-0 right-0 px-3 text-gray-400 hover:text-white"
        :aria-pressed="show"
        :aria-label="t(show ? 'auth.hidePassword' : 'auth.showPassword')"
        @click="show = !show"
      >
        <UiIcon name="eye" :size="15" />
      </button>
    </div>
    <p v-if="proxy" class="flex items-center gap-1.5 text-xs text-gray-500">
      <UiIcon name="lock" :size="12" />{{ t('proxy.fixedHint') }}
    </p>
  </div>
</template>
