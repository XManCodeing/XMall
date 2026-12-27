import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAdminAuthStore } from '@/stores/auth'
import { recoveryBase, validRecoveryBotID, type RecoveryTask } from '@/api/telegramRecovery'
import { repairActions, repairEligible, telegramRecoveryRepairAPI, validRepairItem, type RecoveryRepairItem } from '@/api/telegramRecoveryRepair'
import { notifySuccess } from '@/utils/notify'

/** Scope every read, selection and write to the open detail and its reviewed version. */
export function useRecoveryRepairs(task: () => RecoveryTask | undefined, busy: () => boolean, refreshProgress: () => Promise<void>) {
  const auth = useAdminAuthStore(), { t } = useI18n()
  // Privileged recovery grants are stored as exact Casbin templates, not broad metadata wildcards.
  const granted = (method: string, action: string) => auth.isSuper || auth.permissions.includes(`${method}:${recoveryBase}/tasks/:id/${action}`)
  const visible = computed(() => {
    const current = task()
    return current?.kind === 'bot_replace' && ['awaiting_confirmation', 'fencing', 'recovering'].includes(current.state)
      && typeof current.id === 'string' && validRecoveryBotID(current.id)
      && typeof current.version === 'string' && validRecoveryBotID(current.version) && granted('GET', 'repair-items')
  })
  const items = ref<RecoveryRepairItem[]>([]), pending = ref<RecoveryRepairItem>()
  const loading = ref(false), saving = ref(false), loadError = ref(''), writeError = ref('')
  const form = reactive({ reason: '', evidence: '' })
  const reasonValid = computed(() => !!form.reason.trim() && new TextEncoder().encode(form.reason).length <= 512)
  const evidenceValid = computed(() => /^[A-Za-z0-9._:/-]{1,128}$/.test(form.evidence))
  const blocked = computed(() => busy() || loading.value || saving.value || !!loadError.value || !!writeError.value)
  let epoch = 0

  function canSubmit(item: RecoveryRepairItem) {
    const phase = task()?.state
    const phaseMatches = item.kind === 'drain' ? phase === 'fencing' : phase === 'recovering'
    return visible.value && phaseMatches && repairEligible(item) && granted('POST', repairActions[item.kind])
  }
  const valid = computed(() => !blocked.value && !!pending.value && items.value.includes(pending.value)
    && canSubmit(pending.value) && reasonValid.value && evidenceValid.value)

  function close() {
    if (saving.value) return
    pending.value = undefined; form.reason = ''; form.evidence = ''
  }
  function review(item: RecoveryRepairItem) {
    if (pending.value || blocked.value || !items.value.includes(item) || !canSubmit(item)) return
    pending.value = item
  }
  function clear() {
    epoch++; saving.value = false; loading.value = false; items.value = []; loadError.value = ''; writeError.value = ''; close()
  }
  async function load() {
    const current = task()
    if (!current || !visible.value || loading.value || saving.value || pending.value || writeError.value) return
    const request = ++epoch
    items.value = []; loading.value = true; loadError.value = ''
    try {
      const response = await telegramRecoveryRepairAPI.list(current.id)
      if (request !== epoch || !visible.value) return
      const rows: unknown = response.data?.data?.items
      if (!Array.isArray(rows) || !rows.every(validRepairItem)) { loadError.value = 'repair.loadFailed'; return }
      items.value = rows
    } catch (error) {
      if (request !== epoch) return
      loadError.value = (error as { response?: { status?: number } })?.response?.status === 403 ? 'forbidden' : 'repair.loadFailed'
    } finally { if (request === epoch) loading.value = false }
  }
  async function submit() {
    const current = task(), item = pending.value, request = epoch
    if (!current || !item || !valid.value) return
    saving.value = true
    try {
      const response = await telegramRecoveryRepairAPI.submit(current.id, item, {
        expected_version: current.version, request_key: crypto.randomUUID(), reason: form.reason.trim(), evidence_ref: form.evidence,
      })
      if (request !== epoch || !canSubmit(item)) return
      if (response.data?.status_code !== 0) { writeError.value = 'repair.uncertain'; return }
    } catch (error) {
      if (request !== epoch) return
      const status = (error as { response?: { status?: number } })?.response?.status
      writeError.value = status === 403 ? 'forbidden' : status === 409 ? 'repair.conflict'
        : status && status >= 400 && status < 500 ? 'repair.rejected' : 'repair.uncertain'
      return
    } finally { if (request === epoch) saving.value = false }
    // Invalidate all candidates before refreshing. Never replay a write or call resume here.
    clear()
    notifySuccess(t('telegramRecovery.repair.saved'))
    await refreshProgress()
  }
  // The parent clears detail synchronously on account or permission changes.
  watch(() => [task()?.id, task()?.version, task()?.kind, task()?.state], () => {
    clear()
    if (visible.value) void load()
  }, { immediate: true, flush: 'sync' })
  onBeforeUnmount(clear)
  return { visible, items, pending, loading, saving, loadError, writeError, form, reasonValid, evidenceValid, blocked, valid,
    canSubmit, review, close, load, submit, refreshProgress }
}
