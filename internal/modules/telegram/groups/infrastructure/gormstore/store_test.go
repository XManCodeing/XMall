package gormstore_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	a "github.com/XManCodeing/XMall/internal/modules/telegram/groups/application"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/groups/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/groups/domain"
	s "github.com/XManCodeing/XMall/internal/modules/telegram/groups/infrastructure/gormstore"
	r "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	"github.com/glebarez/sqlite"
	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

type probe struct {
	result c.ProbeResult
	check  func()
}

func (*probe) Instance(context.Context, uint) (c.Identity, error) {
	return c.Identity{TelegramID: 123, Running: true, Generation: 1}, nil
}
func (p *probe) Check(context.Context, uint, int64) c.ProbeResult {
	if p.check != nil {
		p.check()
	}
	return p.result
}
func setup(t *testing.T) (*a.Service, *s.Store, *gorm.DB, *probe) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{TranslateError: true})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { sql.Close() })
	if err = db.AutoMigrate(&d.Target{}, &d.Route{}, &d.Operation{}, &d.ModuleConfig{}); err != nil {
		t.Fatal(err)
	}
	store := s.New(db)
	p := &probe{result: c.ProbeResult{Observation: d.Observation{BotTelegramID: 123, Generation: 1, ChatType: "supergroup", Title: "Support", IsMember: true, IsForum: true, MemberStatus: "administrator", CanManageTopics: true, CanInviteUsers: true, CanRestrictMembers: true}}}
	return a.New(store, p), store, db, p
}
func create(t *testing.T, svc *a.Service) *c.Detail {
	t.Helper()
	v, e := svc.Save(context.Background(), 0, c.Input{Name: "support", Purpose: "support", BotInstanceID: 1, TelegramChatID: "-1001234567890123"})
	if e != nil {
		t.Fatal(e)
	}
	return v
}
func TestChannelVisibilityRecheck(t *testing.T) {
	svc, _, _, p := setup(t)
	ctx := context.Background()
	p.result.Observation.ChatType, p.result.Observation.ChannelVisibility = "channel", "private"
	v, err := svc.Save(ctx, 0, c.Input{Purpose: "membership", BotInstanceID: 1, TelegramChatID: "-1001234567890", Enabled: true})
	if err != nil || !v.Enabled || v.TargetKind != "channel" || v.Observation.ChannelVisibility != "private" {
		t.Fatal(v, err)
	}
	now := time.Now().UTC()
	svc.Now = func() time.Time { return now }
	for _, visibility := range []string{"private", "public", "unknown", "private"} {
		now = now.Add(3 * time.Minute)
		p.result.Observation.ChannelVisibility = visibility
		p.result.ErrorClass = ""
		if visibility == "unknown" {
			p.result.ErrorClass, p.result.Observation.ChannelVisibility = "network", ""
		}
		checked, err := svc.Check(ctx, v.ID, v.RouteVersion, 0, "periodic")
		if err != nil || !checked.Enabled || checked.TargetKind != "channel" || checked.Observation.ChannelVisibility != visibility {
			t.Fatal(checked, err)
		}
		if _, err := svc.MembershipRoute(ctx, v.ID); (err == nil) != (visibility == "private") {
			t.Fatalf("route for %q: %v", visibility, err)
		}
	}
}

func TestChecksSingleConnectionAndCapabilities(t *testing.T) {
	svc, _, db, p := setup(t)
	v := create(t, svc)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p.check = func() {
		var count int64
		if err := db.WithContext(ctx).Model(&d.Target{}).Count(&count).Error; err != nil {
			t.Fatal("HTTP invoked with connection held", err)
		}
	}
	v, err := svc.Check(ctx, v.ID, 1, 7, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if !v.Fresh || v.Observation.State != "ready" || v.Observation.Sequence != 1 {
		t.Fatalf("observation not persisted: %+v", v)
	}
	if len(v.Operations) != 1 || v.Operations[0].ActorAdminID != 7 {
		t.Fatal(v.Operations)
	}
	enabled, err := svc.Save(ctx, v.ID, c.Input{Name: v.Name, Purpose: v.Purpose, BotInstanceID: 1, TelegramChatID: "-1001234567890123", Enabled: true, ExpectedVersion: 1, ExpectedRouteVersion: 1})
	if err != nil || !enabled.Enabled {
		t.Fatalf("enable %v %+v", err, enabled)
	}
	if _, err = svc.SaveModule(ctx, 1, 7, c.ModuleInput{Partition: "support", TargetID: v.ID, Enabled: true}); err != nil {
		t.Fatal("enable module", err)
	}
	_, err = svc.Check(ctx, v.ID, 1, 7, "manual")
	if !errors.Is(err, c.ErrBusy) {
		t.Fatal(err)
	}
	svc.Now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	if svc.View(v.Target).Fresh {
		t.Fatal("stale still fresh")
	}
}

// TestAnonymousAdminObservationAndRecovery checks durable diagnostics and explicit recheck recovery.
// Parameter t reports failures; the test returns no value.
func TestAnonymousAdminObservationAndRecovery(t *testing.T) {
	svc, _, _, platform := setup(t)
	target := create(t, svc)
	ctx := context.Background()
	ready := platform.result
	platform.result.ErrorClass = "anonymous_admin"
	checked, err := svc.Check(ctx, target.ID, target.RouteVersion, 7, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if checked.Fresh || checked.Observation.State != "missing_permissions" || checked.Observation.ErrorClass != "anonymous_admin" || checked.Observation.LastFailureAt == nil || checked.Observation.LastSuccessAt != nil {
		t.Fatalf("anonymous administrator incorrectly ready: %+v", checked)
	}
	if len(checked.Operations) != 1 || checked.Operations[0].ErrorClass != "anonymous_admin" {
		t.Fatal("diagnostic missing from audit", checked.Operations)
	}
	input := c.Input{Name: target.Name, Purpose: target.Purpose, BotInstanceID: 1, TelegramChatID: "-1001234567890123", Enabled: true, ExpectedVersion: target.Version, ExpectedRouteVersion: target.RouteVersion}
	checked, err = svc.Save(ctx, target.ID, input)
	if err != nil || checked.Enabled || !checked.EnableRejected {
		t.Fatal("anonymous administrator could enable group", err)
	}
	// Membership events invalidate existing evidence but never trust the event operator as the bot.
	before := checked.Observation.Sequence
	for _, subject := range []int64{999, 123} {
		_, err := svc.Handle(ctx, 1, r.Update{Type: "my_chat_member", ChatID: target.TelegramChatID, Member: &r.MemberUpdate{Subject: r.UserReference{ID: subject}, Operator: r.UserReference{ID: 999}, New: r.ChatMember{Status: "administrator", IsAnonymous: false}}})
		if err != nil {
			t.Fatal(err)
		}
		checked, err = svc.Detail(ctx, target.ID)
		if err != nil {
			t.Fatal(err)
		}
		if subject == 999 && checked.Observation.Sequence != before {
			t.Fatal("another member invalidated the bot observation")
		}
		if subject == 123 && (checked.Fresh || checked.Observation.State != "unknown") {
			t.Fatal("event directly admitted group without fresh probe")
		}
	}
	platform.result = ready
	svc.Now = func() time.Time { return time.Now().UTC().Add(2 * time.Minute) }
	checked, err = svc.Check(ctx, target.ID, target.RouteVersion, 7, "manual")
	if err != nil || !checked.Fresh || checked.Observation.State != "ready" || checked.Observation.ErrorClass != "" {
		t.Fatal("non-anonymous recheck did not recover", checked, err)
	}
}

func TestSupportOnlyDuty(t *testing.T) {
	svc, _, db, _ := setup(t)
	ctx := context.Background()
	duty := func(want bool) {
		t.Helper()
		if only, err := svc.SupportOnly(ctx, 1); err != nil || only != want {
			t.Fatalf("support only=%v %v", only, err)
		}
	}
	duty(false)
	off := c.ModuleInput{Partition: c.ModuleShop}
	if _, err := svc.SaveModule(ctx, 1, 7, off); !errors.Is(err, c.ErrCapability) {
		t.Fatal("stopped selling without support", err)
	}
	if _, err := svc.SaveModule(ctx, 1, 7, c.ModuleInput{Partition: c.ModuleShop, TargetID: 1}); !errors.Is(err, c.ErrInvalid) {
		t.Fatal("shop accepted a group", err)
	}
	if err := db.Create(&d.ModuleConfig{BotInstanceID: 1, Partition: "support", Version: 1, Enabled: true, TargetID: 5}).Error; err != nil {
		t.Fatal(err)
	}
	member := d.Target{BotInstanceID: 1, Purpose: "membership", Enabled: true, TelegramChatID: -9, OccupancySlot: "chat:-9", Version: 1, RouteVersion: 1}
	if err := db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveModule(ctx, 1, 7, off); !errors.Is(err, c.ErrCapability) {
		t.Fatal("membership bot stopped selling", err)
	}
	if err := db.Model(&member).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	rows, err := svc.SaveModule(ctx, 1, 7, off)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Partition == c.ModuleShop && (row.ConfiguredEnabled || row.EffectiveEnabled || row.Version != 1) {
			t.Fatalf("%+v", row)
		}
	}
	duty(true)
	if only, err := svc.SupportOnly(ctx, 2); err != nil || only {
		t.Fatal("duty leaked to another bot", err)
	}
	if _, err := svc.SaveModule(ctx, 1, 7, c.ModuleInput{Partition: c.ModuleShop, Enabled: true, ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	duty(false)
}

func TestOccupancyCASAndModulePartitions(t *testing.T) {
	svc, _, _, _ := setup(t)
	v := create(t, svc)
	ctx := context.Background()
	for _, in := range []c.Input{{Name: "other", Purpose: "membership", BotInstanceID: 1, TelegramChatID: "-1001234567890123"}, {Name: "other", Purpose: "support", BotInstanceID: 2, TelegramChatID: "-1001234567890123"}} {
		if _, err := svc.Save(ctx, 0, in); !errors.Is(err, c.ErrConflict) {
			t.Fatal("occupied chat accepted", err)
		}
	}
	if _, err := svc.Save(ctx, v.ID, c.Input{Name: "x", Purpose: "support", BotInstanceID: 1, TelegramChatID: "-1001234567890123", ExpectedVersion: 99, ExpectedRouteVersion: 1}); !errors.Is(err, c.ErrConflict) {
		t.Fatal(err)
	}
	for _, partition := range []string{"support", "membership"} {
		if _, err := svc.SaveModule(ctx, 1, 7, c.ModuleInput{Partition: partition}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.SaveModule(ctx, 1, 7, c.ModuleInput{Partition: "support"}); !errors.Is(err, c.ErrConflict) {
		t.Fatal("partition CAS failed", err)
	}
	if _, err := svc.SaveModule(ctx, 2, 7, c.ModuleInput{Partition: "support"}); err != nil {
		t.Fatal("instance isolation", err)
	}
}

// Simulate a deadlock after each SQL write, when the preceding target changes
// and any generated ID must be rolled back. A retry must not reissue the probe.
func TestGroupCheckRetriesDatabaseOnly(t *testing.T) {
	for _, source := range []string{"periodic", "enable"} {
		t.Run(source, func(t *testing.T) {
			svc, _, db, platform := setup(t)
			var id uint
			if source == "periodic" {
				id = create(t, svc).ID
			}
			probes, inserts, finishes := 0, 0, 0
			platform.check = func() { probes++ }
			failOnce := func(count *int) func(*gorm.DB) {
				return func(tx *gorm.DB) {
					if tx.Statement.Table != (d.Operation{}).TableName() {
						return
					}
					*count++
					if *count == 1 {
						tx.AddError(&mysql.MySQLError{Number: 1213})
					}
				}
			}
			if err := db.Callback().Create().After("gorm:create").Register("test:check_insert", failOnce(&inserts)); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Update().After("gorm:update").Register("test:check_finish", failOnce(&finishes)); err != nil {
				t.Fatal(err)
			}
			var detail *c.Detail
			var err error
			if source == "periodic" {
				detail, err = svc.Check(t.Context(), id, 1, 0, source)
			} else {
				detail, err = svc.Save(t.Context(), 0, c.Input{Purpose: "support", BotInstanceID: 1, TelegramChatID: "-100123", Enabled: true})
			}
			if err != nil || probes != 1 || inserts != 2 || (source == "periodic" && finishes != 2) {
				t.Fatalf("probes=%d inserts=%d finishes=%d err=%v", probes, inserts, finishes, err)
			}
			if detail.Enabled != (source == "enable") || detail.ObservationSeq != 1 || detail.Observation.State != "ready" || len(detail.Routes) != 1 || len(detail.Operations) != 1 {
				t.Fatalf("unexpected state after rollback: %+v", detail)
			}
			if op := detail.Operations[0]; op.Sequence != 1 || op.State != "ready" || op.Source != source || op.FinishedAt == nil {
				t.Fatal(op)
			}
		})
	}
}

// The candidate read must not lock a shared index range, even for an empty set.
func TestGroupCheckOnlyWritesOperationsByID(t *testing.T) {
	svc, store, db, _ := setup(t)
	first := create(t, svc)
	other, err := svc.Save(t.Context(), 0, c.Input{Purpose: "support", BotInstanceID: 2, TelegramChatID: "-100222"})
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	if err := db.Callback().Query().After("gorm:query").Register("test:check_read", func(tx *gorm.DB) {
		if _, locked := tx.Statement.Clauses["FOR"]; locked && tx.Statement.Table == (d.Operation{}).TableName() {
			t.Errorf("locking candidate scan: %s", tx.Statement.SQL.String())
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().After("gorm:update").Register("test:check_write", func(tx *gorm.DB) {
		if tx.Statement.Table == (d.Operation{}).TableName() {
			writes++
			_, where, _ := strings.Cut(tx.Statement.SQL.String(), " WHERE ")
			if !strings.HasPrefix(strings.TrimLeft(where, "("), "id = ? AND ") {
				t.Errorf("operation range update: %s", tx.Statement.SQL.String())
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	begin := func(id uint, at time.Time) *d.Operation {
		t.Helper()
		_, op, err := store.BeginCheck(t.Context(), id, 1, "periodic", 0, at)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	old := begin(first.ID, now)
	begin(other.ID, now)
	if writes != 0 {
		t.Fatal("empty cleanup still issued an UPDATE")
	}
	current := begin(first.ID, now.Add(time.Minute))
	if writes != 1 || current.Sequence != old.Sequence+1 {
		t.Fatal("abandoned check was not retired exactly once")
	}
	if applied, err := store.FinishCheck(t.Context(), old, d.Observation{State: "ready"}, now); err != nil || applied {
		t.Fatal("late reply won", applied, err)
	}
	_, ops, err := store.History(t.Context(), first.ID)
	if err != nil || len(ops) != 2 || ops[0].State != "checking" || ops[1].State != "superseded" || ops[1].ErrorClass != "interrupted" {
		t.Fatal(ops, err)
	}
	_, ops, err = store.History(t.Context(), other.ID)
	if err != nil || len(ops) != 1 || ops[0].State != "checking" {
		t.Fatal("unrelated bot changed", ops, err)
	}
}

func TestGroupCheckConcurrentStarts(t *testing.T) {
	svc, store, _, _ := setup(t)
	v := create(t, svc)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	now := time.Now().UTC()
	start, results := make(chan struct{}), make(chan error, 2)
	for _, source := range []string{"manual", "periodic"} {
		go func() {
			<-start
			_, _, err := store.BeginCheck(ctx, v.ID, v.RouteVersion, source, 0, now)
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if !(a == nil && errors.Is(b, c.ErrBusy) || b == nil && errors.Is(a, c.ErrBusy)) {
		t.Fatalf("expected one owner and one busy result: %v, %v", a, b)
	}
	_, ops, err := store.History(ctx, v.ID)
	if err != nil || len(ops) != 1 || ops[0].State != "checking" || ops[0].Sequence != 1 {
		t.Fatal(ops, err)
	}
}

func TestOldRouteAndSequenceCannotWin(t *testing.T) {
	svc, store, _, _ := setup(t)
	v := create(t, svc)
	ctx := context.Background()
	now := time.Now().UTC()
	_, op, err := store.BeginCheck(ctx, v.ID, 1, "manual", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Invalidate(ctx, 1, v.TelegramChatID, now); err != nil {
		t.Fatal(err)
	}
	o := d.Observation{State: "ready", RouteVersion: 1, Sequence: op.Sequence, ObservedAt: &now}
	applied, err := store.FinishCheck(ctx, op, o, now)
	if err != nil || applied {
		t.Fatalf("old sequence applied=%v err=%v", applied, err)
	}
	v, err = svc.Save(ctx, v.ID, c.Input{Name: "new", Purpose: "support", BotInstanceID: 1, TelegramChatID: "-1002", ExpectedVersion: 1, ExpectedRouteVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	applied, err = store.FinishCheck(ctx, op, o, now)
	if err != nil || applied {
		t.Fatal("old route won", err)
	}
	if v.RouteVersion != 2 || len(v.Routes) != 2 || v.Routes[1].RetiredAt == nil {
		t.Fatal(v.Routes)
	}
}
func TestNetworkUnknownEventAndRecovery(t *testing.T) {
	svc, store, _, p := setup(t)
	v := create(t, svc)
	ctx := context.Background()
	p.result = c.ProbeResult{ErrorClass: "network"}
	v, err := svc.Check(ctx, v.ID, 1, 1, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if v.Observation.State != "unknown" || v.Fresh || v.Observation.LastFailureAt == nil {
		t.Fatal(v.Observation)
	}
	_, err = svc.Handle(ctx, 1, r.Update{Type: "my_chat_member", ChatID: v.TelegramChatID, Member: &r.MemberUpdate{Subject: r.UserReference{ID: 123}, Operator: r.UserReference{ID: 999}}})
	if err != nil {
		t.Fatal(err)
	}
	p.result = c.ProbeResult{Observation: d.Observation{ChatType: "supergroup", IsForum: false, MemberStatus: "administrator"}}
	svc.Now = func() time.Time { return time.Now().Add(time.Minute) }
	restarted := a.New(store, p)
	restarted.Now = svc.Now
	if err = restarted.Reconcile(ctx, 1); err != nil {
		t.Fatal(err)
	}
	v, _ = restarted.Detail(ctx, v.ID)
	if v.Observation.State != "missing_permissions" {
		t.Fatal(v.Observation)
	}
}
