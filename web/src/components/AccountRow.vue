<script lang="ts">
// AccountReason 是悬窗中显示的账户或任务、原因类别与完整原因，syncError 是同时存在的目录同步失败原因
export interface AccountReason {
  title: string
  kind: string
  text: string
  restricted?: boolean
  verificationRequired?: boolean
  syncError?: string | undefined
}

// reasonClass 是账户行与任务列表中打开原因悬窗的按钮样式
export const reasonClass =
  'shrink-0 text-xs text-gray-400 underline underline-offset-2 transition hover:text-gray-200'
</script>

<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import {
  displayState,
  stateKeys,
  useTransitionText,
  type DisplayAccountState,
} from '@/accountState'
import { elapsedText, useSecondClock } from '@/elapsed'
import { useI18n, type TranslationKey } from '@/i18n'
import { maskedProxy } from '@/proxy'
import { tapTooltip } from '@/tooltip'
import type { Account } from '@/types'
import CamoufoxProgressBar from './CamoufoxProgressBar.vue'
import UiIcon from './UiIcon.vue'

// AccountRow 是账户列表的一行，账户与各项状态不变时不重新渲染
const props = defineProps<{
  account: Account
  selected: boolean
  // added 表示列表按添加时间排列，摘要带上添加日期
  added: boolean
  // pending 表示有账户操作正在进行，改动账户的按钮暂不可用
  pending: boolean
  refreshing: boolean
  queued: boolean
  toggling: boolean
  relogging: boolean
  verifying: boolean
  // download 是登录或验证等待 Camoufox 下载的进度
  download: { size: string; percent: number | null } | undefined
  // failure 是最近一次刷新失败的原因
  failure: string | undefined
}>()
const emit = defineEmits<{
  toggle: []
  models: [event: MouseEvent]
  state: [state: 'ready' | 'disabled']
  reason: [reason: AccountReason]
  login: []
  verify: []
  refresh: []
  edit: [event: MouseEvent]
  delete: []
}>()

const { t, locale } = useI18n()
const { transitionStep, transitionElapsed } = useTransitionText()
const menuOpen = ref(false)
const state = computed(() => displayState(props.account))
const locked = computed(() => props.pending || props.refreshing || props.toggling)

const stateTone: Record<DisplayAccountState, string> = {
  ready: 'bg-green-400/10 text-green-400',
  busy: 'bg-blue-400/10 text-blue-400',
  cooldown: 'bg-yellow-400/10 text-yellow-400',
  auth_required: 'bg-red-400/10 text-red-400',
  verification_required: 'bg-amber-400/10 text-amber-400',
  restricted: 'bg-red-400/10 text-red-400',
  unavailable: 'bg-red-400/10 text-red-400',
  disabled: 'bg-gray-500/10 text-gray-500',
}
const accountIconClass =
  'flex size-7 items-center justify-center rounded text-gray-400 transition hover:bg-line disabled:opacity-50'

const now = useSecondClock(() => props.account.transition !== undefined)
const transitionTitles: Record<NonNullable<Account['transition']>, TranslationKey> = {
  draining: 'accounts.stageDisabling',
  syncing: 'accounts.stageSyncing',
  saving: 'accounts.stageSaving',
  refreshing: 'accounts.stageRefreshing',
}
const step = computed(() => transitionStep(props.account))
const elapsed = computed(() => transitionElapsed(props.account, now.value))
const operation = computed(() =>
  [t(transitionTitles[props.account.transition!]), step.value].filter(Boolean).join(' · '),
)
// operationLabel 是宽屏状态按钮上的后台操作文字：读取目录与核对验证两步只写步骤，其余写操作与步骤
const operationLabel = computed(() =>
  ['catalog', 'verifying'].includes(props.account.transition_step ?? '')
    ? step.value
    : operation.value,
)
const operationText = computed(() => [operation.value, elapsed.value].filter(Boolean).join(' · '))

// 占位文字让各行的状态列与说明列同宽，操作与按钮出现时宽度不变，各种文字各占一行，列宽取最长的一行
const stateSizer = computed(() =>
  Object.values(stateKeys)
    .map((key) => t(key))
    .join('\n'),
)
const reasonSizer = computed(() =>
  [t('accounts.reason'), t('accounts.refreshFailed'), t('accounts.syncFailed')].join('\n'),
)
// transitionSizer 是停用时等待在途请求的文字，宽屏下状态列按它留出位置（上限 18rem），更长的文字截断
const transitionSizer = computed(
  () =>
    `${t('accounts.stageDisabling')} · ${t('accounts.waitingRequests').replace('{count}', '88')}`,
)
// elapsedSizer 是 888 秒的已用时间文字，已用时间按它留出位置
const elapsedSizer = computed(() => elapsedText(0, 888000, locale.value))

// addedDate 是账户的添加日期，没有记录时为空
const addedDate = computed(() => {
  const time = Date.parse(props.account.added_at ?? '')
  return Number.isNaN(time) ? '' : new Date(time).toLocaleDateString(locale.value)
})

const summary = computed(() => {
  const { account } = props
  return [
    props.added && addedDate.value
      ? t('accounts.addedDate').replace('{date}', addedDate.value)
      : '',
    account.benefit_tier === 'Unknown' ? t('accounts.tierUnknown') : account.benefit_tier,
    account.egress ? maskedProxy(account.egress) : t('accounts.direct'),
    account.locale,
    account.timezone,
    account.pairing_renewed_at
      ? t('accounts.pairingRenewed').replace(
          '{time}',
          new Date(account.pairing_renewed_at).toLocaleString(locale.value, {
            month: 'numeric',
            day: 'numeric',
            hour: '2-digit',
            minute: '2-digit',
            hour12: false,
          }),
        )
      : '',
  ]
    .filter(Boolean)
    .join(' · ')
})

// problem 是状态旁说明按钮的文字与点开后的内容：账户自身的原因在前，其次是最近一次刷新失败与目录同步失败
const problem = computed<{ label: TranslationKey; reason: AccountReason } | undefined>(() => {
  const { label: title, message, catalog_error: syncError } = props.account
  if (message) {
    const restricted = props.account.state === 'restricted'
    const verificationRequired = restricted && Boolean(props.account.verification_required)
    return {
      label: 'accounts.reason',
      reason: {
        title,
        kind: t(stateKeys[state.value]),
        text: message,
        restricted: restricted && !verificationRequired,
        verificationRequired,
        syncError,
      },
    }
  }
  const text = props.failure ?? syncError
  if (!text) return undefined
  const label = props.failure ? 'accounts.refreshFailed' : 'accounts.syncFailed'
  return { label, reason: { title, kind: t(label), text } }
})

// toggleRow 点击账户行时勾选或取消该账户，点击行内控件与拖选文字时不切换
function toggleRow(event: MouseEvent): void {
  const path = event.composedPath()
  if (path.some((node) => node instanceof Element && node.matches('button, a, input'))) return
  if (!getSelection()!.isCollapsed) return
  emit('toggle')
}
</script>

<template>
  <div
    class="flex cursor-pointer flex-wrap items-center gap-x-4 gap-y-2 border-b border-line/60 px-4 py-2.5 transition-colors @5xl:col-span-4 @5xl:grid @5xl:grid-cols-subgrid"
    :class="selected ? 'bg-blue-500/[0.06]' : 'hover:bg-raised/50'"
    @click="toggleRow($event)"
  >
    <div class="flex min-w-0 flex-1 basis-72 items-center gap-3">
      <input
        class="h-4 w-4 shrink-0 accent-blue-600"
        type="checkbox"
        :checked="selected"
        :aria-label="t('accounts.selectRow').replace('{name}', account.label)"
        @change="emit('toggle')"
      />
      <div class="min-w-0 flex-1">
        <div class="flex min-w-0 items-center gap-2">
          <span
            v-tooltip.overflow="account.label"
            class="min-w-0 truncate text-sm font-medium text-white"
            >{{ account.label }}</span
          >
          <span
            v-if="account.note"
            v-tooltip.overflow="account.note"
            class="max-w-[min(45%,13rem)] shrink-0 truncate rounded border border-line bg-raised px-1.5 text-xs text-gray-300"
            >{{ account.note }}</span
          >
        </div>
        <div
          class="flex min-w-0 items-center gap-1.5"
          :class="{ '@max-5xl:hidden': account.transition }"
        >
          <span v-tooltip.overflow="summary" class="min-w-0 truncate text-xs text-gray-500">{{
            summary
          }}</span>
          <span
            v-if="account.device_bound_session && account.state !== 'auth_required'"
            v-tooltip="t('accounts.deviceBoundHint')"
            class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
            @click="tapTooltip"
            >{{ t('accounts.deviceBoundShort') }}</span
          >
          <span
            v-else-if="account.login_expiring && account.state !== 'auth_required'"
            v-tooltip="t('accounts.loginExpiringHint')"
            class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
            @click="tapTooltip"
            >{{ t('accounts.loginExpiringShort') }}</span
          >
        </div>
        <span v-if="account.transition" class="block truncate text-xs text-gray-400 @5xl:hidden">{{
          operation
        }}</span>
        <template v-if="download">
          <span class="mt-1 flex flex-wrap gap-x-2 text-xs text-gray-400"
            >{{ t('accounts.downloadingBrowser') }}
            <span v-if="download.size" class="font-mono text-gray-500 tabular-nums"
              >{{ download.size
              }}<template v-if="download.percent !== null">
                · {{ download.percent }}%</template
              ></span
            ></span
          >
          <CamoufoxProgressBar
            class="mt-1.5"
            :label="t('accounts.downloadingBrowser')"
            :percent="download.percent"
            :size-text="download.size"
          />
        </template>
      </div>
    </div>
    <button
      v-if="account.models.length > 0"
      type="button"
      class="shrink-0 rounded text-left text-xs text-gray-500 underline decoration-gray-600 decoration-dotted underline-offset-4 transition hover:text-gray-200 md:w-20"
      @click="emit('models', $event)"
    >
      {{ t('accounts.models') }} {{ account.models.length }}
    </button>
    <span v-else class="shrink-0 text-xs text-gray-500 md:w-20">{{ t('accounts.models') }} —</span>
    <div
      class="flex shrink-0 flex-wrap items-center gap-x-2 gap-y-1 max-md:min-w-min max-md:flex-1 max-md:basis-0 md:w-36 @5xl:w-auto @5xl:min-w-36 @5xl:flex-nowrap @5xl:whitespace-nowrap"
    >
      <span class="grid min-w-0 grid-cols-[1fr] text-xs break-keep">
        <span
          class="invisible h-4.5 overflow-hidden border pr-5 pl-1.5 whitespace-pre-line [grid-area:1/1] max-md:hidden"
          aria-hidden="true"
          >{{ stateSizer }}</span
        >
        <span
          class="invisible h-4.5 max-w-72 overflow-hidden pr-4 pl-[18px] whitespace-normal [grid-area:1/1] @max-5xl:hidden"
          aria-hidden="true"
          >{{ transitionSizer }} · {{ elapsedSizer }}</span
        >
        <DropdownMenuRoot v-model:open="menuOpen" :modal="false">
          <DropdownMenuTrigger
            v-tooltip="account.transition ? operationText : undefined"
            class="flex items-center gap-1 justify-self-start rounded [grid-area:1/1] disabled:opacity-50"
            :class="
              account.transition
                ? 'w-0 min-w-full py-px text-gray-400 hover:text-gray-200'
                : ['border border-current pr-1 pl-1.5 hover:brightness-125', stateTone[state]]
            "
            :disabled="locked"
            :aria-label="
              t('accounts.stateMenu').replace(
                '{state}',
                account.transition ? operationText : t(stateKeys[state]),
              )
            "
            :aria-busy="toggling"
          >
            <template v-if="account.transition">
              <UiIcon name="spinner" :size="13" />
              <span class="truncate @max-5xl:hidden">{{ operationLabel }}</span>
              <span v-if="account.transition_since" class="grid shrink-0 tabular-nums">
                <span class="invisible [grid-area:1/1]" aria-hidden="true"
                  ><span class="@max-5xl:hidden">· </span>{{ elapsedSizer }}</span
                >
                <span class="[grid-area:1/1]"
                  ><span class="@max-5xl:hidden">· </span>{{ elapsed }}</span
                >
              </span>
            </template>
            <template v-else>{{ t(stateKeys[state]) }}</template>
            <UiIcon
              :name="toggling && !account.transition ? 'spinner' : 'chevronDown'"
              :size="12"
            />
          </DropdownMenuTrigger>
          <DropdownMenuPortal v-if="menuOpen">
            <DropdownMenuContent
              align="start"
              :side-offset="4"
              class="z-[60] min-w-32 rounded-lg border border-line bg-panel p-1 shadow-xl"
            >
              <DropdownMenuItem
                class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                :disabled="account.state === 'ready' || account.state === 'busy'"
                @select="emit('state', 'ready')"
              >
                <UiIcon name="success" :size="15" />
                {{ t('state.ready') }}
              </DropdownMenuItem>
              <DropdownMenuItem
                class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                :disabled="!account.enabled"
                @select="emit('state', 'disabled')"
              >
                <UiIcon name="disable" :size="15" />
                {{ t('state.disabled') }}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenuPortal>
        </DropdownMenuRoot>
      </span>
      <span class="grid text-xs">
        <span
          class="invisible h-4 overflow-hidden whitespace-pre-line [grid-area:1/1] @max-5xl:hidden"
          aria-hidden="true"
          >{{ reasonSizer }}</span
        >
        <button
          v-if="problem"
          type="button"
          class="[grid-area:1/1]"
          :class="reasonClass"
          @click="emit('reason', problem.reason)"
        >
          {{ t(problem.label) }}
        </button>
      </span>
    </div>
    <div
      class="ml-auto flex max-w-full flex-wrap items-center justify-end gap-1 whitespace-nowrap @5xl:flex-nowrap"
    >
      <button
        v-if="account.state === 'auth_required'"
        class="rounded bg-blue-600 px-3 py-1 text-xs text-white transition hover:bg-blue-500 disabled:opacity-50"
        type="button"
        :disabled="pending || relogging || refreshing || !account.enabled"
        :aria-busy="relogging"
        @click="emit('login')"
      >
        {{ t('common.relogin') }}
      </button>
      <button
        v-else-if="account.state === 'restricted' && account.verification_required"
        class="rounded bg-blue-600 px-3 py-1 text-xs text-white transition hover:bg-blue-500 disabled:opacity-50"
        type="button"
        :disabled="pending || verifying || refreshing || !account.enabled"
        :aria-busy="verifying"
        @click="emit('verify')"
      >
        {{ t('accounts.verify') }}
      </button>
      <button
        v-tooltip="t(queued ? 'accounts.queued' : 'accounts.refresh')"
        type="button"
        :class="[accountIconClass, 'hover:text-gray-200']"
        :disabled="
          refreshing ||
          queued ||
          relogging ||
          verifying ||
          !account.enabled ||
          account.transition !== undefined
        "
        :aria-label="t(queued ? 'accounts.queued' : 'accounts.refresh')"
        :aria-busy="refreshing"
        @click="emit('refresh')"
      >
        <UiIcon :name="refreshing ? 'spinner' : 'refresh'" :size="15" />
      </button>
      <button
        v-tooltip="t('common.edit')"
        type="button"
        :class="[accountIconClass, 'hover:text-gray-200']"
        :disabled="locked"
        :aria-label="t('common.edit')"
        @click="emit('edit', $event)"
      >
        <UiIcon name="edit" :size="15" />
      </button>
      <button
        v-tooltip="t('common.delete')"
        type="button"
        :class="[accountIconClass, 'hover:text-red-400']"
        :disabled="locked"
        :aria-label="t('common.delete')"
        @click="emit('delete')"
      >
        <UiIcon name="trash" :size="15" />
      </button>
    </div>
  </div>
</template>
