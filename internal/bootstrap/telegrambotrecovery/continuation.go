package telegrambotrecovery

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	repair "github.com/XManCodeing/XMall/internal/bootstrap/telegramrepair"
	support "github.com/XManCodeing/XMall/internal/bootstrap/telegramsupportrecovery"
	groups "github.com/XManCodeing/XMall/internal/modules/telegram/groups/contract"
	gd "github.com/XManCodeing/XMall/internal/modules/telegram/groups/domain"
	groupapi "github.com/XManCodeing/XMall/internal/modules/telegram/groups/infrastructure/botapi"
	routes "github.com/XManCodeing/XMall/internal/modules/telegram/groups/infrastructure/gormstore"
	app "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/application/botreplacement"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	tasks "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/infrastructure/gormstore"
	runtimeapp "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/application"
	runtime "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	botapi "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/infrastructure/botapi"
	bots "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/infrastructure/gormstore"
	"github.com/XManCodeing/XMall/internal/platform/database/dblock"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Repairs authorizes each action independently. Writes leave the parent fenced for resume.
type Repairs struct {
	DB        *gorm.DB
	Manager   *runtimeapp.Manager
	Leases    runtime.Leaser
	Authorize func(context.Context, uint, string, string, bool) error
}

var _ c.RepairManagement = (*Repairs)(nil)

func (r *Repairs) authorize(ctx context.Context, taskID, actor uint, method, action string) error {
	if r == nil || r.DB == nil || actor == 0 || taskID == 0 || r.Authorize == nil {
		return c.ErrInvalid
	}
	return r.Authorize(ctx, actor, "/admin/telegram-bot/recovery/tasks/:id/"+action, method, true)
}

func (r *Repairs) RepairItems(ctx context.Context, taskID, actor uint) ([]c.RepairItem, error) {
	if err := r.authorize(ctx, taskID, actor, "GET", "repair-items"); err != nil {
		return nil, err
	}
	detail, err := tasks.New(r.DB).Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if detail.Task.Kind != d.BotReplace {
		return nil, c.ErrStale
	}
	switch detail.Task.State {
	case d.AwaitingConfirmation, d.Fencing:
		return repair.DrainGaps(ctx, r.DB, taskID)
	case d.Recovering:
		if detail.Task.ConfirmedAt == nil {
			return nil, c.ErrStale
		}
		items, err := support.SupportItems(ctx, r.DB, detail)
		if err != nil {
			return nil, err
		}
		panels, err := repair.PanelItems(r.DB.WithContext(ctx), detail, r.Manager)
		if err != nil {
			return nil, err
		}
		return append(items, panels...), nil
	default:
		return nil, c.ErrStale
	}
}

// Lock the current task before touching either Bot or a delivery/session. Both
// explicit waivers and automatic expiry require the same post-switch inventory.
func repairTask(ctx context.Context, tx *gorm.DB, id uint, version uint64) (*c.Detail, error) {
	query := tx.Model(&d.Task{}).Where("id = ? AND kind = ? AND state = ? AND confirmed_at IS NOT NULL", id, d.BotReplace, d.Recovering)
	if version != 0 {
		query = query.Where("version = ?", version)
	}
	if err := dblock.Row(query, "version", c.ErrStale); err != nil {
		return nil, err
	}
	if version == 0 {
		var task d.Task
		if err := tx.Select("version").First(&task, id).Error; err != nil {
			return nil, err
		}
		version = task.Version
	}
	detail, err := ownedTask(ctx, tx, id, version)
	if err != nil {
		return nil, err
	}
	if detail.Task.State != d.Recovering || detail.Task.ConfirmedAt == nil {
		return nil, c.ErrStale
	}
	if err := checkModules(tx, detail.Snapshot, true); err != nil {
		return nil, err
	}
	return detail, nil
}

// Authorization stays outside SQL because the permission store uses the process pool.
func (r *Repairs) Repair(ctx context.Context, taskID, actor uint, action string, input c.RepairInput) error {
	if !repair.Valid(input) {
		return c.ErrInvalid
	}
	var id uint
	var decision string
	switch action {
	case "drain-attestations":
		if input.BotID == 0 || input.SessionID != 0 || input.DeliveryID != 0 {
			return c.ErrInvalid
		}
	case "archive-support":
		if input.SessionID == 0 || input.DeliveryID != 0 || input.BotID != 0 {
			return c.ErrInvalid
		}
		id, decision = input.SessionID, "archive_support"
	case "waive-panel":
		if input.DeliveryID == 0 || input.SessionID != 0 || input.BotID != 0 {
			return c.ErrInvalid
		}
		id, decision = input.DeliveryID, "waive_panel"
	default:
		return c.ErrInvalid
	}
	if err := r.authorize(ctx, taskID, actor, "POST", action); err != nil {
		return err
	}
	if action == "drain-attestations" {
		return repair.AttestDrain(ctx, r.DB, r.Leases, taskID, actor, input)
	}
	return r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := repairTask(ctx, tx, taskID, input.ExpectedVersion)
		if err != nil {
			return err
		}
		if done, err := repair.Replay(tx, detail, actor, decision, id, input); err != nil || done {
			return err
		}
		if decision == "archive_support" {
			return support.ArchiveSupport(ctx, tx, detail, actor, input)
		}
		return repair.WaivePanel(tx, detail, r.Manager, actor, input)
	})
}

func (r *Repairs) SupersedeExpired(ctx context.Context, request app.ModuleRequest) error {
	if err := r.authorize(ctx, request.TaskID, request.ActorID, "POST", "resume"); err != nil {
		return err
	}
	return r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := repairTask(ctx, tx, request.TaskID, 0)
		if err != nil {
			return err
		}
		// Both snapshots come from the stored task. Do not normalize only one
		// side: pre-channel group routes omit target_kind in both copies.
		if !reflect.DeepEqual(request.Snapshot, detail.Snapshot) {
			return c.ErrStale
		}
		if err := repair.QuarantineAbandoned(tx, detail); err != nil {
			return err
		}
		return repair.SupersedeExpired(tx, detail, r.Manager, request.ActorID)
	})
}

// ownedTask rechecks exact parent version and real drain proofs using the transaction handle.
// Scope cardinality and all source module versions are checked before each route mutation.
func ownedTask(ctx context.Context, tx *gorm.DB, id uint, version uint64) (*c.Detail, error) {
	detail, err := tasks.New(tx).Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Task.Kind != d.BotReplace || detail.Task.Version != version || (detail.Task.State != d.Switching && detail.Task.State != d.Recovering) {
		return nil, c.ErrStale
	}
	for _, fence := range repair.Fences(id, detail.Snapshot) {
		if err := bots.New(tx).RecoveryDrained(ctx, fence); err != nil {
			return nil, err
		}
	}
	for _, endpoint := range []d.Endpoint{detail.Snapshot.Old, detail.Snapshot.New} {
		instance, err := bots.New(tx).Get(ctx, endpoint.BotID)
		if err != nil {
			return nil, err
		}
		if endpoint.TelegramID <= 0 || instance.TelegramID != endpoint.TelegramID || instance.Mode != "internal" || (endpoint.BotID == detail.Snapshot.New.BotID && instance.Enabled) {
			return nil, c.ErrStale
		}
	}
	var slots []d.ScopeSlot
	if err := tx.Where("task_id = ?", id).Find(&slots).Error; err != nil {
		return nil, err
	}
	actual := make([]string, 0, len(slots))
	for _, slot := range slots {
		actual = append(actual, slot.Key)
	}
	expected := []string{}
	for prefix, values := range map[string][]string{"bot": detail.Snapshot.Scope.BotIDs, "target": detail.Snapshot.Scope.TargetIDs, "chat": detail.Snapshot.Scope.ChatIDs, "telegram": detail.Snapshot.Scope.TelegramIDs} {
		for _, value := range values {
			expected = append(expected, prefix+":"+value)
		}
	}
	sort.Strings(actual)
	sort.Strings(expected)
	if !reflect.DeepEqual(actual, expected) {
		return nil, c.ErrStale
	}
	var targets []gd.Target
	if err := tx.Select("id", "target_kind").Where("bot_instance_id IN ?", []uint{detail.Snapshot.Old.BotID, detail.Snapshot.New.BotID}).Order("id ASC").Limit(len(detail.Snapshot.BotRoutes) + 1).Find(&targets).Error; err != nil {
		return nil, err
	}
	if len(targets) != len(detail.Snapshot.BotRoutes) {
		return nil, c.ErrStale
	}
	for i, route := range detail.Snapshot.BotRoutes {
		if targets[i].ID != route.TargetID || cmp.Or(targets[i].TargetKind, "group") != cmp.Or(route.TargetKind, "group") {
			return nil, c.ErrStale
		}
	}
	if detail.Task.State == d.Switching {
		if err := checkModules(tx, detail.Snapshot, false); err != nil {
			return nil, err
		}
	}
	return detail, nil
}

// VerifyDestination keeps getMe even when no getChat/getChatMember calls are needed.
// Reuse the production probe's cipher and HTTP options, never expose the token to application.
func (backend *Backend) VerifyDestination(ctx context.Context, id uint, version uint64, probe groups.RecoveryProber) error {
	adapter, ok := probe.(*groupapi.Adapter)
	if !ok || adapter == nil || adapter.Cipher == nil {
		return app.ErrContinuationRequired
	}
	var encrypted string
	var expected int64
	check := func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if len(detail.Snapshot.BotRoutes) != 0 {
			return c.ErrStale
		}
		destination, err := bots.New(tx).Get(ctx, detail.Snapshot.New.BotID)
		if err != nil {
			return err
		}
		if expected != 0 && (destination.TelegramID != expected || destination.TokenCipher != encrypted) {
			return c.ErrStale
		}
		encrypted, expected = destination.TokenCipher, destination.TelegramID
		return nil
	}
	if err := backend.db.WithContext(ctx).Transaction(check); err != nil {
		return err
	}
	token, err := adapter.Cipher.Open(encrypted)
	if err != nil || token == "" {
		return groups.ErrCapability
	}
	identity, err := (botapi.Adapter{Options: adapter.Options}).Identity(ctx, token)
	if err != nil || identity.ID != expected {
		return groups.ErrCapability
	}
	return backend.db.WithContext(ctx).Transaction(check)
}

// checkModules compares exact source/destination configuration sets, not only enabled rows.
// moved=true validates retired source and copied target intent after the atomic move.
func checkModules(tx *gorm.DB, snapshot d.Snapshot, moved bool) error {
	var rows []gd.ModuleConfig
	if err := tx.Where("bot_instance_id IN ?", []uint{snapshot.Old.BotID, snapshot.New.BotID}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "partition"}}).
		Find(&rows).Error; err != nil {
		return err
	}
	source, destination := []d.BotModule{}, []d.BotModule{}
	for _, row := range rows {
		item := d.BotModule{Partition: row.Partition, Version: row.Version, TargetID: row.TargetID, Enabled: row.Enabled}
		if row.BotInstanceID == snapshot.Old.BotID {
			source = append(source, item)
		} else {
			destination = append(destination, item)
		}
	}
	expected := append([]d.BotModule{}, snapshot.BotModules...)
	if moved {
		retired := append([]d.BotModule{}, expected...)
		for index := range retired {
			retired[index].Version++
			retired[index].Enabled = false
			retired[index].TargetID = 0
		}
		for index := range expected {
			expected[index].Version = 1
		}
		if !reflect.DeepEqual(source, retired) || !reflect.DeepEqual(destination, expected) {
			return c.ErrStale
		}
	} else if !reflect.DeepEqual(source, expected) || len(destination) != 0 {
		return c.ErrStale
	}
	return nil
}

// SwitchTarget atomically freezes/replaces exactly one parent-owned route and records its step.
// The existing group recovery repository preserves history, resets old observations and CASes versions.
func (backend *Backend) SwitchTarget(ctx context.Context, id uint, version uint64, targetID uint) error {
	// Freeze, route replacement and the receipt must retry as one unit.
	return dblock.Transaction(ctx, backend.db, func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if detail.Task.State != d.Switching {
			return c.ErrStale
		}
		var route *d.BotRoute
		for index := range detail.Snapshot.BotRoutes {
			if detail.Snapshot.BotRoutes[index].TargetID == targetID {
				route = &detail.Snapshot.BotRoutes[index]
				break
			}
		}
		if route == nil {
			return c.ErrInvalid
		}
		input := groups.RecoveryInput{TaskID: id, TargetID: targetID, ExpectedVersion: route.Version, ExpectedRouteVersion: route.RouteVersion, OldBotID: detail.Snapshot.Old.BotID, NewBotID: detail.Snapshot.New.BotID, OldChatID: route.ChatID, NewChatID: route.DestinationChat()}
		store := routes.New(tx)
		if _, err := store.FreezeTarget(ctx, input); err != nil {
			return err
		}
		input.ExpectedVersion++
		if _, err := store.ReplaceRoute(ctx, input); err != nil {
			return err
		}
		return receipt(ctx, tasks.New(tx), id, fmt.Sprintf("bot.route.%d", targetID))
	})
}

// MoveModules atomically verifies every switched target, moves module intent and retires source config.
// It preserves old rows with incremented CAS, never copies session/message/media or contact data.
func (backend *Backend) MoveModules(ctx context.Context, id uint, version uint64) (*d.Task, error) {
	var result *d.Task
	err := backend.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if detail.Task.State != d.Switching {
			return c.ErrStale
		}
		for _, route := range detail.Snapshot.BotRoutes {
			target, err := routes.New(tx).Get(ctx, route.TargetID)
			if err != nil {
				return err
			}
			if target.RecoveryTaskID != id || target.BotInstanceID != detail.Snapshot.New.BotID || target.TelegramChatID != route.DestinationChat() || target.Version != route.Version+2 || target.RouteVersion != route.RouteVersion+1 {
				return c.ErrStale
			}
		}
		for _, module := range detail.Snapshot.BotModules {
			update := tx.Model(&gd.ModuleConfig{}).
				Where("bot_instance_id = ? AND version = ?", detail.Snapshot.Old.BotID, module.Version).
				Where(clause.Eq{Column: clause.Column{Name: "partition"}, Value: module.Partition}).
				Updates(map[string]any{"version": module.Version + 1, "enabled": false, "target_id": 0})
			if update.Error != nil {
				return update.Error
			}
			if update.RowsAffected != 1 {
				return c.ErrStale
			}
			row := gd.ModuleConfig{BotInstanceID: detail.Snapshot.New.BotID, Partition: module.Partition, Version: 1, Enabled: module.Enabled, TargetID: module.TargetID, UpdatedBy: detail.Task.ConfirmedActorID}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		store := tasks.New(tx)
		if err := receipt(ctx, store, id, "bot.modules_moved"); err != nil {
			return err
		}
		result, err = store.Transition(ctx, c.Transition{TaskID: id, ExpectedVersion: version, State: d.Recovering})
		return err
	})
	return result, err
}

// Observe saves real permission evidence with all fences still held; late old-route responses fail CAS.
func (backend *Backend) Observe(ctx context.Context, id uint, version uint64, input groups.RecoveryObservation) error {
	return backend.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if detail.Task.State != d.Recovering || input.TaskID != id || input.BotID != detail.Snapshot.New.BotID || input.TelegramID != detail.Snapshot.New.TelegramID {
			return c.ErrStale
		}
		if err := checkModules(tx, detail.Snapshot, true); err != nil {
			return err
		}
		if err := routes.New(tx).ObserveRecovery(ctx, input); err != nil {
			return err
		}
		return receipt(ctx, tasks.New(tx), id, fmt.Sprintf("bot.permissions.%d", input.TargetID))
	})
}

// RecordModuleProof records only positive, module-specific receipts; remaining/unknown never succeeds.
func (backend *Backend) RecordModuleProof(ctx context.Context, id uint, version uint64, proof app.ModuleProof) error {
	if (proof.Module != "membership" && proof.Module != "support") || strings.TrimSpace(proof.Receipt) == "" || len(proof.Receipt) > 128 || !proof.LocalComplete || proof.Remaining != 0 || proof.Unknown != 0 {
		return c.ErrInvalid
	}
	return backend.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if detail.Task.State != d.Recovering {
			return c.ErrStale
		}
		key := "bot.module." + proof.Module
		store := tasks.New(tx)
		step, err := store.EnsureStep(ctx, c.StepInput{TaskID: id, BusinessKey: key, Operation: key})
		if err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(proof.Receipt))
		code := hex.EncodeToString(digest[:])
		if step.State == d.StepSucceeded {
			if step.ResultCode != code {
				return c.ErrStale
			}
			return nil
		}
		step, err = store.ClaimStep(ctx, c.StepClaim{StepID: step.ID, ExpectedVersion: step.Version, Lease: time.Minute})
		if err != nil {
			return err
		}
		_, err = store.CompleteStep(ctx, c.StepCompletion{StepID: step.ID, ExpectedVersion: step.Version, LeaseToken: step.LeaseToken, Outcome: d.StepSucceeded, ResultCode: code})
		return err
	})
}

// Finalize requires complete module steps and fresh per-target permission proofs in one transaction.
// Only the destination fence is released, with Enabled still false; old Bot stays permanently fenced.
func (backend *Backend) Finalize(ctx context.Context, id uint, version uint64) (*d.Task, error) {
	var result *d.Task
	err := backend.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		detail, err := ownedTask(ctx, tx, id, version)
		if err != nil {
			return err
		}
		if detail.Task.State != d.Recovering {
			return c.ErrStale
		}
		if err := checkModules(tx, detail.Snapshot, true); err != nil {
			return err
		}
		store := tasks.New(tx)
		var previous string
		for _, module := range []string{"membership", "support"} {
			var proof d.Step
			key := "bot.module." + module
			if err := tx.Where("task_id = ? AND business_key = ? AND operation = ? AND state = ?", id, key, key, d.StepSucceeded).Take(&proof).Error; err != nil {
				return c.ErrStale
			}
			digest, err := hex.DecodeString(proof.ResultCode)
			if err != nil || len(digest) != sha256.Size || proof.ResultCode == previous {
				return c.ErrStale
			}
			previous = proof.ResultCode
		}
		for _, route := range detail.Snapshot.BotRoutes {
			target, err := routes.New(tx).Get(ctx, route.TargetID)
			if err != nil {
				return err
			}
			_, err = routes.New(tx).ReleaseRecovery(ctx, groups.RecoveryRelease{TaskID: id, TargetID: route.TargetID, ExpectedVersion: route.Version + 2, ExpectedRouteVersion: route.RouteVersion + 1, ExpectedObservationSeq: target.ObservationSeq, BotID: detail.Snapshot.New.BotID, ChatID: route.DestinationChat(), Generation: detail.Snapshot.ExpectedNew.Generation, BotTelegramID: detail.Snapshot.New.TelegramID})
			if err != nil {
				return err
			}
		}
		if err := bots.New(tx).ReleaseRecovery(ctx, repair.Fences(id, detail.Snapshot)[1]); err != nil {
			return err
		}
		if err := receipt(ctx, store, id, "bot.destination_released_disabled"); err != nil {
			return err
		}
		result, err = store.Transition(ctx, c.Transition{TaskID: id, ExpectedVersion: version, State: d.Completed})
		return err
	})
	return result, err
}
