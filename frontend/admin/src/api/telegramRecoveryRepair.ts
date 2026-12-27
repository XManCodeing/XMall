import { api } from './client'
import { recoveryBase, validRecoveryBotID } from './telegramRecovery'

export const repairActions = {
  drain: 'drain-attestations',
  support: 'archive-support',
  panel: 'waive-panel',
} as const

export interface RecoveryRepairItem {
  kind: keyof typeof repairActions
  id: string
  bot_id: string
  snapshot_ref: string
  blocker: string
  detail: string
}
interface RepairAudit {
  expected_version: string
  request_key: string
  reason: string
  evidence_ref: string
}

/** Never coerce rounded numbers to IDs or treat an omitted blocker as a grant. */
export function validRepairItem(value: unknown): value is RecoveryRepairItem {
  const item = value as RecoveryRepairItem | null
  return !!item && typeof item.kind === 'string' && Object.prototype.hasOwnProperty.call(repairActions, item.kind)
    && typeof item.id === 'string' && typeof item.bot_id === 'string'
    && typeof item.blocker === 'string' && typeof item.snapshot_ref === 'string' && typeof item.detail === 'string'
}

export function repairTarget(item: RecoveryRepairItem) {
  return item.kind === 'drain' ? item.bot_id : item.id
}

/** Only the server can establish eligibility; no client-supplied classification or bulk intent. */
export function repairEligible(item: RecoveryRepairItem) {
  return validRepairItem(item) && item.blocker === '' && !!item.snapshot_ref.trim() && validRecoveryBotID(repairTarget(item))
}

export const telegramRecoveryRepairAPI = {
  list: (task: string) => api.get(`${recoveryBase}/tasks/${task}/repair-items`, { silent: true }),
  submit(task: string, item: RecoveryRepairItem, audit: RepairAudit) {
    if (!repairEligible(item)) throw new Error('Invalid recovery repair item')
    const target = item.kind === 'drain' ? { bot_id: item.bot_id }
      : item.kind === 'support' ? { session_id: item.id } : { delivery_id: item.id }
    return api.post(`${recoveryBase}/tasks/${task}/${repairActions[item.kind]}`, {
      ...target, expected_version: audit.expected_version, request_key: audit.request_key,
      snapshot_ref: item.snapshot_ref, reason: audit.reason, evidence_ref: audit.evidence_ref,
    })
  },
}
