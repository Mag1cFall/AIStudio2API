<script setup lang="ts">
import { nextTick, ref, useTemplateRef } from 'vue'
import { api, type AdminSession } from '@/api'
import { useI18n } from '@/i18n'
import ThemeToggle from './ThemeToggle.vue'

const emit = defineEmits<{ authenticated: [session: AdminSession] }>()
const { t, errorText } = useI18n()
const username = ref('')
const password = ref('')
const passwordShown = ref(false)
const passwordInput = useTemplateRef<HTMLInputElement>('passwordInput')
const remember = ref(false)
const busy = ref(false)
const error = ref('')

// togglePasswordShown 切换密码明文与密文显示，保留焦点与光标位置
function togglePasswordShown(): void {
  const input = passwordInput.value
  const start = input?.selectionStart ?? null
  const end = input?.selectionEnd ?? null
  passwordShown.value = !passwordShown.value
  if (input) {
    void nextTick(() => {
      input.focus()
      if (start !== null && end !== null) input.setSelectionRange(start, end)
    })
  }
}

// login 提交管理员凭据并清理密码输入，登录失败时焦点回到密码框
async function login(): Promise<void> {
  busy.value = true
  error.value = ''
  try {
    emit('authenticated', await api.login(username.value, password.value, remember.value))
  } catch (cause) {
    error.value = errorText(cause)
  } finally {
    password.value = ''
    busy.value = false
  }
  if (error.value) {
    await nextTick()
    passwordInput.value?.focus()
  }
}
</script>

<template>
  <main class="flex h-full items-center justify-center overflow-auto bg-canvas p-6">
    <form
      class="w-full max-w-sm space-y-5 rounded-lg border border-line bg-panel p-7"
      @submit.prevent="login"
    >
      <div class="flex items-center justify-between gap-2">
        <h1 class="text-xl font-semibold text-white">AIStudio2API</h1>
        <ThemeToggle />
      </div>
      <label class="block">
        <span class="mb-2 block text-sm text-gray-300">{{ t('auth.username') }}</span>
        <input
          v-model.trim="username"
          name="username"
          autocomplete="username"
          autofocus
          required
          class="w-full rounded border border-line bg-canvas px-3 py-2 text-white focus:border-blue-500 focus:outline-none"
        />
      </label>
      <div class="block">
        <label for="login-password" class="mb-2 block text-sm text-gray-300">{{
          t('auth.password')
        }}</label>
        <div
          class="flex items-center gap-1 rounded border border-line bg-canvas pr-1 transition focus-within:border-blue-500"
        >
          <input
            id="login-password"
            ref="passwordInput"
            v-model="password"
            name="password"
            :type="passwordShown ? 'text' : 'password'"
            autocomplete="current-password"
            required
            class="min-w-0 flex-1 bg-transparent px-3 py-2 text-white focus:outline-none"
          />
          <button
            type="button"
            class="shrink-0 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-gray-200"
            :aria-pressed="passwordShown"
            @pointerdown.prevent
            @click="togglePasswordShown"
          >
            {{ passwordShown ? t('auth.hidePassword') : t('auth.showPassword') }}
          </button>
        </div>
      </div>
      <label class="flex w-fit cursor-pointer items-center gap-2 text-sm text-gray-300">
        <input v-model="remember" type="checkbox" name="remember" class="size-4 accent-blue-600" />
        {{ t('auth.remember') }}
      </label>
      <div class="space-y-2">
        <p role="alert" class="min-h-[1.375rem] text-sm text-red-300">{{ error }}</p>
        <button
          :disabled="busy"
          type="submit"
          class="w-full rounded bg-blue-600 px-3 py-2 font-medium text-white transition hover:bg-blue-500 disabled:opacity-50"
        >
          {{ busy ? t('common.loading') : t('auth.login') }}
        </button>
      </div>
    </form>
  </main>
</template>
