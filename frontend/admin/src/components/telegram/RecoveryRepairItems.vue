<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import type { RecoveryTask } from '@/api/telegramRecovery'
import { repairEligible, repairTarget } from '@/api/telegramRecoveryRepair'
import type { useRecoveryRepairs } from '@/composables/useRecoveryRepairs'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Dialog, DialogScrollContent, DialogHeader, DialogTitle, DialogDescription, DialogFooter } from '@/components/ui/dialog'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'

const props = defineProps<{ task: RecoveryTask; model: ReturnType<typeof useRecoveryRepairs> }>()
const { t } = useI18n()
const { items, pending, loading, saving, loadError, writeError, form, reasonValid, evidenceValid, blocked, valid,
  canSubmit, review, close, load, submit, refreshProgress } = props.model
</script>

<template>
  <section class="space-y-3 border-t border-border pt-4">
    <div class="flex items-center justify-between gap-3">
      <h3 class="font-medium">{{ t('telegramRecovery.repair.title') }}</h3>
      <Button v-if="writeError" size="sm" variant="outline" class="focus-visible:ring-0 focus-visible:bg-muted" :disabled="!!pending" @click="refreshProgress">
        {{ t('telegramRecovery.refreshProgress') }}
      </Button>
      <Button v-else size="sm" variant="outline" class="focus-visible:ring-0 focus-visible:bg-muted" :disabled="loading || saving || !!pending" @click="load">
        {{ t('telegramRecovery.refresh') }}
      </Button>
    </div>
    <p class="text-sm text-muted-foreground">{{ t(task.state === 'awaiting_confirmation' ? 'telegramRecovery.repair.preflight' : 'telegramRecovery.repair.hint') }}</p>
    <p v-if="loading" role="status" class="text-sm text-muted-foreground">{{ t('telegramRecovery.loading') }}</p>
    <p v-else-if="loadError || writeError" role="alert" class="text-sm text-destructive">{{ t(`telegramRecovery.${loadError || writeError}`) }}</p>
    <p v-else-if="!items.length" class="text-sm text-muted-foreground">{{ t('telegramRecovery.repair.empty') }}</p>
    <div v-else class="rounded-xl border border-border bg-card overflow-x-auto">
      <Table>
        <TableHeader class="border-b border-border bg-muted/40 text-xs uppercase text-muted-foreground">
          <TableRow>
            <TableHead class="px-4 py-3">{{ t('telegramRecovery.repair.target') }}</TableHead>
            <TableHead class="px-4 py-3">{{ t('telegramRecovery.bot_id') }}</TableHead>
            <TableHead class="px-4 py-3">{{ t('telegramRecovery.repair.details') }}</TableHead>
            <TableHead class="px-4 py-3 text-right">{{ t('telegramRecovery.actions') }}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody class="divide-y divide-border">
          <TableRow v-for="row in items" :key="`${row.kind}:${row.bot_id}:${row.id}`" class="hover:bg-muted/30">
            <TableCell class="px-4 py-3">
              {{ t(`telegramRecovery.repair.${row.kind}`) }}
              <span v-if="row.kind !== 'drain'" class="block font-mono">{{ row.id }}</span>
            </TableCell>
            <TableCell class="px-4 py-3 font-mono">{{ row.bot_id || '—' }}</TableCell>
            <TableCell class="max-w-xs break-words px-4 py-3 text-muted-foreground">
              <template v-if="task.state === 'awaiting_confirmation' && row.kind === 'drain' && row.blocker === 'awaiting_confirmation'">{{ row.detail || '—' }}</template>
              <template v-else>{{ repairEligible(row) ? row.detail || '—' : t(`telegramRecovery.repair.blocked.${row.kind}`) }}</template>
            </TableCell>
            <TableCell class="px-4 py-3 text-right">
              <Button v-if="canSubmit(row)" size="sm" variant="outline" class="focus-visible:ring-0 focus-visible:bg-muted" :disabled="blocked || !!pending" @click="review(row)">
                {{ t(`telegramRecovery.repair.action.${row.kind}`) }}
              </Button>
              <span v-else class="text-sm text-muted-foreground">{{ repairEligible(row) ? t('telegramRecovery.repair.readOnly') : '—' }}</span>
            </TableCell>
          </TableRow>
        </TableBody>
      </Table>
    </div>

    <Dialog :open="!!pending" @update:open="open => { if (!open) close() }">
      <DialogScrollContent v-if="pending" class="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>{{ t(`telegramRecovery.repair.action.${pending.kind}`) }} · {{ repairTarget(pending) }}</DialogTitle>
          <DialogDescription>{{ t(`telegramRecovery.repair.confirm.${pending.kind}`) }}</DialogDescription>
        </DialogHeader>
        <div class="space-y-1 break-words text-sm">
          <p>{{ t('telegramRecovery.id') }}: {{ task.id }} · {{ t('telegramRecovery.version') }}: {{ task.version }}</p>
          <p v-if="pending.bot_id">{{ t('telegramRecovery.bot_id') }}: {{ pending.bot_id }}</p>
          <p v-if="pending.detail">{{ pending.detail }}</p>
        </div>
        <fieldset :disabled="blocked" class="space-y-4">
          <div class="space-y-2">
            <Label for="repair-reason">{{ t('telegramRecovery.repair.reason') }}</Label>
            <Input id="repair-reason" v-model="form.reason" class="focus-visible:ring-0 focus-visible:bg-muted" maxlength="512" autocomplete="off" required aria-describedby="repair-reason-hint" />
            <p id="repair-reason-hint" class="text-xs" :class="form.reason && !reasonValid ? 'text-destructive' : 'text-muted-foreground'">{{ t('telegramRecovery.reasonHint') }}</p>
          </div>
          <div class="space-y-2">
            <Label for="repair-evidence">{{ t('telegramRecovery.repair.evidence') }}</Label>
            <Input id="repair-evidence" v-model="form.evidence" class="focus-visible:ring-0 focus-visible:bg-muted" maxlength="128" autocomplete="off" required aria-describedby="repair-evidence-hint" />
            <p id="repair-evidence-hint" class="text-xs" :class="form.evidence && !evidenceValid ? 'text-destructive' : 'text-muted-foreground'">{{ t('telegramRecovery.repair.evidenceHint') }}</p>
          </div>
        </fieldset>
        <p v-if="writeError" role="alert" class="text-sm text-destructive">{{ t(`telegramRecovery.${writeError}`) }}</p>
        <DialogFooter>
          <Button variant="outline" class="focus-visible:ring-0 focus-visible:bg-muted" :disabled="saving" @click="close">{{ t('telegramRecovery.close') }}</Button>
          <Button v-if="writeError" class="focus-visible:ring-0 focus-visible:underline" @click="close(); refreshProgress()">{{ t('telegramRecovery.refreshProgress') }}</Button>
          <Button v-else class="focus-visible:ring-0 focus-visible:underline" :disabled="!valid" @click="submit">
            {{ t(saving ? 'telegramRecovery.loading' : `telegramRecovery.repair.action.${pending.kind}`) }}
          </Button>
        </DialogFooter>
      </DialogScrollContent>
    </Dialog>
  </section>
</template>
