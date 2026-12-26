import type { MembershipOrderGroupState, MembershipRightsState, MembershipMemberRemovalState, MembershipInviteCleanupState } from '@/api/telegramMembership'
import { parseBusinessDate } from '../../../shared/dateTime'

/** Filter values match the server's aggregate evidence, not raw operation states. */
export const membershipOrderFilters = {
  rights: ['none', 'pending', 'active', 'expired', 'revoked', 'unconfirmed'] satisfies MembershipRightsState[],
  member_removal: ['none', 'removed', 'present', 'failed', 'pending', 'not_required', 'mixed', 'unknown', 'unconfirmed'] satisfies MembershipMemberRemovalState[],
  invite_cleanup: ['none', 'succeeded', 'failed', 'pending', 'not_required', 'mixed', 'unknown', 'unconfirmed'] satisfies MembershipInviteCleanupState[],
}
export type MembershipOrderDimension = keyof typeof membershipOrderFilters
export const membershipDimensionLabels = { rights: 'rights', member_removal: 'memberRemoval', invite_cleanup: 'inviteCleanup' } as const

function knownState(dimension: MembershipOrderDimension, state?: string): string {
  const known: readonly string[] = membershipOrderFilters[dimension]
  return state && known.includes(state) ? state : 'unconfirmed'
}

/** Resolve dimension-specific wording without turning missing evidence into “none”.
 * @param dimension Backend evidence dimension. @param state Server-projected value.
 * @returns Translation key; unknown future states remain explicitly unconfirmed.
 */
export function membershipOrderStateKey(dimension: MembershipOrderDimension, state?: string): string {
  if (dimension === 'invite_cleanup' && state === 'succeeded') return 'membershipOrderState.inviteDestroyed'
  if (dimension === 'rights' && state === 'pending') return 'membershipOrderState.rightsPending'
  if (dimension === 'member_removal' && state === 'not_required') return 'membershipDisposition.memberNotRequired'
  if (dimension === 'member_removal' && state === 'failed') return 'membershipOrderState.removalFailed'
  return `membershipOrderState.${knownState(dimension, state)}`
}

// 权益按有效份数展示，移出与回收优先暴露失败、未确认等需要跟进的结果。
const summaryPriority = {
  rights: ['active', 'unconfirmed', 'pending', 'revoked', 'expired', 'none'],
  member_removal: ['failed', 'present', 'mixed', 'unknown', 'unconfirmed', 'pending', 'removed', 'not_required', 'none'],
  invite_cleanup: ['failed', 'mixed', 'unknown', 'unconfirmed', 'pending', 'succeeded', 'not_required', 'none'],
} satisfies { [D in MembershipOrderDimension]: (typeof membershipOrderFilters)[D][number][] }

/** 每个订单项的每个目标算一份；只汇总展示，不修改筛选、退款所使用的原始状态。 */
export function membershipStateSummary(dimension: MembershipOrderDimension, groups: MembershipOrderGroupState[]) {
  const counts = new Map<string, number>()
  for (const group of groups) {
    const state = knownState(dimension, group[dimension])
    counts.set(state, (counts.get(state) ?? 0) + 1)
  }
  const state = summaryPriority[dimension].find(value => counts.has(value)) ?? 'unconfirmed'
  const count = counts.get(state) ?? 0
  const total = groups.length
  const showCount = total > 1 && state !== 'none' && !(state === 'not_required' && count === total)
  return {
    dimension,
    label: membershipOrderStateKey(dimension, state),
    suffix: showCount ? ` ${count}/${total}` : '',
    status: state === 'active' && count < total ? 'partial' : state,
  }
}

/** 按服务端权益状态选取下一次到期时间；无有效期限时仅回显最近一次历史到期。 */
export function membershipOrderExpiry(groups: MembershipOrderGroupState[]) {
  let upcoming: Date | undefined
  let previous: Date | undefined
  for (const group of groups) {
    if (group.permanent || !group.expires_at || group.expires_at.startsWith('0001-')) continue
    const date = parseBusinessDate(group.expires_at)
    if (!date) continue
    if (group.rights === 'active' && (!upcoming || date < upcoming)) upcoming = date
    if (group.rights === 'expired' && (!previous || date > previous)) previous = date
  }
  return upcoming ?? (groups.some(group => group.rights === 'active') ? undefined : previous)
}
