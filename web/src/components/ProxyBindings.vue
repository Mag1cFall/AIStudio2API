<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import { maskedProxy } from '@/proxy'
import { proxyList } from '@/proxyPool'
import type { Account } from '@/types'
import DetailDialog from './DetailDialog.vue'
import UiIcon from './UiIcon.vue'

const props = defineProps<{
  accounts: Account[]
  choices: { raw: string; status: string; count: number; position: number }[]
  target: string
  account?: Account | undefined
}>()
const emit = defineEmits<{ close: []; saved: [proxy: string] }>()
const { t } = useI18n()
const { showNotice, loadAccountData } = useConsole()
const search = ref('')
const selected = shallowRef(new Map<string, Account>())
const next = ref(props.target)
const progress = ref('')
const error = ref('')
const failed = ref(new Set<string>())
let task: AbortController | undefined
const targetChoice = computed(() => props.choices.find((choice) => choice.raw === next.value))
const pending = computed(() =>
  props.account
    ? props.account.proxy === next.value
      ? []
      : [props.account]
    : Array.from(selected.value.values()),
)
const query = computed(() => search.value.trim().toLowerCase())
const matching = computed(() =>
  props.accounts.filter((a) =>
    [a.label, a.note, a.benefit_tier, maskedProxy(a.egress)].some((s) =>
      s?.toLowerCase().includes(query.value),
    ),
  ),
)
const options = computed(() =>
  props.choices.filter(
    (p) =>
      maskedProxy(p.raw).toLowerCase().includes(query.value) ||
      matching.value.some((a) => a.egress === p.raw),
  ),
)
function choose(a: Account) {
  const copy = new Map(selected.value)
  if (copy.has(a.id)) copy.delete(a.id)
  else copy.set(a.id, a)
  selected.value = copy
  failed.value.delete(a.id)
  error.value = ''
}
function chooseProxy(raw: string) {
  next.value = raw
  error.value = ''
}
function close() {
  task?.abort()
  emit('close')
}
onUnmounted(() => task?.abort())
function current(a: Account) {
  return maskedProxy(a.egress) || t('accounts.direct')
}

// 保存可能要等在途请求结束。逐个读取最新的账户配置，避免沿用打开弹窗时的旧备注、启用状态等字段。
async function apply() {
  if (task || !pending.value.length || (next.value && !targetChoice.value)) return
  const controller = new AbortController()
  task = controller
  const group = pending.value
  const destination = next.value
  let changed = 0
  let stale = false
  failed.value.clear()
  error.value = ''
  try {
    for (const a of group) {
      if (controller.signal.aborted) break
      progress.value = a.label
      try {
        const [list, config] = await Promise.all([api.accounts(), api.config()])
        if (controller.signal.aborted) break
        const latest = list.find((item) => item.id === a.id)
        if (
          !latest ||
          latest.proxy !== a.proxy ||
          latest.egress !== a.egress ||
          (destination && !proxyList(config.proxy).includes(destination))
        ) {
          stale = true
          failed.value.add(a.id)
          continue
        }
        await api.updateAccount(
          latest.id,
          {
            label: latest.label,
            note: latest.note ?? '',
            enabled: latest.enabled,
            locale: latest.locale,
            timezone: latest.timezone,
            proxy: destination,
          },
          controller.signal,
        )
        changed++
        const remaining = new Map(selected.value)
        remaining.delete(a.id)
        selected.value = remaining
      } catch {
        if (!controller.signal.aborted) failed.value.add(a.id)
      }
    }
  } finally {
    await loadAccountData()
    task = undefined
    progress.value = ''
  }
  if (changed) showNotice(t('proxy.updated').replace('{count}', String(changed)), 'success')
  if (controller.signal.aborted) return
  if (!failed.value.size) {
    emit('saved', destination)
    return
  }
  if (stale) selected.value = new Map()
  search.value = ''
  error.value = stale
    ? t('proxy.stale')
    : t('proxy.incomplete').replace('{count}', String(failed.value.size))
}
</script>

<template>
  <DetailDialog open narrow :title="t(account ? 'proxy.change' : 'proxy.assign')" @close="close">
    <div class="space-y-3" data-binding-dialog>
      <div class="flex items-center gap-3 rounded-md border border-line bg-canvas px-3 py-2.5">
        <UiIcon
          :name="account ? 'accounts' : 'network'"
          :size="18"
          class="shrink-0 text-blue-400"
        />
        <div class="min-w-0">
          <div v-if="account" class="mb-1 font-medium break-all text-white">
            {{ account.label }}
            <span
              v-if="account.benefit_tier && account.benefit_tier !== 'Unknown'"
              class="text-xs text-gray-400"
              >{{ account.benefit_tier }}</span
            >
          </div>
          <div v-else class="mb-1 text-xs text-gray-400">{{ t('proxy.pin') }}</div>
          <div class="flex flex-wrap items-center gap-1.5 text-xs">
            <span v-if="account" class="text-gray-400"
              >{{ t('proxy.current') }} ·
              {{ t(account.proxy ? 'proxy.fixed' : 'proxy.auto') }}</span
            >
            <span
              class="font-mono break-all"
              :class="account ? 'text-gray-300' : 'text-sm text-white'"
              >{{ account ? current(account) : maskedProxy(target) }}</span
            >
          </div>
        </div>
      </div>
      <label class="relative block">
        <UiIcon
          name="search"
          :size="15"
          class="absolute top-1/2 left-3 -translate-y-1/2 text-gray-500"
        />
        <input
          v-model="search"
          type="search"
          :disabled="!!progress"
          :placeholder="t(account ? 'proxy.search' : 'accounts.searchPlaceholder')"
          :aria-label="t(account ? 'proxy.choose' : 'accounts.search')"
          class="h-9 w-full rounded-md border border-line bg-canvas pr-3 pl-9 text-sm text-white placeholder:text-gray-500 focus:border-blue-500 focus:outline-none"
          @keydown.enter.prevent
        />
      </label>
      <div
        v-if="account"
        class="max-h-[min(34vh,21rem)] divide-y divide-line overflow-y-auto rounded-md border border-line text-xs"
        role="radiogroup"
        :aria-label="t('proxy.choose')"
      >
        <label
          class="flex min-h-11 cursor-pointer items-center gap-2.5 px-3 py-2 hover:bg-raised"
          :class="{ 'bg-blue-500/10': !next }"
        >
          <input
            type="radio"
            name="egress"
            :disabled="!!progress"
            :checked="!next"
            class="size-4 shrink-0 accent-blue-600"
            @change="chooseProxy('')"
          />
          <span class="font-medium text-white">{{ t('proxy.auto') }}</span
          ><span v-if="!account.proxy" class="ml-auto text-gray-500">{{ t('proxy.current') }}</span>
        </label>
        <label
          v-for="choice in options"
          :key="choice.position"
          class="flex min-h-11 cursor-pointer items-center gap-2.5 px-3 py-2 hover:bg-raised"
          :class="{ 'bg-blue-500/10': choice.raw === next }"
        >
          <input
            type="radio"
            name="egress"
            :disabled="!!progress"
            :checked="choice.raw === next"
            class="size-4 shrink-0 accent-blue-600"
            @change="chooseProxy(choice.raw)"
          />
          <span class="flex min-w-0 flex-1 flex-wrap items-center gap-x-2.5 gap-y-1">
            <span class="min-w-0 grow basis-full sm:basis-52">
              <span class="font-mono break-all text-gray-200"
                >{{ choice.position }}. {{ maskedProxy(choice.raw) }}</span
              >
              <span
                v-if="choice.raw === account.egress"
                class="ml-1 inline-block rounded bg-blue-500/10 px-1 text-[11px] text-blue-400"
                >{{ t('proxy.current') }}</span
              >
            </span>
            <span class="shrink-0 text-gray-500">{{
              t('settings.proxyAccounts').replace('{count}', String(choice.count))
            }}</span>
            <span
              class="shrink-0"
              :class="
                choice.status === 'up'
                  ? 'text-green-400'
                  : choice.status === 'down'
                    ? 'text-red-400'
                    : 'text-gray-500'
              "
              >{{
                t(
                  choice.status === 'up'
                    ? 'settings.proxyAvailable'
                    : choice.status === 'down'
                      ? 'settings.proxyUnavailable'
                      : 'proxy.unknown',
                )
              }}</span
            >
          </span>
        </label>
        <p v-if="!options.length && query" class="py-4 text-center text-gray-500">
          {{ t('proxy.noResult') }}
        </p>
      </div>
      <div
        v-else
        class="max-h-[min(34vh,21rem)] divide-y divide-line overflow-y-auto rounded-md border border-line"
      >
        <label
          v-for="a in matching"
          :key="a.id"
          class="flex min-w-0 items-center gap-3 px-3 py-2.5 text-xs"
          :class="[
            a.proxy === target ? 'cursor-default opacity-65' : 'cursor-pointer hover:bg-raised',
            selected.has(a.id) ? 'bg-blue-500/10' : '',
          ]"
        >
          <input
            type="checkbox"
            :checked="a.proxy === target || selected.has(a.id)"
            :aria-label="a.label"
            :disabled="a.proxy === target || !!progress"
            class="size-4 shrink-0 accent-blue-600"
            @change="choose(a)"
          />
          <span class="min-w-0 flex-1">
            <span class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
              <span class="text-[13px] font-medium break-all text-white">{{ a.label }}</span>
              <span v-if="a.benefit_tier && a.benefit_tier !== 'Unknown'" class="text-gray-400">{{
                a.benefit_tier
              }}</span>
              <span v-if="!a.enabled" class="text-gray-500">{{ t('state.disabled') }}</span>
              <span v-if="a.note" class="truncate text-gray-400">{{ a.note }}</span>
            </span>
            <span class="mt-1 block font-mono break-all text-gray-400">{{ current(a) }}</span>
          </span>
          <UiIcon v-if="failed.has(a.id)" name="warning" :size="14" class="text-red-400" />
          <span class="max-w-24 text-right" :class="a.proxy ? 'text-blue-400' : 'text-gray-400'">{{
            t(a.proxy === target ? 'proxy.pinned' : a.proxy ? 'proxy.fixed' : 'proxy.auto')
          }}</span>
        </label>
        <p v-if="!matching.length" class="px-4 py-7 text-center text-xs text-gray-500">
          {{ t('accounts.noMatches') }}
        </p>
      </div>
      <div
        v-if="account && pending.length"
        class="flex flex-wrap items-center gap-2 text-xs text-blue-400"
      >
        <UiIcon name="chevronRight" :size="13" /><span class="font-medium break-all">{{
          next ? maskedProxy(next) : t('proxy.restore')
        }}</span>
      </div>
      <p
        v-else-if="!account && pending.length"
        class="max-h-14 overflow-y-auto text-xs leading-5 break-all text-blue-400"
      >
        {{ pending.map((a) => a.label).join(' · ') }}
      </p>
      <div class="text-xs leading-5 text-gray-400">
        <p v-if="targetChoice?.status === 'down'" class="text-amber-300">
          {{ t('proxy.failedCheck') }}
        </p>
        <p>{{ t(next ? 'proxy.pinHint' : 'proxy.autoHint') }} {{ t('proxy.immediate') }}</p>
      </div>
      <p v-if="error" role="alert" class="text-sm text-red-400">{{ error }}</p>
      <p
        v-if="progress"
        role="status"
        class="flex items-center gap-2 text-xs break-all text-blue-400"
      >
        <UiIcon name="spinner" :size="14" />{{ progress }} ·
        {{
          t(
            accounts.find((a) => a.label === progress)?.active_requests
              ? 'accounts.waiting'
              : 'pg.savingShort',
          )
        }}
      </p>
      <div class="flex flex-wrap items-center justify-end gap-2 border-t border-line pt-3">
        <button
          type="button"
          class="min-h-9 rounded-md px-3 text-gray-300 hover:bg-raised hover:text-white"
          @click="close"
        >
          {{ t('common.cancel') }}
        </button>
        <button
          type="button"
          :disabled="!!progress || !pending.length || !!(next && !targetChoice)"
          class="min-h-9 rounded-md bg-blue-600 px-3 text-sm font-medium text-white hover:bg-blue-500 disabled:opacity-45"
          @click="apply"
        >
          {{
            account
              ? t(next ? 'proxy.confirmChange' : 'proxy.restore')
              : t('proxy.bindNow').replace('{count}', String(pending.length))
          }}
        </button>
      </div>
    </div>
  </DetailDialog>
</template>
