<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import type { TelegramGroup } from '@/api/telegramGroups'
import { useTelegramGroupModules } from '@/composables/useTelegramGroupModules'
import { groupReady } from '@/composables/useTelegramGroups'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import { CircleHelp } from 'lucide-vue-next'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogFooter } from '@/components/ui/dialog'

const props = defineProps<{ group: TelegramGroup; now: number; revision: number; disabled?: boolean }>()
const emit = defineEmits<{ busy: [value: boolean]; saved: [] }>()
const { t } = useI18n()
const { rows, loading, error, busy, errors, conflicts, canRead, canWrite, select, save } = useTelegramGroupModules()
const binding = computed(() => rows.value.find(row => row.partition === 'support'))
const shop = computed(() => rows.value.find(row => row.partition === 'shop'))
const supportOnly = computed(() => !!shop.value && !shop.value.configured_enabled)
const dutyHint = computed(() => t(`telegramSupportSettings.${supportOnly.value ? 'supportOnlyOnHint' : 'supportOnlyOffHint'}`))
const dutyConfirmation = ref(false)
const dutyBlocked = computed(() => props.disabled || !!busy.value || loading.value || !canWrite.value || !shop.value || !!conflicts.value.shop)
const pendingActive = ref<boolean | null>(null)
const active = computed(() => pendingActive.value ?? (binding.value?.target_id === props.group.id && binding.value.configured_enabled))
const confirmation = ref(false)
const requestedEnabled = ref(false)
const confirmationAction = computed(() => !requestedEnabled.value ? 'receptionStop'
  : binding.value?.target_id && binding.value.target_id !== props.group.id ? 'receptionReplace' : 'receptionStart')
const confirmationMessage = computed(() => confirmationAction.value === 'receptionReplace' ? 'receptionConfirm' : `${confirmationAction.value}Confirm`)
const reason = computed(() => {
  if (!canRead.value || !canWrite.value) return t('telegramBot.groups.forbidden')
  if (error.value || errors.value.support) return error.value || errors.value.support
  if (loading.value) return t('telegramBot.instances.loading')
  if (!binding.value) return t('telegramBot.groups.failed')
  if (props.group.recovery_task_id) return t('telegramSupportSettings.receptionRecovery')
  // Stale capability evidence must not prevent stopping an existing binding.
  if (!active.value && !props.group.enabled) return t('telegramSupportSettings.receptionEnableGroup')
  if (!active.value && !groupReady(props.group, props.now)) return t('telegramSupportSettings.receptionCheckGroup')
  return ''
})
const blocked = computed(() => props.disabled || !!busy.value || !!reason.value || !!conflicts.value.support)
watch(busy, value => emit('busy', !!value), { flush: 'sync' })

/** Reload saved support intent for this row's Bot. @returns Completion promise. */
async function reload() {
  confirmation.value = false
  dutyConfirmation.value = false
  await select(String(props.group.bot_instance_id))
}
// A newer capability observation is not a different binding. Do not close the
// confirmation or reload every Bot's modules on each background list read.
watch([() => props.group.id, () => props.group.bot_instance_id, () => props.group.route_version,
  () => props.group.version, () => props.revision], () => { void reload() }, { immediate: true })

/** Persist only support intent, restoring the saved switch on failure.
 * @param enabled Desired reception state. @returns Completion promise.
 */
async function persist(enabled: boolean) {
  if (!confirmation.value || enabled !== requestedEnabled.value || blocked.value || !binding.value) return
  const row = binding.value
  const previous = { ...row }
  pendingActive.value = !!active.value
  row.target_id = props.group.id
  row.configured_enabled = enabled
  await save(row)
  if (binding.value?.version !== previous.version) {
    confirmation.value = false
    emit('saved')
  } else {
    Object.assign(row, previous)
  }
  pendingActive.value = null
}

/** Request confirmation before every reception change without changing saved intent.
 * @param enabled Requested switch state. @returns Nothing.
 */
function toggle(enabled: boolean) {
  if (blocked.value || !binding.value || enabled === !!active.value) return
  requestedEnabled.value = enabled
  confirmation.value = true
}

/** Flip whether this Bot sells, restoring the saved duty on failure. @returns Completion promise. */
async function persistDuty() {
  const row = shop.value
  if (!dutyConfirmation.value || dutyBlocked.value || !row) return
  const previous = { ...row }
  row.configured_enabled = !row.configured_enabled
  await save(row)
  if (shop.value?.version !== previous.version) {
    dutyConfirmation.value = false
    emit('saved')
  } else {
    Object.assign(row, previous)
  }
}
</script>

<template>
  <TooltipProvider>
    <div class="min-w-32 max-w-56 space-y-1.5">
      <div class="flex items-center gap-1.5 whitespace-nowrap text-xs">
        <label class="flex items-center gap-1.5">
          <Switch :model-value="!!active" :disabled="!!blocked" :aria-label="`${t('telegramSupportSettings.reception')} · ${group.name}`" :aria-busy="!!busy" @update:model-value="toggle" />
          {{ t('telegramSupportSettings.reception') }}
        </label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button type="button" class="text-muted-foreground hover:text-foreground" :aria-label="t('telegramSupportSettings.receptionHint')"><CircleHelp class="h-3.5 w-3.5" aria-hidden="true" /></button>
          </TooltipTrigger>
          <TooltipContent class="max-w-xs">{{ t('telegramSupportSettings.receptionHint') }}</TooltipContent>
        </Tooltip>
      </div>
      <div v-if="shop && (active || supportOnly)" class="flex items-center gap-1.5 whitespace-nowrap text-xs">
        <label class="flex items-center gap-1.5">
          <Switch :model-value="supportOnly" :disabled="dutyBlocked" :aria-label="`${t('telegramSupportSettings.supportOnly')} · ${group.name}`" @update:model-value="dutyConfirmation = true" />
          {{ t('telegramSupportSettings.supportOnly') }}
        </label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button type="button" class="text-muted-foreground hover:text-foreground" :aria-label="dutyHint"><CircleHelp class="h-3.5 w-3.5" aria-hidden="true" /></button>
          </TooltipTrigger>
          <TooltipContent class="max-w-xs">{{ dutyHint }}</TooltipContent>
        </Tooltip>
      </div>
      <p v-if="reason" :role="error || errors.support ? 'alert' : undefined" class="text-xs text-muted-foreground">{{ reason }}</p>
      <p v-else-if="active && !binding?.effective_enabled" class="text-xs text-muted-foreground">{{ t('telegramSupportSettings.receptionUnavailable') }}</p>
      <Button v-if="error || errors.support || (!loading && canRead && !binding)" size="sm" variant="ghost" :disabled="!!busy || disabled" @click="reload">{{ t('telegramBot.groups.reloadDraft') }}</Button>
    </div>
  </TooltipProvider>
  <Dialog :open="dutyConfirmation" @update:open="value => { if (!busy) dutyConfirmation = value }">
    <DialogContent>
      <DialogHeader><DialogTitle>{{ t(`telegramSupportSettings.${supportOnly ? 'supportOnlyStop' : 'supportOnlyStart'}`) }}</DialogTitle></DialogHeader>
      <DialogDescription>{{ t(`telegramSupportSettings.${supportOnly ? 'supportOnlyStopConfirm' : 'supportOnlyStartConfirm'}`) }}</DialogDescription>
      <p v-if="errors.shop" role="alert" class="text-sm text-destructive">{{ conflicts.shop ? errors.shop : t('telegramSupportSettings.supportOnlyFailed') }}</p>
      <DialogFooter>
        <Button variant="outline" :disabled="!!busy" @click="dutyConfirmation = false">{{ t('admin.common.cancel') }}</Button>
        <Button :disabled="dutyBlocked" @click="persistDuty">{{ t(`telegramSupportSettings.${supportOnly ? 'supportOnlyStop' : 'supportOnlyStart'}`) }}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
  <Dialog :open="confirmation" @update:open="value => { if (!busy) confirmation = value }">
    <DialogContent>
      <DialogHeader><DialogTitle>{{ t(`telegramSupportSettings.${confirmationAction}`) }}</DialogTitle></DialogHeader>
      <DialogDescription>{{ t(`telegramSupportSettings.${confirmationMessage}`, { name: group.name, id: binding?.target_id }) }}</DialogDescription>
      <p v-if="errors.support" role="alert" class="text-sm text-destructive">{{ errors.support }}</p>
      <DialogFooter>
        <Button variant="outline" :disabled="!!busy" @click="confirmation = false">{{ t('admin.common.cancel') }}</Button>
        <Button :disabled="!!blocked" @click="persist(requestedEnabled)">{{ t(`telegramSupportSettings.${confirmationAction}`) }}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>
