<script setup lang="ts">
import { computed, onDeactivated, onUnmounted, ref, shallowRef, watch } from 'vue'
import { api } from '@/api'
import { useI18n, type TranslationKey } from '@/i18n'
import { maskedProxy } from '@/proxy'
import { parseProxy, proxyList } from '@/proxyPool'
import type { Account, ProxyCheck, ServiceConfig } from '@/types'
import DetailDialog from './DetailDialog.vue'
import ProxyBindings from './ProxyBindings.vue'
import ProxyEditor from './ProxyEditor.vue'
import UiIcon from './UiIcon.vue'

const props = defineProps<{
  modelValue: string
  saved: ServiceConfig
  accounts: Account[]
  saving: boolean
  env?: string | undefined
}>()
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
const { t, locale } = useI18n()
const entries = computed(() => proxyList(props.modelValue))
const savedEntries = computed(() => proxyList(props.saved.proxy))
const dirty = computed(() => props.modelValue !== props.saved.proxy)
const active = shallowRef(props.saved.proxy_pool)
const currentExit = ref(props.saved.active_proxy)
const query = ref('')
const filter = ref<'all' | 'up' | 'down' | 'unknown' | 'unused'>('all')
const selected = ref(new Set<string>())
const expanded = ref('')
const binding = shallowRef<{ target: string; account?: Account } | null>(null)
const checking = ref(new Set<string>())
const tested = ref(new Map<string, ProxyCheck>())
const checkMessage = ref('')
const checkFailed = ref(false)
const refreshing = ref(false)
let controller: AbortController | undefined
const edit = ref<{ action: 'add' | 'batch' | 'edit' | 'credentials'; targets: string[] } | null>(
  null,
)
const removal = ref<string[]>([])
const system = computed(
  () => !entries.value.length && !savedEntries.value.length && !!currentExit.value,
)
const locked = computed(() => !!props.env || props.saving)
const running = computed(() => checking.value.size > 0 || refreshing.value)
const timeFormat = computed(
  () =>
    new Intl.DateTimeFormat(locale.value, {
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hour12: false,
    }),
)
const mappings = computed(() => {
  const map = new Map<string, Account[]>()
  for (const account of props.accounts) {
    if (!account.egress) continue
    if (!map.has(account.egress)) map.set(account.egress, [])
    map.get(account.egress)!.push(account)
  }
  return map
})
const rows = computed(() => {
  const snapshot = new Map(active.value.map((entry) => [entry.proxy, entry]))
  const shown = system.value ? proxyList(currentExit.value) : entries.value
  return shown.map((raw, i) => {
    const parsed = parseProxy(raw)
    const live = snapshot.get(raw)
    const test = tested.value.get(raw)
    const manual =
      test && (!live?.checked_at || Date.parse(test.checked_at) >= Date.parse(live.checked_at))
        ? test
        : undefined
    const date = manual?.checked_at ?? live?.checked_at
    const up = manual?.available ?? live?.available
    const status = up === false ? 'down' : date ? 'up' : 'unknown'
    const accounts = mappings.value.get(raw) ?? []
    const address = parsed
      ? parsed.host + (parsed.port ? ':' + parsed.port : '')
      : t('proxy.invalid')
    return {
      raw,
      i,
      parsed,
      live,
      manual,
      date,
      status,
      accounts,
      address,
      pending: !system.value && !savedEntries.value.includes(raw),
    }
  })
})
const choices = computed(() =>
  rows.value
    .filter((row) => !system.value && !row.pending && row.parsed)
    .map((row) => ({
      raw: row.raw,
      position: row.i + 1,
      status: row.status,
      count: row.accounts.length,
    })),
)
// 移出代理池不会解除固定绑定，保留入口方便迁移这些账户。
const outside = computed(() =>
  props.accounts.filter((a) => a.proxy && !rows.value.some((r) => r.raw === a.egress)),
)
function changeBinding(account: Account) {
  binding.value = { account, target: account.proxy }
}
function savedBinding(proxy: string) {
  const moved = binding.value?.account
  binding.value = null
  const destination = proxy || props.accounts.find((a) => a.id === moved?.id)?.egress
  if (destination && rows.value.some((row) => row.raw === destination)) {
    if (!visible.value.some((row) => row.raw === destination)) resetView()
    expanded.value = destination
  }
}
const filters = computed(() => {
  const list: { id: typeof filter.value; label: TranslationKey; count: number }[] = [
    { id: 'all', label: 'logs.all', count: rows.value.length },
    {
      id: 'up',
      label: 'settings.proxyAvailable',
      count: rows.value.filter((r) => r.status === 'up').length,
    },
    {
      id: 'down',
      label: 'settings.proxyUnavailable',
      count: rows.value.filter((r) => r.status === 'down').length,
    },
    {
      id: 'unknown',
      label: 'proxy.unknown',
      count: rows.value.filter((r) => r.status === 'unknown').length,
    },
    {
      id: 'unused',
      label: 'proxy.unused',
      count: rows.value.filter((r) => !r.accounts.length).length,
    },
  ]
  return list
})
const visible = computed(() => {
  const term = query.value.trim().toLowerCase()
  return rows.value.filter((r) => {
    if (
      filter.value === 'unused'
        ? r.accounts.length
        : filter.value !== 'all' && filter.value !== r.status
    )
      return false
    return (
      !term ||
      [r.address, r.parsed?.protocol, ...r.accounts.flatMap((a) => [a.label, a.note])].some(
        (text) => text?.toLowerCase().includes(term),
      )
    )
  })
})
const chosen = computed(() => visible.value.filter((r) => selected.value.has(r.raw)))
const allSelected = computed(
  () => !!visible.value.length && chosen.value.length === visible.value.length,
)
const testable = computed(() =>
  (chosen.value.length ? chosen.value : rows.value).filter((r) => r.live).map((r) => r.raw),
)
const removed = computed(() => savedEntries.value.filter((v) => !entries.value.includes(v)))
const added = computed(() => entries.value.filter((v) => !savedEntries.value.includes(v)))
function impact(values: string[]) {
  return props.accounts.filter((a) => !a.proxy && values.includes(a.egress)).length
}
function resetView() {
  query.value = ''
  filter.value = 'all'
  selected.value.clear()
  expanded.value = ''
}
function replace(values: string[]) {
  if (locked.value) return
  emit('update:modelValue', values.join(','))
  edit.value = null
  removal.value = []
  resetView()
}
function selectVisible() {
  selected.value = allSelected.value ? new Set() : new Set(visible.value.map((r) => r.raw))
}
function checkTitle(date: string | undefined) {
  return date ? new Date(date).toLocaleString(locale.value) : t('proxy.unknown')
}
function cancelChecks() {
  controller?.abort()
  controller = undefined
  checking.value.clear()
  refreshing.value = false
}
function closeDialogs() {
  binding.value = null
  edit.value = null
  removal.value = []
  cancelChecks()
}
onDeactivated(closeDialogs)
onUnmounted(cancelChecks)
watch([query, filter], () => selected.value.clear())
watch(
  () => props.saved,
  (config) => {
    closeDialogs()
    active.value = config.proxy_pool
    currentExit.value = config.active_proxy
    tested.value.clear()
    checkMessage.value = ''
  },
)
watch(
  () => props.modelValue,
  () => {
    resetView()
    checkMessage.value = ''
  },
)

// A fresh snapshot maps server indices to saved URLs. Draft-only entries never trigger a request.
async function probe(values: string[]) {
  if (running.value || props.saving) return
  const task = new AbortController()
  controller = task
  checking.value = new Set(values)
  refreshing.value = true
  checkMessage.value = ''
  checkFailed.value = false
  try {
    const fresh = await api.config()
    if (task.signal.aborted) return
    if (fresh.proxy !== props.saved.proxy) throw new Error('Pool changed')
    active.value = fresh.proxy_pool
    currentExit.value = fresh.active_proxy
    if (!values.length) {
      tested.value.clear()
      return
    }
    const indices = fresh.proxy_pool.flatMap((e, i) => (checking.value.has(e.proxy) ? [i] : []))
    if (indices.length !== values.length) throw new Error('Pool changed')
    const results = await api.checkProxies(indices, task.signal)
    const latest = await api.config()
    if (task.signal.aborted) return
    active.value = latest.proxy_pool
    currentExit.value = latest.active_proxy
    if (indices.some((i) => latest.proxy_pool[i]?.proxy !== fresh.proxy_pool[i]?.proxy))
      throw new Error('Pool changed')
    for (const item of results) tested.value.set(fresh.proxy_pool[item.index]!.proxy, item)
    checkMessage.value = t('proxy.checkOk').replace('{count}', String(results.length))
  } catch {
    if (!task.signal.aborted) {
      checkFailed.value = true
      checkMessage.value = t('proxy.checkFail')
    }
  } finally {
    if (controller === task) cancelChecks()
  }
}
const button =
  'inline-flex min-h-9 shrink-0 items-center justify-center gap-1.5 rounded-md border border-line bg-panel px-3 py-1.5 text-xs font-medium text-gray-300 transition hover:border-line-strong hover:bg-raised hover:text-white disabled:cursor-not-allowed disabled:opacity-50'
const iconButton =
  'inline-flex size-8 shrink-0 items-center justify-center rounded-md text-gray-400 transition hover:bg-raised hover:text-white disabled:opacity-40'
</script>

<template>
  <section id="setting-proxy" class="@container min-w-0 pb-4" :aria-label="t('settings.proxyPool')">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex items-center gap-2">
        <h3 class="text-base font-semibold text-white">{{ t('settings.proxyPool') }}</h3>
        <span
          class="rounded-md border border-line bg-raised px-1.5 py-0.5 text-xs font-medium text-gray-300 tabular-nums"
          >{{ rows.length }}</span
        >
        <button
          v-tooltip="t('app.refresh')"
          :aria-label="t('app.refresh')"
          type="button"
          :class="iconButton"
          :disabled="running || saving"
          @click="probe([])"
        >
          <UiIcon :name="refreshing && !checking.size ? 'spinner' : 'refresh'" :size="14" />
        </button>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button
          v-if="rows.length"
          v-tooltip="t('proxy.checkHint')"
          type="button"
          :class="button"
          :disabled="!testable.length || running || saving"
          @click="probe(testable)"
        >
          <UiIcon :name="checking.size ? 'spinner' : 'requests'" :size="15" />{{
            t(
              checking.size
                ? 'proxy.checking'
                : chosen.length
                  ? 'proxy.checkSelected'
                  : 'proxy.checkAll',
            )
          }}
        </button>
        <button
          v-if="!env"
          type="button"
          :class="button"
          :disabled="saving"
          @click="edit = { action: 'batch', targets: [] }"
        >
          <UiIcon name="importAccounts" :size="14" />{{ t('proxy.batch') }}
        </button>
        <button
          v-if="!env"
          type="button"
          class="inline-flex min-h-9 items-center justify-center gap-1 rounded-md bg-blue-600 px-3 py-1.5 text-xs font-semibold text-white shadow-sm transition hover:bg-blue-500 disabled:opacity-50"
          :disabled="saving"
          @click="edit = { action: 'add', targets: [] }"
        >
          <UiIcon name="add" :size="15" />{{ t('proxy.add') }}
        </button>
      </div>
    </div>
    <p class="mt-2 text-xs leading-5 text-gray-500">
      {{ entries.length ? t('proxy.poolHint') : t('proxy.systemHint') }}
    </p>
    <p v-if="env" class="mt-2 flex items-center gap-1.5 text-xs text-gray-400">
      <UiIcon name="lock" :size="13" />{{ t('settings.environmentLocked').replace('{key}', env) }}
    </p>
    <div
      v-if="dirty"
      class="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs leading-5 text-amber-300"
    >
      <div>
        <p>
          {{ t('proxy.draft') }} ·
          <template v-if="!added.length && !removed.length"
            >{{ t('proxy.default') }} · {{ rows[0]?.address }}</template
          >
          <template v-else>{{
            t('proxy.changes')
              .replace('{add}', String(added.length))
              .replace('{remove}', String(removed.length))
          }}</template>
        </p>
        <p v-if="impact(removed)">
          {{ t('proxy.impact').replace('{count}', String(impact(removed))) }}
        </p>
      </div>
      <button
        type="button"
        class="inline-flex items-center gap-1 rounded px-2 py-1 hover:bg-amber-500/10"
        :disabled="locked"
        @click="emit('update:modelValue', saved.proxy)"
      >
        <UiIcon name="undo" :size="13" />{{ t('common.undo') }}
      </button>
    </div>
    <div v-if="rows.length" class="mt-5">
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div
          class="proxy-filters flex max-w-full items-center gap-1 overflow-x-auto text-xs [scrollbar-width:thin]"
        >
          <button
            v-for="item in filters"
            :key="item.id"
            type="button"
            class="inline-flex min-h-8 shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1.5 transition"
            :aria-pressed="filter === item.id"
            :class="
              filter === item.id
                ? 'bg-blue-600/15 font-medium text-blue-300'
                : 'text-gray-400 hover:bg-raised hover:text-white'
            "
            @click="filter = item.id"
          >
            <span
              v-if="item.id === 'up' || item.id === 'down'"
              class="size-1.5 rounded-full"
              :class="item.id === 'up' ? 'bg-green-400' : 'bg-red-400'"
            ></span>
            {{ t(item.label) }} <span class="tabular-nums opacity-80">{{ item.count }}</span>
          </button>
        </div>
        <label class="relative min-w-0 flex-1 basis-44 @2xl:max-w-64"
          ><UiIcon
            name="search"
            :size="15"
            class="absolute top-1/2 left-2.5 -translate-y-1/2 text-gray-500" /><input
            v-model="query"
            type="search"
            class="h-9 w-full rounded-md border border-line bg-canvas pr-3 pl-8 text-xs text-white placeholder:text-gray-500 focus:border-blue-500 focus:outline-none"
            :placeholder="t('proxy.search')"
            :aria-label="t('proxy.search')"
            @keydown.enter.prevent
        /></label>
      </div>
      <div
        v-if="chosen.length"
        class="mt-3 flex flex-wrap items-center gap-2 rounded-md border border-blue-500/30 bg-blue-500/10 p-2 text-xs text-blue-300"
      >
        <span class="mr-auto px-1">{{
          t('proxy.selected').replace('{count}', String(chosen.length))
        }}</span>
        <button
          type="button"
          :class="button"
          :disabled="locked"
          @click="edit = { action: 'credentials', targets: chosen.map((r) => r.raw) }"
        >
          <UiIcon name="lock" :size="14" />{{ t('proxy.credentials') }}
        </button>
        <button
          type="button"
          class="flex min-h-8 items-center gap-1 rounded px-2 text-red-400 hover:bg-red-500/10"
          :disabled="locked"
          @click="removal = chosen.map((r) => r.raw)"
        >
          <UiIcon name="trash" :size="14" />{{ t('pg.remove') }}
        </button>
        <button
          type="button"
          :class="iconButton"
          :aria-label="t('common.cancel')"
          @click="selected.clear()"
        >
          <UiIcon name="close" :size="14" />
        </button>
      </div>
      <div class="mt-3 overflow-hidden rounded-lg border border-line bg-panel text-xs">
        <div class="proxy-grid bg-raised/60 py-2.5 text-gray-500">
          <input
            v-if="!env && !system"
            type="checkbox"
            :aria-label="t('proxy.first')"
            :checked="allSelected"
            :indeterminate="!!chosen.length && !allSelected"
            :disabled="locked || !visible.length"
            class="size-3.5 accent-blue-600"
            @change="selectVisible"
          /><span v-else />
          <span>{{ t('proxy.address') }}</span
          ><span class="hidden @min-[36rem]:block">{{ t('proxy.status') }}</span
          ><span class="hidden @min-[36rem]:block">{{ t('proxy.binding') }}</span
          ><span class="hidden @min-[36rem]:block">{{ t('proxy.time') }}</span>
          <span class="text-right @min-[36rem]:hidden"
            >{{ visible.length }} / {{ rows.length }}</span
          >
        </div>
        <div
          v-for="row in visible"
          :key="row.raw"
          data-proxy-pool-entry
          class="border-t border-line/80"
          :class="selected.has(row.raw) ? 'bg-blue-500/5' : 'hover:bg-raised/30'"
        >
          <div class="proxy-grid py-2.5">
            <input
              v-if="!env && !system"
              type="checkbox"
              :checked="selected.has(row.raw)"
              :aria-label="row.address"
              :disabled="locked"
              class="size-3.5 accent-blue-600"
              @change="selected.has(row.raw) ? selected.delete(row.raw) : selected.add(row.raw)"
            /><span v-else />
            <div class="min-w-0">
              <p class="font-mono text-[13px] font-medium break-all text-white" dir="ltr">
                {{ row.address }}
              </p>
              <div
                class="mt-1 flex flex-wrap items-center gap-1.5 text-[11px] leading-4 text-gray-500"
              >
                <span v-if="row.parsed" class="font-medium tracking-wide">{{
                  row.parsed.protocol.toUpperCase()
                }}</span>
                <UiIcon v-if="row.parsed?.username" name="lock" :size="11" />
                <span v-if="row.i === 0" class="rounded bg-blue-500/10 px-1.5 text-blue-400">{{
                  t(system ? 'proxy.system' : 'proxy.default')
                }}</span>
              </div>
            </div>
            <div
              class="proxy-state flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1"
              :class="
                row.pending
                  ? 'text-amber-300'
                  : row.status === 'up'
                    ? 'text-green-400'
                    : row.status === 'down'
                      ? 'text-red-400'
                      : 'text-gray-500'
              "
            >
              <UiIcon v-if="checking.has(row.raw)" name="spinner" :size="13" /><span
                v-else
                class="size-1.5 shrink-0 rounded-full bg-current"
              ></span>
              {{
                t(
                  checking.has(row.raw)
                    ? 'proxy.checking'
                    : row.pending
                      ? 'proxy.draft'
                      : row.status === 'up'
                        ? 'settings.proxyAvailable'
                        : row.status === 'down'
                          ? 'settings.proxyUnavailable'
                          : 'proxy.unknown',
                )
              }}
              <span v-if="row.manual?.available" class="text-[11px] tabular-nums text-gray-500"
                >{{ row.manual.duration_ms || '<1' }} ms</span
              >
            </div>
            <div class="proxy-accounts flex items-center gap-1.5">
              <button
                v-if="row.accounts.length"
                type="button"
                class="inline-flex min-h-8 w-fit items-center gap-1 rounded text-left text-gray-300 hover:text-blue-400"
                :aria-expanded="expanded === row.raw"
                @click="expanded = expanded === row.raw ? '' : row.raw"
              >
                {{ t('settings.proxyAccounts').replace('{count}', String(row.accounts.length)) }}
                <UiIcon :name="expanded === row.raw ? 'chevronUp' : 'chevronDown'" :size="13" />
              </button>
              <span v-else-if="system || !row.parsed" class="text-gray-500">{{
                t('proxy.unused')
              }}</span>
              <span v-else-if="row.pending" class="text-gray-500">{{ t('proxy.saveFirst') }}</span>
              <button
                v-if="!system && !row.pending && row.parsed"
                v-tooltip="t('proxy.assign')"
                type="button"
                :aria-label="t('proxy.assign')"
                :disabled="saving"
                class="inline-flex min-h-8 items-center justify-center gap-1 rounded text-blue-400 hover:bg-blue-500/10 hover:text-blue-300 disabled:opacity-50"
                :class="row.accounts.length ? 'min-w-6' : 'text-left'"
                @click="binding = { target: row.raw }"
              >
                <UiIcon name="add" :size="14" /><span v-if="!row.accounts.length">{{
                  t('proxy.assign')
                }}</span>
              </button>
            </div>
            <span v-tooltip="checkTitle(row.date)" class="proxy-time text-gray-500 tabular-nums">{{
              row.date ? timeFormat.format(new Date(row.date)) : '—'
            }}</span>
            <div class="proxy-tools flex items-center justify-end">
              <button
                v-tooltip="t('proxy.probe')"
                type="button"
                :aria-label="t('proxy.probe')"
                :class="iconButton"
                :disabled="running || !row.live || saving"
                @click="probe([row.raw])"
              >
                <UiIcon name="requests" :size="15" />
              </button>
              <template v-if="!env && !system">
                <button
                  v-tooltip="t('proxy.setDefault')"
                  type="button"
                  :aria-label="t('proxy.setDefault')"
                  :class="iconButton"
                  :disabled="!row.i || locked"
                  @click="replace([row.raw, ...entries.filter((v) => v !== row.raw)])"
                >
                  <UiIcon name="arrowUp" :size="15" />
                </button>
                <button
                  v-tooltip="t('common.edit')"
                  type="button"
                  :aria-label="t('common.edit')"
                  :class="iconButton"
                  :disabled="locked"
                  @click="edit = { action: 'edit', targets: [row.raw] }"
                >
                  <UiIcon name="edit" :size="14" />
                </button>
                <button
                  v-tooltip="t('pg.remove')"
                  type="button"
                  :aria-label="t('pg.remove')"
                  :class="[iconButton, 'hover:!text-red-400']"
                  :disabled="locked"
                  @click="removal = [row.raw]"
                >
                  <UiIcon name="trash" :size="14" />
                </button>
              </template>
            </div>
          </div>
          <div
            v-if="expanded === row.raw && row.accounts.length"
            class="divide-y divide-line border-t border-line bg-canvas/70 px-3 @min-[36rem]:pl-10"
          >
            <div
              v-for="account in row.accounts"
              :key="account.id"
              class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2"
              data-bound-account
            >
              <div class="flex min-w-0 flex-1 basis-32 flex-wrap items-center gap-x-2 gap-y-1">
                <span class="break-all font-medium text-gray-200">{{ account.label }}</span
                ><span
                  v-if="account.benefit_tier && account.benefit_tier !== 'Unknown'"
                  class="text-gray-400"
                  >{{ account.benefit_tier }}</span
                >
                <span v-if="!account.enabled" class="text-gray-500">{{ t('state.disabled') }}</span>
                <span
                  class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px]"
                  :class="
                    account.proxy ? 'bg-blue-500/10 text-blue-400' : 'bg-raised text-gray-400'
                  "
                >
                  <UiIcon v-if="account.proxy" name="lock" :size="10" />{{
                    t(account.proxy ? 'proxy.fixed' : 'proxy.auto')
                  }}
                </span>
                <span v-if="account.note" class="break-all text-gray-500">{{ account.note }}</span>
              </div>
              <button
                type="button"
                class="inline-flex min-h-8 shrink-0 items-center gap-1 rounded px-1.5 text-blue-400 hover:bg-blue-500/10"
                :disabled="saving"
                @click="changeBinding(account)"
              >
                {{ t('proxy.change') }}<UiIcon name="chevronRight" :size="13" />
              </button>
            </div>
          </div>
        </div>
        <div
          v-if="!visible.length"
          class="border-t border-line px-4 py-10 text-center text-gray-500"
        >
          {{ t('proxy.noResult')
          }}<button type="button" class="ml-2 text-blue-400" @click="resetView">
            {{ t('proxy.reset') }}
          </button>
        </div>
      </div>
      <div class="mt-2 flex flex-wrap items-center justify-between gap-2 text-xs text-gray-500">
        <span v-if="checkMessage" role="status" :class="{ 'text-red-400': checkFailed }">{{
          checkMessage
        }}</span>
        <button
          v-if="entries.length && !env"
          type="button"
          class="ml-auto flex items-center gap-1.5 rounded px-2 py-2 hover:bg-red-500/10 hover:text-red-400"
          :disabled="locked"
          @click="removal = [...entries]"
        >
          <UiIcon name="trash" :size="13" />{{ t('proxy.clear') }}
        </button>
      </div>
    </div>
    <div
      v-else
      class="mt-5 rounded-lg border border-dashed border-line-strong bg-panel/50 px-5 py-10 text-center"
    >
      <UiIcon name="network" :size="26" class="mx-auto mb-3 text-gray-500" />
      <h4 class="text-sm font-medium text-gray-200">{{ t('proxy.empty') }}</h4>
      <p class="mt-1 text-xs text-gray-500">
        {{ dirty ? t('proxy.draft') : t('settings.activeProxy') }} ·
        {{ t(dirty ? 'proxy.system' : 'settings.proxyDirect') }}
      </p>
    </div>
    <div
      v-if="outside.length"
      class="mt-3 rounded-lg border border-line bg-panel px-3 py-2 text-xs"
      data-bindings-outside
    >
      <h4 class="py-1.5 font-medium text-gray-400">
        {{ t('proxy.outside') }} · {{ outside.length }}
      </h4>
      <div
        v-for="account in outside"
        :key="account.id"
        class="flex flex-wrap items-center justify-between gap-2 border-t border-line py-2"
      >
        <div class="min-w-0 flex-1 basis-40 break-all text-gray-200">
          {{ account.label }}
          <div class="mt-1 font-mono text-gray-400">{{ maskedProxy(account.proxy) }}</div>
        </div>
        <button
          type="button"
          class="min-h-8 rounded px-1.5 text-blue-400 hover:bg-blue-500/10"
          :disabled="saving"
          @click="changeBinding(account)"
        >
          {{ t('proxy.change') }}
        </button>
      </div>
    </div>
    <ProxyBindings
      v-if="binding"
      :accounts="accounts"
      :target="binding.target"
      :account="binding.account"
      :choices="choices"
      @saved="savedBinding"
      @close="binding = null"
    />
    <ProxyEditor
      v-if="edit && !locked"
      :action="edit.action"
      :entries="entries"
      :targets="edit.targets"
      @apply="replace"
      @close="edit = null"
    />
    <DetailDialog
      narrow
      :open="!!removal.length"
      :title="t('proxy.remove').replace('{count}', String(removal.length))"
      @close="removal = []"
    >
      <p v-if="removal.length === entries.length" class="mb-3 text-gray-400">
        {{ t('proxy.removeHint') }}
      </p>
      <ul
        class="max-h-48 space-y-1 overflow-y-auto rounded-md border border-line bg-canvas p-3 font-mono text-xs break-all text-gray-300"
      >
        <li v-for="row in rows.filter((r) => removal.includes(r.raw))" :key="row.i">
          {{ row.address }}
        </li>
      </ul>
      <p v-if="impact(removal)" class="mt-3 text-xs text-amber-300">
        {{ t('proxy.impact').replace('{count}', String(impact(removal))) }}
      </p>
      <div class="mt-5 flex justify-end gap-3">
        <button type="button" :class="button" @click="removal = []">{{ t('common.cancel') }}</button
        ><button
          type="button"
          class="rounded-md bg-red-600 px-4 py-2 text-xs font-medium text-white hover:bg-red-500"
          :disabled="locked"
          @click="replace(entries.filter((v) => !removal.includes(v)))"
        >
          {{ t('pg.remove') }}
        </button>
      </div>
    </DetailDialog>
  </section>
</template>

<style scoped>
.proxy-grid {
  display: grid;
  grid-template-columns: 14px minmax(0, 1fr) auto;
  align-items: center;
  gap: 6px 10px;
  padding-inline: 12px;
}
@container (min-width:36rem) {
  .proxy-grid {
    grid-template-columns: 14px minmax(0, 1fr) minmax(92px, 0.52fr) minmax(108px, 0.58fr) 74px 128px;
    padding-inline: 16px;
  }
}
@container (min-width:36rem) and (max-width:41.999rem) {
  .proxy-grid {
    column-gap: 7px;
    padding-inline: 11px;
    padding-block: 7px;
    grid-template-columns: 14px minmax(0, 1fr) 85px 104px 62px 120px;
  }
  .proxy-tools button {
    width: 30px;
  }
}
@container (max-width:35.999rem) {
  .proxy-tools {
    grid-column: 3;
    grid-row: 1;
  }
  .proxy-state {
    grid-column: 2;
    grid-row: 2;
  }
  .proxy-accounts {
    grid-column: 3;
    grid-row: 2;
    justify-self: end;
  }
  .proxy-time {
    display: none;
  }
}
@container (max-width:24rem) {
  .proxy-grid {
    column-gap: 7px;
    padding-inline: 9px;
  }
  .proxy-tools button {
    width: 33px;
    height: 36px;
  }
  .proxy-filters button {
    padding-inline: 5px;
    gap: 4px;
  }
  .proxy-filters {
    gap: 1px;
  }
}
</style>
