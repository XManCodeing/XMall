package telegrambotrecovery

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	repair "github.com/XManCodeing/XMall/internal/bootstrap/telegramrepair"
	admin "github.com/XManCodeing/XMall/internal/modules/identity/admin/domain"
	groups "github.com/XManCodeing/XMall/internal/modules/telegram/groups/domain"
	member "github.com/XManCodeing/XMall/internal/modules/telegram/membership/contract"
	membership "github.com/XManCodeing/XMall/internal/modules/telegram/membership/infrastructure/gormstore/routerecovery"
	app "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/application/botreplacement"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	runtime "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	rd "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	bots "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/infrastructure/gormstore"
	"gorm.io/gorm"
)

// Every lease operation probes the only SQLite connection. Calling even Renew
// or Release inside SQL is a test failure, not a silently successful fake.
type drainLeases struct {
	t                                *testing.T
	db                               *gorm.DB
	keys, released                   []string
	failAcquire, failRenew, renewals int
	beforeSQL                        func()
}

type drainLease struct {
	*drainLeases
	key string
}

func (l *drainLeases) checkSQL(ctx context.Context) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := l.db.WithContext(ctx).Exec("SELECT 1").Error; err != nil {
		l.t.Fatal("lease inside transaction", err)
	}
}

func (l *drainLeases) Acquire(ctx context.Context, key string) (runtime.Lease, error) {
	l.checkSQL(ctx)
	l.keys = append(l.keys, key)
	if l.failAcquire == len(l.keys) {
		return nil, errors.New("held")
	}
	return &drainLease{l, key}, nil
}

func (l *drainLease) Renew(ctx context.Context) error {
	l.checkSQL(ctx)
	l.renewals++
	if l.renewals == l.failRenew {
		return errors.New("lost")
	}
	if l.renewals == 2 && l.beforeSQL != nil {
		l.beforeSQL()
	}
	return nil
}

func (l *drainLease) Release(ctx context.Context) error {
	l.checkSQL(ctx)
	l.released = append(l.released, l.key)
	return nil
}

func drainFixture(t *testing.T) (context.Context, *gorm.DB, *app.Service, *d.Task, c.RepairInput, *drainLeases) {
	t.Helper()
	db, service, _ := fixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.AutoMigrate(&rd.DrainAttestation{}, &admin.Admin{}))
	must(db.Create(&admin.Admin{ID: 9, Username: "reviewer"}).Error)
	// Use reverse Telegram order. Generation 1 crashed, 2/4/5 predate the
	// ledger, 3 and 6 have genuine joins, including a past config version.
	must(db.Model(&rd.Instance{}).Where("id = 1").Updates(map[string]any{"generation": 6, "telegram_id": 103}).Error)
	must(db.Model(&groups.Target{}).Where("id = 10").Update("enabled", true).Error)
	must(db.Create(&groups.Route{TargetID: 10, RouteVersion: 4, BotInstanceID: 1, TelegramChatID: -1001}).Error)
	at := time.Now().UTC()
	must(db.Create(&[]rd.GenerationExit{{BotID: 1, Generation: 3, Version: 2, JoinedAt: &at}, {BotID: 1, Generation: 6, Version: 3, JoinedAt: &at}}).Error)
	task, ctx := preview(t, service)
	before, err := repair.DrainGaps(ctx, db, task.ID)
	must(err)
	if len(before) != 1 || before[0].Detail != "1-2,4-5" || before[0].Blocker == "" {
		t.Fatal("preflight gaps", before)
	}
	task, err = service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, ExpectedVersion: task.Version, PreflightRef: task.PreflightRef})
	must(err)
	gaps, err := repair.DrainGaps(ctx, db, task.ID)
	must(err)
	if len(gaps) != 1 || gaps[0].Kind != "drain" || gaps[0].ID != 1 || gaps[0].BotID != 1 || gaps[0].Detail != "1-2,4-5" || gaps[0].Blocker != "" || len(gaps[0].SnapshotRef) != 64 || before[0].SnapshotRef == gaps[0].SnapshotRef {
		t.Fatal("fenced gaps", gaps)
	}
	input := c.RepairInput{BotID: 1, ExpectedVersion: task.Version, RequestKey: "stop:case:3", Reason: "workers stopped and in-flight requests checked", EvidenceRef: "case:3", SnapshotRef: gaps[0].SnapshotRef}
	return ctx, db, service, task, input, &drainLeases{t: t, db: db}
}

func TestAttestDrainResumeAndExactReplay(t *testing.T) {
	ctx, db, service, task, input, leases := drainFixture(t)
	var before, after []rd.GenerationExit
	if err := db.Order("generation").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Resume(ctx, task.ID, task.Version, 9); !errors.Is(err, runtime.ErrRecoveryBlocked) {
		t.Fatal("resumed without join or attestation", err)
	}
	for range 2 {
		if err := repair.AttestDrain(ctx, db, leases, task.ID, 9, input); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(leases.keys, []string{"xmall:telegram:bot:102", "xmall:telegram:bot:103"}) || !slices.Equal(leases.released, []string{leases.keys[1], leases.keys[0]}) || leases.renewals != 2 {
		t.Fatal("wrong lease owner/order or replay repeated work", leases)
	}
	var saved []rd.DrainAttestation
	if err := db.Find(&saved).Error; err != nil || len(saved) != 1 || saved[0].Generation != 6 || saved[0].ConfigVersion != 3 || saved[0].MissingRanges != "1-2,4-5" || saved[0].ActorID != 9 || saved[0].CreatedAt.IsZero() {
		t.Fatal("missing exact evidence", saved, err)
	}
	for _, change := range []func(*c.RepairInput){
		func(in *c.RepairInput) { in.Reason += "!" }, func(in *c.RepairInput) { in.EvidenceRef += "1" },
		func(in *c.RepairInput) { in.SnapshotRef = "wrong" }, func(in *c.RepairInput) { in.RequestKey += "-again" },
		func(in *c.RepairInput) { in.BotID = 2 }, func(in *c.RepairInput) { in.ExpectedVersion++ },
	} {
		changed := input
		change(&changed)
		if err := repair.AttestDrain(ctx, db, leases, task.ID, 9, changed); err == nil {
			t.Fatal("replay accepted changed request", changed)
		}
	}
	if err := repair.AttestDrain(ctx, db, leases, task.ID, 10, input); !errors.Is(err, c.ErrConflict) {
		t.Fatal("actor replay", err)
	}
	if gaps, err := repair.DrainGaps(ctx, db, task.ID); err != nil || len(gaps) != 0 {
		t.Fatal("still missing", gaps, err)
	}
	current, err := service.Store.Get(ctx, task.ID)
	if err != nil || current.Task.State != d.Fencing || current.Task.Version != task.Version {
		t.Fatal("attestation advanced task", err)
	}
	var locked int64
	if err := db.Model(&rd.Instance{}).Where("recovery_task_id = ?", task.ID).Count(&locked).Error; err != nil || locked != 2 {
		t.Fatal("fences released", err)
	}
	completed, err := service.Resume(ctx, task.ID, task.Version, 9)
	if err != nil || completed.State != d.Completed {
		t.Fatal("resume", completed, err)
	}
	if err := db.Order("generation").Find(&after).Error; err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("ledger modified", before, after, err)
	}
	var delivery rd.Delivery
	if err := db.First(&delivery).Error; err != nil || delivery.Status != "unknown" {
		t.Fatal("drain changed delivery", err)
	}
}

func TestAttestDrainRejectsMissingIntentAndLeaseLoss(t *testing.T) {
	ctx, db, _, task, input, leases := drainFixture(t)
	for _, change := range []func(*c.RepairInput){
		func(in *c.RepairInput) { in.Reason = "  " }, func(in *c.RepairInput) { in.EvidenceRef = "" },
		func(in *c.RepairInput) { in.SnapshotRef = "" }, func(in *c.RepairInput) { in.RequestKey = "" },
		func(in *c.RepairInput) { in.BotID = 0 }, func(in *c.RepairInput) { in.SessionID = 2 },
		func(in *c.RepairInput) { in.DeliveryID = 2 }, func(in *c.RepairInput) { in.ExpectedVersion = 0 },
	} {
		changed := input
		change(&changed)
		if err := repair.AttestDrain(ctx, db, leases, task.ID, 9, changed); !errors.Is(err, c.ErrInvalid) {
			t.Fatal("invalid request", err)
		}
	}
	if err := repair.AttestDrain(ctx, db, leases, task.ID, 0, input); !errors.Is(err, c.ErrInvalid) {
		t.Fatal("absent actor", err)
	}
	if err := repair.AttestDrain(ctx, db, nil, task.ID, 9, input); !errors.Is(err, runtime.ErrRecoveryBlocked) {
		t.Fatal("nil leaser", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return repair.AttestDrain(ctx, tx, leases, task.ID, 9, input) }); !errors.Is(err, c.ErrInvalid) || len(leases.keys) > 0 {
		t.Fatal("nested transaction", err)
	}
	if err := repair.AttestDrain(ctx, db, leases, task.ID, 77, input); !errors.Is(err, c.ErrInvalid) {
		t.Fatal("unknown admin", err)
	}
	for _, fail := range []struct{ acquire, renew, releases int }{{1, 0, 0}, {2, 0, 1}, {0, 1, 2}, {0, 2, 2}} {
		l := &drainLeases{t: t, db: db, failAcquire: fail.acquire, failRenew: fail.renew}
		if err := repair.AttestDrain(ctx, db, l, task.ID, 9, input); !errors.Is(err, runtime.ErrRecoveryBlocked) || len(l.released) != fail.releases {
			t.Fatal("lost lease", fail, l, err)
		}
	}
	var count int64
	if err := db.Model(&rd.DrainAttestation{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("unexpected proof", count, err)
	}
}

func TestAttestDrainRechecksUnderLocks(t *testing.T) {
	for name, update := range map[string]string{
		"source fence":               "UPDATE telegram_bot_instances SET recovery_version=4 WHERE id=1",
		"destination fence":          "UPDATE telegram_bot_instances SET recovery_task_id=0 WHERE id=2",
		"destination owner":          "UPDATE telegram_bot_instances SET recovery_generation=1 WHERE id=2",
		"config":                     "UPDATE telegram_bot_instances SET version=8 WHERE id=2",
		"generation":                 "UPDATE telegram_bot_instances SET generation=7 WHERE id=1",
		"identity":                   "UPDATE telegram_bot_instances SET telegram_id=104 WHERE id=2",
		"scope":                      "DELETE FROM telegram_recovery_scope_slots WHERE key='bot:2'",
		"task version":               "UPDATE telegram_recovery_tasks SET version=version+1",
		"task kind":                  "UPDATE telegram_recovery_tasks SET kind='identity_transfer'",
		"task state":                 "UPDATE telegram_recovery_tasks SET state='switching'",
		"unconfirmed":                "UPDATE telegram_recovery_tasks SET confirmed_at=NULL",
		"unowned confirmation":       "UPDATE telegram_recovery_tasks SET confirmed_actor_id=0",
		"preflight":                  "UPDATE telegram_recovery_tasks SET preflight_ref=''",
		"deleted operator":           "UPDATE admins SET deleted_at=CURRENT_TIMESTAMP WHERE id=9",
		"missing operator name":      "UPDATE admins SET username=' ' WHERE id=9",
		"unlocked task":              "CREATE TRIGGER ignore_lock BEFORE UPDATE ON telegram_recovery_tasks BEGIN SELECT RAISE(IGNORE); END",
		"late join":                  "UPDATE telegram_bot_generation_exits SET joined_at=CURRENT_TIMESTAMP WHERE generation=1",
		"same count different holes": "UPDATE telegram_bot_generation_exits SET joined_at=CASE WHEN generation=1 THEN CURRENT_TIMESTAMP ELSE NULL END WHERE generation IN (1,3)",
		"snapshot":                   "UPDATE telegram_recovery_tasks SET snapshot_json=snapshot_json || ' '",
		"failed audit":               "CREATE TRIGGER reject_proof BEFORE INSERT ON telegram_bot_drain_attestations BEGIN SELECT RAISE(IGNORE); END",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, db, _, task, input, leases := drainFixture(t)
			leases.beforeSQL = func() {
				if err := db.Exec(update).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := repair.AttestDrain(ctx, db, leases, task.ID, 9, input); err == nil || len(leases.released) != 2 {
				t.Fatal("missed locked drift", err)
			}
			var count int64
			if err := db.Model(&rd.DrainAttestation{}).Count(&count).Error; err != nil || count != 0 {
				t.Fatal("unexpected evidence", count, err)
			}
		})
	}
}

func TestAttestationRuntimeAndMembershipRejectDrift(t *testing.T) {
	ctx, db, service, task, input, leases := drainFixture(t)
	if err := repair.AttestDrain(ctx, db, leases, task.ID, 9, input); err != nil {
		t.Fatal(err)
	}
	service.Modules = moduleProofs{remaining: 1}
	next, err := service.Resume(ctx, task.ID, task.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || next.State != d.Recovering {
		t.Fatal("resume to module phase", next, err)
	}
	fence := runtime.RecoveryFence{TaskID: task.ID, BotID: 1, Version: 3, Generation: 6}
	in := member.BotRouteRecoveryRequest{TaskID: task.ID, TargetID: 10, OldBotID: 1, NewBotID: 2, OldChatID: -1001, NewChatID: -1001, OldRouteVersion: 4, NewRouteVersion: 5, OldVersion: 3, NewVersion: 7, OldGeneration: 6}
	route := member.AccessRoute{TargetID: 10, BotID: 2, ChatID: -1001, RouteVersion: 5}
	check := func(tx *gorm.DB, ok bool) {
		t.Helper()
		store, err := membership.New(tx)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.AuthorizeMembershipRecovery(ctx, in, route); (err == nil) != ok {
			t.Fatalf("membership allowed=%v: %v", ok, err)
		}
		if err := bots.New(tx).RecoveryDrained(ctx, fence); (err == nil) != ok {
			t.Fatalf("runtime allowed=%v: %v", ok, err)
		}
	}
	check(db, true)
	// A delayed real join overlaps the attestation and cannot mask another lost receipt.
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	check(db, true)
	for _, update := range []string{
		"DELETE FROM telegram_bot_generation_exits WHERE generation=3",
		"UPDATE telegram_bot_drain_attestations SET task_id=999",
		"UPDATE telegram_bot_drain_attestations SET bot_id=2",
		"UPDATE telegram_bot_drain_attestations SET config_version=2",
		"UPDATE telegram_bot_drain_attestations SET generation=5",
		"UPDATE telegram_bot_drain_attestations SET actor_id=0",
		"UPDATE telegram_bot_drain_attestations SET reason=' '",
		"UPDATE telegram_bot_drain_attestations SET evidence_ref=''",
		"UPDATE telegram_bot_drain_attestations SET missing_ranges='1-6'",
		"UPDATE telegram_bot_drain_attestations SET snapshot_ref='changed'",
		"UPDATE telegram_recovery_tasks SET kind='group_replace'",
		"UPDATE telegram_recovery_tasks SET state='completed'",
		"UPDATE telegram_recovery_tasks SET snapshot_json=snapshot_json || ' '",
		"UPDATE telegram_bot_instances SET recovery_generation=1 WHERE id=2",
	} {
		t.Run(update, func(t *testing.T) {
			rollback := errors.New("rollback test mutation")
			err := db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(update).Error; err != nil {
					return err
				}
				check(tx, false)
				return rollback
			})
			if err != rollback {
				t.Fatal(err)
			}
		})
	}
}
