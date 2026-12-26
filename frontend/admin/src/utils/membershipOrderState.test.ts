import { describe, expect, it } from 'vitest'
import { membershipOrderExpiry, membershipOrderFilters, membershipOrderStateKey, membershipStateSummary } from './membershipOrderState'
import type { MembershipOrderGroupState } from '@/api/telegramMembership'
import { membershipOrderStateMessages } from '@/i18n/membershipOrderState'
import { membershipDispositionMessages } from '@/i18n/membershipDisposition'
import { membershipRecoveryMessages } from '@/i18n/membershipRecovery'

describe('membership order summaries', () => {
  const group: MembershipOrderGroupState = {
    item_id: 1, target_id: 2, beneficiary_telegram_id: '42', rights: 'active', permanent: false,
    expires_at: '2027-03-01T00:00:00Z', member_removed: false, member_removal: 'none', invite_cleanup: 'not_required',
  }
  it('keeps single and absent states compact and counts each purchased target independently', () => {
    expect(membershipStateSummary('rights', [])).toMatchObject({ status: 'unconfirmed', suffix: '' })
    expect(membershipStateSummary('rights', [group])).toMatchObject({ status: 'active', suffix: '' })
    const groups = [group, { ...group, item_id: 2 }]
    expect(membershipStateSummary('rights', groups)).toMatchObject({ status: 'active', suffix: ' 2/2' })
    expect(membershipStateSummary('member_removal', groups)).toMatchObject({ status: 'none', suffix: '' })
    expect(membershipStateSummary('invite_cleanup', groups)).toMatchObject({ status: 'not_required', suffix: '' })
    for (const rights of ['expired', 'revoked']) {
      expect(membershipStateSummary('rights', groups.map(row => ({ ...row, rights })))).toMatchObject({ status: rights, suffix: ' 2/2' })
    }
  })
  it('normalizes unsupported evidence and prioritizes failures regardless of target order', () => {
    const groups = [
      { ...group, member_removal: 'removed', invite_cleanup: 'succeeded' },
      { ...group, target_id: 3, rights: 'future', member_removal: 'unknown', invite_cleanup: '' },
      { ...group, target_id: 4, rights: 'expired', member_removal: 'failed', invite_cleanup: 'failed' },
    ]
    for (const rows of [groups, [...groups].reverse()]) {
      expect(membershipStateSummary('rights', rows)).toMatchObject({ status: 'partial', label: 'membershipOrderState.active', suffix: ' 1/3' })
      expect(membershipStateSummary('member_removal', rows)).toMatchObject({ status: 'failed', suffix: ' 1/3' })
      expect(membershipStateSummary('invite_cleanup', rows)).toMatchObject({ status: 'failed', suffix: ' 1/3' })
    }
    expect(membershipStateSummary('invite_cleanup', groups.slice(0, 2))).toMatchObject({ status: 'unconfirmed', suffix: ' 1/2' })
  })
  it('uses the nearest active expiry or the last expired date, not an old date for an active permanent target', () => {
    const past = { ...group, rights: 'expired', expires_at: '2026-01-01T00:00:00Z' }
    const soon = { ...group, expires_at: '2027-01-01T08:00:00+08:00' }
    expect(membershipOrderExpiry([past, group, soon, { ...group, expires_at: 'invalid' }])?.toISOString()).toBe('2027-01-01T00:00:00.000Z')
    expect(membershipOrderExpiry([past, { ...group, permanent: true }])).toBeUndefined()
    expect(membershipOrderExpiry([past, { ...past, expires_at: '2025-05-01' }])?.toISOString()).toBe('2026-01-01T00:00:00.000Z')
  })
})

describe('membership evidence vocabulary', () => {
  it('exposes only supported aggregate filter enums, not raw operation states', () => {
    expect(membershipOrderFilters.rights).toEqual(['none', 'pending', 'active', 'expired', 'revoked', 'unconfirmed'])
    expect(membershipOrderFilters.member_removal).toEqual(['none', 'removed', 'present', 'failed', 'pending', 'not_required', 'mixed', 'unknown', 'unconfirmed'])
    expect(membershipOrderFilters.invite_cleanup).toEqual(['none', 'succeeded', 'failed', 'pending', 'not_required', 'mixed', 'unknown', 'unconfirmed'])
    expect(membershipOrderStateKey('member_removal', 'not_required')).toBe('membershipDisposition.memberNotRequired')
    expect(membershipDispositionMessages['zh-CN'].memberNotRequired).toBe('无需移出')
    expect(membershipOrderStateKey('invite_cleanup', 'not_required')).toBe('membershipOrderState.not_required')
  })
  it('labels successful invite cleanup as destroyed without changing generic completion', () => {
    expect(membershipOrderStateKey('invite_cleanup', 'succeeded')).toBe('membershipOrderState.inviteDestroyed')
    expect(membershipOrderStateMessages['zh-CN'].inviteDestroyed).toBe('已销毁')
    expect(membershipOrderStateMessages['zh-CN'].succeeded).toBe('已完成')
  })
  it('does not imply partial success when route outcomes merely differ', () => {
    expect(membershipOrderStateMessages['zh-CN'].mixed).toBe('结果不一致')
    expect(membershipOrderStateMessages['zh-TW'].mixed).toBe('結果不一致')
    expect(membershipOrderStateMessages['en-US'].mixed).toBe('Mixed outcomes')
  })
  it('distinguishes pending accrual, definite removal failure and insufficient evidence', () => {
    expect(membershipOrderStateKey('rights', 'pending')).toBe('membershipOrderState.rightsPending')
    expect(membershipOrderStateKey('member_removal', 'failed')).toBe('membershipOrderState.removalFailed')
    for (const dimension of Object.keys(membershipOrderFilters) as Array<keyof typeof membershipOrderFilters>) {
      expect(membershipOrderStateKey(dimension, 'none')).toBe('membershipOrderState.none')
      for (const value of [undefined, '', 'UNSUPPORTED']) expect(membershipOrderStateKey(dimension, value)).toBe('membershipOrderState.unconfirmed')
    }
  })
  it.each(['zh-CN', 'zh-TW', 'en-US'] as const)('supplies all evidence and task labels in %s', locale => {
    const messages = membershipOrderStateMessages[locale]
    for (const [dimension, values] of Object.entries(membershipOrderFilters)) {
      for (const value of values) {
        const [namespace, key] = membershipOrderStateKey(dimension as keyof typeof membershipOrderFilters, value).split('.')
        const labels = namespace === 'membershipDisposition' ? membershipDispositionMessages[locale] : messages
        expect((labels as Record<string, string>)[key!]).toBeTruthy()
      }
    }
    expect(Object.keys(messages).sort()).toEqual(Object.keys(membershipOrderStateMessages['zh-CN']).sort())
    expect(Object.keys(membershipRecoveryMessages[locale]).sort()).toEqual(Object.keys(membershipRecoveryMessages['zh-CN']).sort())
  })
})
