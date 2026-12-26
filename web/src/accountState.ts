import { elapsedText, serverTime } from '@/elapsed'
import { useI18n, type TranslationKey } from '@/i18n'
import type { Account, AccountState } from '@/types'

// DisplayAccountState 是账户列表与筛选使用的展示状态，区分需要验证与一般服务受限
export type DisplayAccountState = AccountState | 'verification_required'

export function displayState(account: Account): DisplayAccountState {
  return account.state === 'restricted' && account.verification_required
    ? 'verification_required'
    : account.state
}

export const stateKeys: Record<DisplayAccountState, TranslationKey> = {
  ready: 'state.ready',
  busy: 'state.busy',
  cooldown: 'state.cooldown',
  auth_required: 'state.auth_required',
  verification_required: 'state.verification_required',
  restricted: 'state.restricted',
  unavailable: 'state.unavailable',
  disabled: 'state.disabled',
}

const stepLabels: Record<NonNullable<Account['transition_step']>, TranslationKey> = {
  waiting: 'accounts.waiting',
  catalog: 'accounts.refreshCatalog',
  verifying: 'accounts.refreshVerifying',
}

// useTransitionText 返回账户后台操作的步骤与已用时间文字
export function useTransitionText() {
  const { t, locale } = useI18n()

  // transitionStep 格式化后台操作当前步骤
  // 停用收尾无 step 时显示在途请求数或“正在收尾”，有步骤序号时附带 index/total
  function transitionStep(account: Account): string {
    const step = account.transition_step
    const requests =
      account.active_requests > 0
        ? t('accounts.waitingRequests').replace('{count}', String(account.active_requests))
        : ''
    if (step === undefined)
      return account.transition === 'draining' ? requests || t('accounts.finishing') : ''
    const text = step === 'waiting' && requests ? requests : t(stepLabels[step])
    return account.transition_index && account.transition_total
      ? `${text} ${account.transition_index}/${account.transition_total}`
      : text
  }

  // transitionElapsed 返回后台操作到 now 的已用时间，now 为本机时钟的毫秒时刻
  function transitionElapsed(account: Account, now: number): string {
    return account.transition_since === undefined
      ? ''
      : elapsedText(serverTime(account.transition_since), now, locale.value)
  }

  return { transitionStep, transitionElapsed }
}
