<script setup lang="ts">
import { useI18n } from '@/i18n'
import type { AccountLoginInput } from '@/types'
import AccountProxyField from './AccountProxyField.vue'

// environment 是账户的代理、语言与时区，语言与时区留空时按出口位置填写
const environment = defineModel<AccountLoginInput>({ required: true })
const { t } = useI18n()
</script>

<template>
  <AccountProxyField v-model="environment.proxy" />
  <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
    <label class="block">
      <span class="mb-1 block text-sm font-medium text-gray-400">{{ t('accounts.locale') }}</span>
      <input
        v-model.trim="environment.locale"
        class="w-full rounded border border-line bg-canvas px-3 py-2 text-white transition focus:border-blue-500 focus:outline-none"
        :placeholder="t('accounts.byExit')"
      />
    </label>
    <label class="block">
      <span class="mb-1 block text-sm font-medium text-gray-400">{{ t('accounts.timezone') }}</span>
      <input
        v-model.trim="environment.timezone"
        class="w-full rounded border border-line bg-canvas px-3 py-2 text-white transition focus:border-blue-500 focus:outline-none"
        :placeholder="t('accounts.byExit')"
      />
    </label>
  </div>
</template>
