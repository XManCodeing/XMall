package telegramrepair

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	tasks "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/infrastructure/gormstore"
	runtime "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	rd "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	"github.com/XManCodeing/XMall/internal/platform/database/dblock"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Fences returns both immutable runtime ownership tuples in source/destination order.
func Fences(id uint, s d.Snapshot) []runtime.RecoveryFence {
	return []runtime.RecoveryFence{
		{BotID: s.Old.BotID, TaskID: id, Version: s.ExpectedOld.Config, Generation: s.ExpectedOld.Generation},
		{BotID: s.New.BotID, TaskID: id, Version: s.ExpectedNew.Config, Generation: s.ExpectedNew.Generation},
	}
}

// DrainGaps exposes uncovered generations only. A preflight reference cannot be
// submitted after confirmation advances the task version.
func DrainGaps(ctx context.Context, db *gorm.DB, taskID uint) ([]c.RepairItem, error) {
	if db == nil || taskID == 0 {
		return nil, c.ErrInvalid
	}
	items := []c.RepairItem{}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := drainTask(ctx, tx, taskID, 0)
		if err != nil {
			return err
		}
		for _, fence := range Fences(taskID, detail.Snapshot) {
			item, err := drainItem(tx, detail, fence)
			if err != nil {
				return err
			}
			if item.Detail != "" {
				items = append(items, item)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func drainItem(tx *gorm.DB, detail *c.Detail, fence runtime.RecoveryFence) (c.RepairItem, error) {
	item := c.RepairItem{Kind: "drain", BotID: fence.BotID, ID: fence.BotID}
	var joined []uint64
	if err := tx.Model(&rd.GenerationExit{}).Where("bot_id = ? AND generation > 0 AND generation <= ? AND joined_at IS NOT NULL", fence.BotID, fence.Generation).Order("generation").Pluck("generation", &joined).Error; err != nil {
		return item, err
	}
	missing, err := runtime.UncoveredDrain(fence, joined, func(row any) error { return tx.Find(row).Error })
	if err != nil || missing == "" {
		return item, err
	}
	item.Detail = missing
	item.SnapshotRef = runtime.DrainSnapshotRef(fence, detail.Task.Version, detail.Task.PreflightRef, detail.Task.SnapshotJSON, missing)
	if detail.Task.State == d.AwaitingConfirmation {
		item.Blocker = "awaiting_confirmation"
	}
	return item, nil
}

// Lock the parent before the instances. A no-op UPDATE on MySQL returns zero
// affected rows even for a matching task, so use a locking read there.
func drainTask(ctx context.Context, tx *gorm.DB, id uint, expected uint64) (*c.Detail, error) {
	if expected != 0 {
		query := tx.Model(&d.Task{}).Where("id = ? AND version = ? AND kind = ? AND state = ?", id, expected, d.BotReplace, d.Fencing)
		if tx.Dialector.Name() == "sqlite" {
			lock := query.UpdateColumn("version", gorm.Expr("version"))
			if lock.Error != nil {
				return nil, lock.Error
			}
			if lock.RowsAffected != 1 {
				return nil, c.ErrStale
			}
		} else if err := dblock.Row(query, "version", c.ErrStale); err != nil {
			return nil, err
		}
	}
	detail, err := tasks.New(tx).Get(ctx, id)
	if err != nil {
		return nil, err
	}
	task, s := &detail.Task, &detail.Snapshot
	preview := expected == 0 && task.State == d.AwaitingConfirmation && task.ConfirmedAt == nil
	if task.Kind != d.BotReplace || task.PreflightRef == "" || task.Version == 0 || (expected != 0 && task.Version != expected) ||
		(!preview && (task.State != d.Fencing || task.ConfirmedAt == nil || task.ConfirmedAt.IsZero() || task.ConfirmedActorID == 0 || task.ConfirmedVersion == 0 || task.Version != task.ConfirmedVersion+1)) ||
		s.Old.BotID == 0 || s.New.BotID == 0 || s.Old.BotID == s.New.BotID || s.Old.TelegramID <= 0 || s.New.TelegramID <= 0 || s.Old.TelegramID == s.New.TelegramID || s.ExpectedOld.Config == 0 || s.ExpectedNew.Config == 0 {
		return nil, c.ErrStale
	}
	var bots []rd.Instance
	query := tx.Select("id", "telegram_id", "mode", "version", "generation", "recovery_task_id", "recovery_version", "recovery_generation").Where("id IN ?", []uint{s.Old.BotID, s.New.BotID}).Order("id")
	if expected != 0 {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Find(&bots).Error; err != nil {
		return nil, err
	}
	if len(bots) != 2 {
		return nil, c.ErrStale
	}
	for _, bot := range bots {
		endpoint, version := s.Old, s.ExpectedOld
		if bot.ID == s.New.BotID {
			endpoint, version = s.New, s.ExpectedNew
		}
		if bot.Mode != "internal" || bot.TelegramID != endpoint.TelegramID || bot.Version != version.Config || bot.Generation != version.Generation {
			return nil, c.ErrStale
		}
		if preview {
			if bot.RecoveryTaskID != 0 {
				return nil, c.ErrScopeBusy
			}
		} else if bot.RecoveryTaskID != id || bot.RecoveryVersion != version.Config || bot.RecoveryGeneration != version.Generation {
			return nil, c.ErrStale
		}
	}
	if expected != 0 {
		keys := []string{fmt.Sprintf("bot:%d", s.Old.BotID), fmt.Sprintf("bot:%d", s.New.BotID), fmt.Sprintf("telegram:%d", s.Old.TelegramID), fmt.Sprintf("telegram:%d", s.New.TelegramID)}
		var slots []d.ScopeSlot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("task_id = ? AND telegram_recovery_scope_slots.key IN ?", id, keys).Find(&slots).Error; err != nil {
			return nil, err
		}
		if len(slots) != len(keys) {
			return nil, c.ErrStale
		}
	}
	return detail, nil
}

// AttestDrain must receive the root connection. The caller authorizes the action;
// this operation neither advances the task nor changes the supervisor ledger.
func AttestDrain(ctx context.Context, db *gorm.DB, leases runtime.Leaser, taskID, actor uint, input c.RepairInput) error {
	if db == nil || db.Statement == nil || actor == 0 || taskID == 0 || input.BotID == 0 || input.SessionID != 0 || input.DeliveryID != 0 || !Valid(input) {
		return c.ErrInvalid
	}
	if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx {
		return c.ErrInvalid
	}
	if leases == nil {
		return runtime.ErrRecoveryBlocked
	}
	detail, err := drainTask(ctx, db.WithContext(ctx), taskID, 0)
	if err != nil {
		return err
	}
	if detail.Task.State != d.Fencing || detail.Task.Version != input.ExpectedVersion || (detail.Snapshot.Old.BotID != input.BotID && detail.Snapshot.New.BotID != input.BotID) {
		return c.ErrStale
	}
	if done, err := drainReplay(db.WithContext(ctx), detail, actor, input); done || err != nil {
		return err
	}
	// The leaser has a 30s TTL. Bound acquisition, renewals and SQL together
	// well inside it; no Redis operation runs in a transaction.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ids := []int64{detail.Snapshot.Old.TelegramID, detail.Snapshot.New.TelegramID}
	slices.Sort(ids)
	var held []runtime.Lease
	for _, id := range ids {
		lease, err := leases.Acquire(ctx, runtime.BotLeaseKey(id))
		if err != nil || lease == nil {
			return runtime.ErrRecoveryBlocked
		}
		defer releaseDrainLease(lease)
		held = append(held, lease)
	}
	for _, lease := range held {
		if err := lease.Renew(ctx); err != nil {
			return runtime.ErrRecoveryBlocked
		}
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := drainTask(ctx, tx, taskID, input.ExpectedVersion)
		if err != nil {
			return err
		}
		if detail.Task.SnapshotJSON != locked.Task.SnapshotJSON || detail.Task.PreflightRef != locked.Task.PreflightRef {
			return c.ErrStale
		}
		if done, err := drainReplay(tx, locked, actor, input); done || err != nil {
			return err
		}
		var operator struct{ Username string }
		if err := tx.Table("admins").Clauses(clause.Locking{Strength: "SHARE"}).Select("username").Where("id = ? AND deleted_at IS NULL", actor).Find(&operator).Error; err != nil {
			return err
		}
		if strings.TrimSpace(operator.Username) == "" {
			return c.ErrInvalid
		}
		for _, fence := range Fences(taskID, locked.Snapshot) {
			if fence.BotID != input.BotID {
				continue
			}
			item, err := drainItem(tx, locked, fence)
			if err != nil {
				return err
			}
			if item.Detail == "" || item.SnapshotRef != input.SnapshotRef {
				return c.ErrStale
			}
			proof := rd.DrainAttestation{TaskID: taskID, BotID: fence.BotID, ConfigVersion: fence.Version, Generation: fence.Generation,
				MissingRanges: item.Detail, TaskVersion: input.ExpectedVersion, SnapshotRef: item.SnapshotRef, RequestKey: input.RequestKey,
				ActorID: actor, Reason: input.Reason, EvidenceRef: input.EvidenceRef, CreatedAt: time.Now().UTC()}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&proof).Error; err != nil {
				return err
			}
			ok, err := drainReplay(tx, locked, actor, input)
			if err != nil {
				return err
			}
			if !ok {
				return c.ErrConflict
			}
			return ctx.Err()
		}
		return c.ErrStale
	})
}

func releaseDrainLease(lease runtime.Lease) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = lease.Release(ctx)
}

// Replays compare the original gap snapshot, not the now-covered gaps.
func drainReplay(db *gorm.DB, detail *c.Detail, actor uint, input c.RepairInput) (bool, error) {
	var saved []rd.DrainAttestation
	if err := db.Where("request_key = ? OR (task_id = ? AND bot_id = ?)", input.RequestKey, detail.Task.ID, input.BotID).Limit(2).Find(&saved).Error; err != nil || len(saved) == 0 {
		return false, err
	}
	r := saved[0]
	if len(saved) != 1 || r.RequestKey != input.RequestKey || r.TaskID != detail.Task.ID || r.BotID != input.BotID || r.TaskVersion != input.ExpectedVersion || r.SnapshotRef != input.SnapshotRef ||
		r.ActorID != actor || r.Reason != input.Reason || r.EvidenceRef != input.EvidenceRef || r.CreatedAt.IsZero() || r.MissingRanges == "" {
		return false, c.ErrConflict
	}
	for _, fence := range Fences(r.TaskID, detail.Snapshot) {
		if fence.BotID == r.BotID && fence.Version == r.ConfigVersion && fence.Generation == r.Generation &&
			r.SnapshotRef == runtime.DrainSnapshotRef(fence, r.TaskVersion, detail.Task.PreflightRef, detail.Task.SnapshotJSON, r.MissingRanges) {
			return true, nil
		}
	}
	return false, c.ErrConflict
}
