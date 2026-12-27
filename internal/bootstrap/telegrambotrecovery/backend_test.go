package telegrambotrecovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	membership "github.com/XManCodeing/XMall/internal/bootstrap/telegrammembershiprecovery"
	repair "github.com/XManCodeing/XMall/internal/bootstrap/telegramrepair"
	serviceSupport "github.com/XManCodeing/XMall/internal/bootstrap/telegramsupportrecovery"
	auditlog "github.com/XManCodeing/XMall/internal/modules/auditlog/domain"
	admin "github.com/XManCodeing/XMall/internal/modules/identity/admin/domain"
	broadcast "github.com/XManCodeing/XMall/internal/modules/telegram/broadcast/domain"
	gc "github.com/XManCodeing/XMall/internal/modules/telegram/groups/contract"
	groups "github.com/XManCodeing/XMall/internal/modules/telegram/groups/domain"
	groupapi "github.com/XManCodeing/XMall/internal/modules/telegram/groups/infrastructure/botapi"
	groupstore "github.com/XManCodeing/XMall/internal/modules/telegram/groups/infrastructure/gormstore"
	mc "github.com/XManCodeing/XMall/internal/modules/telegram/membership/contract"
	member "github.com/XManCodeing/XMall/internal/modules/telegram/membership/domain"
	membershipstore "github.com/XManCodeing/XMall/internal/modules/telegram/membership/infrastructure/gormstore/routerecovery"
	app "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/application/botreplacement"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	tasks "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/infrastructure/gormstore"
	runtimeapp "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/application"
	rc "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	rd "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	bots "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/infrastructure/gormstore"
	shop "github.com/XManCodeing/XMall/internal/modules/telegram/shop/application"
	shopcontract "github.com/XManCodeing/XMall/internal/modules/telegram/shop/contract"
	support "github.com/XManCodeing/XMall/internal/modules/telegram/support/domain"
	"github.com/XManCodeing/XMall/internal/platform/telegramapi"
	"github.com/glebarez/sqlite"
	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// proofDrainer uses the real durable fence store without network or fabricated exit evidence.
type proofDrainer struct{ store rc.RecoveryFenceStore }

func (drainer proofDrainer) BlockAndDrainRecovery(ctx context.Context, fence rc.RecoveryFence) error {
	if err := drainer.store.BlockRecovery(ctx, fence); err != nil {
		return err
	}
	return drainer.store.RecoveryDrained(ctx, fence)
}

// fixture creates a real file-backed SQLite database with exactly one connection.
// Returned authorization flag permits testing revocation on duplicate confirmation and resume.
func fixture(t *testing.T) (*gorm.DB, *app.Service, *bool) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "bot.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	models := append(tasks.Models(), &rd.Instance{}, &rd.GenerationExit{}, &rd.Contact{}, &rd.Session{}, &rd.Inbox{}, &rd.Delivery{},
		&groups.Target{}, &groups.Route{}, &groups.ModuleConfig{}, &groups.RecoveryFence{}, &groups.Operation{},
		&support.BotPolicy{}, &support.DisasterCheckpoint{}, &broadcast.Broadcast{}, &support.Session{}, &support.TopicOperation{}, &support.TopicMapping{}, &support.ReadyDispatch{}, &support.ReplyMapping{}, &support.ResolutionAudit{},
		&member.AccessInvite{}, &member.AccessJoin{}, &member.AccessOperation{}, &member.AccessMember{}, &member.Reminder{}, &member.IdentityMigration{})
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&rd.Instance{ID: 1, TelegramID: 101, Mode: "internal", Version: 3, Generation: 1, Enabled: true, State: "running"},
		&rd.Instance{ID: 2, TelegramID: 102, Mode: "internal", Version: 7, State: "stopped"},
		&rd.GenerationExit{BotID: 1, Generation: 1, Version: 3},
		&groups.Target{ID: 10, BotInstanceID: 1, TelegramChatID: -1001, OccupancySlot: "chat:-1001", Version: 2, RouteVersion: 4, Purpose: "membership"},
		&groups.Target{ID: 11, BotInstanceID: 1, TelegramChatID: -1002, OccupancySlot: "chat:-1002", Version: 1, RouteVersion: 1, Purpose: "support"},
		&groups.Route{TargetID: 10, BotInstanceID: 1, TelegramChatID: -999, RouteVersion: 3},
		&groups.ModuleConfig{BotInstanceID: 1, Partition: "support", Version: 1, TargetID: 11},
		&rd.Delivery{BotID: 1, Key: "uncertain", Status: "unknown", MessageID: 9007199254740993},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	allowed := true
	service := &app.Service{Store: tasks.New(db), Backend: New(db), Drain: proofDrainer{bots.New(db)}, Authorize: func(_ context.Context, actor uint, action string) error {
		if !allowed || actor != 9 || (action != "bot-preflight" && action != "confirm" && action != "resume") {
			return c.ErrInvalid
		}
		return nil
	}}
	service.Continuation, service.Probe, service.Modules = New(db), &recoveryProbe{db: db}, moduleProofs{}
	return db, service, &allowed
}

// preview creates a persisted inventory under a short deadline that catches single-connection deadlocks.
func preview(t *testing.T, service *app.Service) (*d.Task, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	task, err := service.Preview(ctx, 9, app.Input{SourceBotID: 1, DestinationBotID: 2, RequestKey: "bot-test", Reason: "isolated recovery drill"})
	if err != nil {
		t.Fatal(err)
	}
	return task, ctx
}

// Zero targets still require an authenticated destination, both actual modules and both drains.
type identityTransport struct {
	db    *gorm.DB
	calls int
	id    int64
}

func (transport *identityTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.calls++
	if !strings.HasSuffix(request.URL.Path, "/getMe") {
		return nil, errors.New("unexpected per-chat probe")
	}
	var count int64
	if err := transport.db.WithContext(request.Context()).Model(&d.Task{}).Count(&count).Error; err != nil {
		return nil, err
	}
	body := fmt.Sprintf(`{"ok":true,"result":{"id":%d,"is_bot":true,"username":"test"}}`, transport.id)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

type recoveryCipher struct{}

func (recoveryCipher) Open(s string) (string, error) { return s, nil }
func (recoveryCipher) Seal(s string) (string, error) { return s, nil }

type testForum struct{ rc.ForumTopicAPI }
type combinedModules []app.Modules

func (modules combinedModules) ContinueBot(ctx context.Context, in app.ModuleRequest) ([]app.ModuleProof, error) {
	var all []app.ModuleProof
	for _, module := range modules {
		proofs, err := module.ContinueBot(ctx, in)
		if err != nil {
			return nil, err
		}
		all = append(all, proofs...)
	}
	return all, nil
}

func TestZeroTargetsRequireIdentityDrainAndBothModules(t *testing.T) {
	db, service, _ := fixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, model := range []any{&groups.Target{}, &groups.Route{}} {
		must(db.Where("bot_instance_id = 1").Delete(model).Error)
	}
	if _, err := service.Backend.Snapshot(context.Background(), 1, 2); !errors.Is(err, c.ErrStale) {
		t.Fatal("dangling module accepted", err)
	}
	must(db.Model(&groups.ModuleConfig{}).Where("bot_instance_id = 1").Update("target_id", 0).Error)
	must(db.Model(&rd.Instance{}).Where("id = 2").Update("token_cipher", "synthetic").Error)
	must(db.AutoMigrate(append(membershipstore.Models(), &admin.Admin{}, &auditlog.AuthzAuditLog{}, &member.OrderItemSnapshot{}, &support.RestorationEntry{}, &support.RestorationCheckpoint{}, &support.RestorationDownstreamLiability{}, &support.Downstream{}, &support.BufferedMessage{}, &support.Challenge{}, &support.Album{}, &support.AlbumItem{}, &support.DownstreamAlbum{})...))
	must(db.Create(&admin.Admin{ID: 9, Username: "test", IsSuper: true}).Error)
	must(db.Create(&support.Session{BotID: 1, UserID: 99, ChatID: 99, State: "closed", Version: 4}).Error)
	store, err := membershipstore.New(db)
	must(err)
	members := &membership.Modules{Store: store, Recovery: &membershipstore.BotRecovery{Store: store}}
	supports := serviceSupport.New(db, recoveryCipher{}, testForum{}, service.Authorize)
	transport := &identityTransport{db: db, id: 999}
	service.Probe = &groupapi.Adapter{Store: bots.New(db), Cipher: recoveryCipher{}, Options: []telegramapi.Option{telegramapi.WithHTTPClient(&http.Client{Transport: transport})}}
	service.Modules = combinedModules{members, supports}
	task, ctx := preview(t, service)
	task, err = service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, ExpectedVersion: task.Version, PreflightRef: task.PreflightRef})
	must(err)
	if _, err = service.Resume(ctx, task.ID, task.Version, 9); !errors.Is(err, rc.ErrRecoveryBlocked) || transport.calls != 0 {
		t.Fatal("missing stop evidence accepted", err)
	}
	must(bots.New(db).RecordGenerationExit(ctx, 1, 3, 1))
	task, err = service.Resume(ctx, task.ID, task.Version, 9)
	if !errors.Is(err, gc.ErrCapability) || task.State != d.Switching || transport.calls != 1 {
		t.Fatal("unverified destination accepted", err)
	}
	transport.id = 102
	task, err = service.Resume(ctx, task.ID, task.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || task.State != d.Recovering {
		t.Fatal("unarchived session ignored", err)
	}
	repairs := &Repairs{DB: db, Authorize: func(_ context.Context, actor uint, path, method string, privileged bool) error {
		if actor != 9 || !privileged || !(method == "GET" && strings.HasSuffix(path, "/repair-items") || method == "POST" && strings.HasSuffix(path, "/archive-support")) {
			return c.ErrInvalid
		}
		return nil
	}}
	items, err := repairs.RepairItems(ctx, task.ID, 9)
	must(err)
	if len(items) != 1 || items[0].Kind != "support" || items[0].Blocker != "" {
		t.Fatal("expected archive candidate", items)
	}
	in := c.RepairInput{ExpectedVersion: task.Version, RequestKey: "case-9", Reason: "closed consultation", EvidenceRef: "case:9", SessionID: items[0].ID, SnapshotRef: items[0].SnapshotRef}
	must(repairs.Repair(ctx, task.ID, 9, "archive-support", in))
	must(repairs.Repair(ctx, task.ID, 9, "archive-support", in))
	var decisions int64
	must(db.Model(&auditlog.AuthzAuditLog{}).Where("action = ?", "archive_support").Count(&decisions).Error)
	if decisions != 1 {
		t.Fatal("non-idempotent archive decision", decisions)
	}
	for _, single := range []app.Modules{members, supports} {
		service.Modules = single
		if _, err := service.Resume(ctx, task.ID, task.Version, 9); !errors.Is(err, app.ErrContinuationRequired) {
			t.Fatal("single module proof released task", err)
		}
	}
	if _, err = New(db).Finalize(ctx, task.ID, task.Version); !errors.Is(err, c.ErrStale) {
		t.Fatal("finalized without both receipts", err)
	}
	service.Modules = combinedModules{members, supports}
	task, err = service.Resume(ctx, task.ID, task.Version, 9)
	must(err)
	if task.State != d.Completed || transport.calls != 5 {
		t.Fatal("missing identity checks", task.State, transport.calls)
	}
	var steps []d.Step
	must(db.Where("task_id = ? AND business_key LIKE ? AND state = ?", task.ID, "bot.module.%", d.StepSucceeded).Find(&steps).Error)
	if len(steps) != 2 || steps[0].ResultCode == "" || steps[1].ResultCode == "" || steps[0].ResultCode == steps[1].ResultCode {
		t.Fatal("missing independent proofs")
	}
	old, err := bots.New(db).Get(ctx, 1)
	must(err)
	dest, err := bots.New(db).Get(ctx, 2)
	must(err)
	if old.RecoveryTaskID != task.ID || dest.RecoveryTaskID != 0 || dest.Enabled || dest.State != "stopped" {
		t.Fatal("unsafe endpoint release")
	}
}

type emptyPlatform struct{ mc.RecoveryAccessPlatform }

func (p emptyPlatform) MembershipRecoveryPlatform(mc.BotRouteRecoveryRequest) mc.RecoveryAccessPlatform {
	return p
}

// Use a real encrypted shop envelope. PreparePanel changes the durable operation
// to send on first contact; the original encrypted operation remains edit.
func displayDelivery(t *testing.T, mgr *runtimeapp.Manager) rd.Delivery {
	t.Helper()
	message := rc.Message{TargetType: rc.TargetShopPrivate, ChatID: 88, OwnerUserID: 55, Purpose: "panel", Operation: "edit", PanelEpoch: "epoch", PanelRevision: 1, ParseMode: "HTML", Text: "No orders here yet."}
	payload, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := mgr.Seal(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	return rd.Delivery{BotID: 1, Key: "update:12:0", ChatID: 88, TelegramUserID: 88, UserID: 55, PayloadCipher: cipher, Status: "unknown", Attempts: 1, Operation: "send", Purpose: "panel", PanelEpoch: "epoch", PanelRevision: 1, MessageKind: "text"}
}

func TestDisplayPanelRejectsEncryptedBusinessAndClaims(t *testing.T) {
	db, _, _ := fixture(t)
	mgr := runtimeapp.NewManager(bots.New(db), nil, "synthetic-recovery")
	row := displayDelivery(t, mgr)
	row.ID = 99
	plain, err := mgr.Open(row.PayloadCipher)
	if err != nil || !mgr.DisplayPanel(&row, nil, shop.IsDisplayPanel) {
		t.Fatal("expected a known display-only panel", err)
	}
	for name, alter := range map[string]func(*rc.Message){
		"invitation": func(m *rc.Message) { m.InviteDelivery = &rc.InviteDeliveryRef{InviteID: 1, TargetID: 10} },
		"benefit":    func(m *rc.Message) { m.ReminderDelivery = &rc.ReminderDeliveryRef{} },
		"fulfillment": func(m *rc.Message) {
			m.BusinessRef = "fulfillment:1"
		},
		"attachment": func(m *rc.Message) { m.FileID = "document" },
		"unknown":    func(m *rc.Message) { m.Text = "custom message" },
	} {
		t.Run(name, func(t *testing.T) {
			var msg rc.Message
			if err := json.Unmarshal([]byte(plain), &msg); err != nil {
				t.Fatal(err)
			}
			alter(&msg)
			payload, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			unsafe := row
			unsafe.PayloadCipher, err = mgr.Seal(string(payload))
			if err != nil || mgr.DisplayPanel(&unsafe, nil, shop.IsDisplayPanel) {
				t.Fatal("business or unrecognized payload passed", err)
			}
		})
	}
	for _, alter := range []func(*rd.Delivery){
		func(d *rd.Delivery) { d.Claim = "worker" },
		func(d *rd.Delivery) { d.ReceiptClaim = "receipt" },
		func(d *rd.Delivery) { d.PayloadHeld = true },
		func(d *rd.Delivery) { d.PayloadCipher = "unreadable" },
	} {
		unsafe := row
		alter(&unsafe)
		if mgr.DisplayPanel(&unsafe, nil, shop.IsDisplayPanel) {
			t.Fatal("claimed, retained or unreadable delivery passed")
		}
	}
}

type shopIdentity struct{ shopcontract.Identity }

func (shopIdentity) Resolve(context.Context, shopcontract.Actor, bool) (uint, error) {
	return 55, nil
}

// Exercise the production shop renderer, encrypted session, claimed send and timeout.
func timeoutHome(t *testing.T, db *gorm.DB, mgr *runtimeapp.Manager) rd.Delivery {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, store := t.Context(), bots.New(db)
	service := shop.New(shop.Dependencies{Identity: shopIdentity{}, Store: store, Secret: "synthetic-recovery"})
	messages, err := service.Handle(ctx, 1, rc.Update{ID: 12, ChatID: 88, UserID: 88, Text: "/start", Private: true})
	must(err)
	if len(messages) != 1 || len(messages[0].Buttons) == 0 {
		t.Fatal("expected the shop home keyboard")
	}
	msg := messages[0]
	msg.TargetType = msg.TargetType.Normalize()
	payload, err := json.Marshal(msg)
	must(err)
	cipher, err := mgr.Seal(string(payload))
	must(err)
	must(store.Enqueue(ctx, &rd.Delivery{BotID: 1, Key: "update:12:0", ChatID: 88, TelegramUserID: 88, UserID: msg.OwnerUserID, PayloadCipher: cipher,
		Operation: msg.Operation, Purpose: msg.Purpose, PanelEpoch: msg.PanelEpoch, PanelRevision: msg.PanelRevision}))
	row, err := store.ClaimDelivery(ctx, 1, "test", time.Now().Add(time.Minute))
	must(err)
	if row == nil {
		t.Fatal("shop delivery was not claimed")
	}
	must(store.PreparePanel(ctx, row, &msg))
	if row.Operation != "send" {
		t.Fatal("initial panel was not sent")
	}
	must(store.FinishPanel(ctx, row, "unknown", rc.DeliveryResult{}, "timeout", time.Time{}))
	var after rd.Delivery
	must(db.Take(&after, row.ID).Error)
	return after
}

func TestOneWaiverRescansAllMembershipTargets(t *testing.T) {
	for _, count := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("targets-%d", count), func(t *testing.T) {
			db, service, _ := fixture(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.AutoMigrate(append(membershipstore.Models(), &rd.DrainAttestation{}, &admin.Admin{}, &auditlog.AuthzAuditLog{}, &member.OrderItemSnapshot{}, &member.InviteCleanupCycle{}, &member.InviteCleanupItem{}, &member.AccessResult{}, &member.LedgerSource{}, &member.LedgerProjection{}, &member.LedgerRevocation{}, &support.RestorationEntry{}, &support.RestorationCheckpoint{}, &support.RestorationDownstreamLiability{}, &support.Downstream{}, &support.BufferedMessage{}, &support.Challenge{}, &support.Album{}, &support.AlbumItem{}, &support.DownstreamAlbum{})...))
			must(db.Create(&admin.Admin{ID: 9, Username: "operator", IsSuper: true}).Error)
			must(db.Model(&groups.ModuleConfig{}).Where("bot_instance_id = 1").Update("target_id", 0).Error)
			if count == 0 {
				must(db.Where("bot_instance_id = 1").Delete(&groups.Target{}).Error)
				must(db.Where("bot_instance_id = 1").Delete(&groups.Route{}).Error)
				must(db.Model(&rd.Instance{}).Where("id = 2").Update("token_cipher", "synthetic").Error)
				service.Probe = &groupapi.Adapter{Store: bots.New(db), Cipher: recoveryCipher{}, Options: []telegramapi.Option{telegramapi.WithHTTPClient(&http.Client{Transport: &identityTransport{db: db, id: 102}})}}
			} else {
				must(db.Model(&groups.Target{}).Where("bot_instance_id = 1").Updates(map[string]any{"purpose": "membership", "enabled": true}).Error)
				must(db.Create(&groups.Route{TargetID: 10, BotInstanceID: 1, TelegramChatID: -1001, RouteVersion: 4}).Error)
				if count == 1 {
					must(db.Delete(&groups.Target{}, 11).Error)
				} else {
					must(db.Create(&groups.Route{TargetID: 11, BotInstanceID: 1, TelegramChatID: -1002, RouteVersion: 1}).Error)
				}
			}
			mgr := runtimeapp.NewManager(bots.New(db), nil, "synthetic-recovery")
			var panel rd.Delivery
			if count == 0 {
				panel = displayDelivery(t, mgr)
				must(db.Create(&panel).Error)
			} else {
				panel = timeoutHome(t, db, mgr)
				if count == 1 {
					// Normal cleanup clears an expired session's actions but not its unknown delivery.
					must(db.Model(&rd.Session{}).Where("bot_id = 1").UpdateColumn("expires_at", time.Now().UTC().Add(-time.Hour)).Error)
					must(bots.New(db).Cleanup(t.Context(), 1))
				}
			}
			store, err := membershipstore.New(db)
			must(err)
			store.WithPanelDecision(repair.PanelAccepted)
			members := &membership.Modules{Store: store, Recovery: &membershipstore.BotRecovery{Store: store, Cipher: recoveryCipher{}, Platforms: emptyPlatform{}}}
			service.Modules = combinedModules{members, serviceSupport.New(db, recoveryCipher{}, testForum{}, service.Authorize)}
			repairs := &Repairs{DB: db, Manager: mgr, Authorize: func(_ context.Context, actor uint, path, method string, exact bool) error {
				if !exact || actor == 0 || !(method == "GET" && strings.HasSuffix(path, "/repair-items") || method == "POST" && strings.HasSuffix(path, "/waive-panel")) {
					return c.ErrInvalid
				}
				return nil
			}}
			task, ctx := preview(t, service)
			task, err = service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
			must(err)
			must(bots.New(db).RecordGenerationExit(ctx, 1, 3, 1))
			task, err = service.Resume(ctx, task.ID, task.Version, 9)
			if !errors.Is(err, app.ErrContinuationRequired) || task.State != d.Recovering {
				t.Fatal("panel did not block recovery", err)
			}
			checkEvidence := func(state string) {
				t.Helper()
				var n int64
				must(db.Model(&membershipstore.Evidence{}).Where("task_id = ? AND kind = ? AND reference = ? AND state = ?", task.ID, "delivery", fmt.Sprint(panel.ID), state).Count(&n).Error)
				if int(n) != count {
					t.Fatalf("%s evidence for %d of %d targets", state, n, count)
				}
			}
			checkEvidence("unknown")
			items, err := repairs.RepairItems(ctx, task.ID, 9)
			must(err)
			if len(items) != 1 || items[0].ID != panel.ID || items[0].Blocker != "" {
				t.Fatal("expected one candidate", items)
			}
			in := c.RepairInput{ExpectedVersion: task.Version, DeliveryID: panel.ID, SnapshotRef: items[0].SnapshotRef, RequestKey: "op-1", Reason: "timeout", EvidenceRef: "case:1"}
			waive := func(actor uint) error { return repairs.Repair(ctx, task.ID, actor, "waive-panel", in) }
			if waive(0) == nil || waive(999) == nil {
				t.Fatal("missing operator accepted")
			}
			must(db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON authz_audit_logs BEGIN SELECT RAISE(ABORT,'test audit failure'); END`).Error)
			if waive(9) == nil {
				t.Fatal("failed audit accepted")
			}
			must(db.Exec(`DROP TRIGGER reject_audit`).Error)
			if _, err := service.Resume(ctx, task.ID, task.Version, 9); !errors.Is(err, app.ErrContinuationRequired) {
				t.Fatal("failed audit unblocked recovery", err)
			}
			must(waive(9))
			must(waive(9))
			var audits int64
			must(db.Model(&auditlog.AuthzAuditLog{}).Where("action = ?", "waive_panel").Count(&audits).Error)
			if audits != 1 {
				t.Fatal("expected one audit", audits)
			}
			in.Reason = "other"
			if !errors.Is(waive(9), c.ErrConflict) {
				t.Fatal("request key accepted for changed intent")
			}
			originalCipher := panel.PayloadCipher
			must(db.Model(&panel).UpdateColumn("payload_cipher", "unreadable").Error)
			if _, err := service.Resume(ctx, task.ID, task.Version, 9); !errors.Is(err, app.ErrContinuationRequired) {
				t.Fatal("decision accepted for changed payload", err)
			}
			must(db.Model(&rd.Delivery{}).Where("id = ?", panel.ID).UpdateColumn("payload_cipher", originalCipher).Error)
			task, err = service.Resume(ctx, task.ID, task.Version, 9)
			must(err)
			if task.State != d.Completed {
				t.Fatal("task not completed", task.State)
			}
			checkEvidence("resolved")
			var after rd.Delivery
			must(db.Take(&after, panel.ID).Error)
			if after.Status != "unknown" || after.Attempts != 1 || after.PayloadCipher != originalCipher || after.MessageID != 0 || after.Claim != "" {
				t.Fatal("original outcome changed")
			}
		})
	}
}

func TestExpiredUnsentPanelRequiresTransactionalAudit(t *testing.T) {
	db, service, _ := fixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.AutoMigrate(&admin.Admin{}, &auditlog.AuthzAuditLog{}))
	must(db.Create(&admin.Admin{ID: 9, Username: "operator"}).Error)
	mgr := runtimeapp.NewManager(bots.New(db), nil, "synthetic-recovery")
	panel := displayDelivery(t, mgr)
	panel.Operation, panel.Status, panel.Attempts = "edit", "pending", 0
	must(db.Create(&rd.Session{BotID: panel.BotID, TelegramUserID: panel.TelegramUserID, ChatID: panel.ChatID, Version: 1,
		PanelEpoch: panel.PanelEpoch, PanelRevision: panel.PanelRevision, ExpiresAt: time.Now().UTC().Add(-time.Hour)}).Error)
	must(db.Create(&panel).Error)
	attempted := panel
	attempted.ID, attempted.Key, attempted.Attempts = 0, "update:13:0", 1
	must(db.Create(&attempted).Error)
	service.Modules = moduleProofs{remaining: 1}
	task, ctx := preview(t, service)
	task, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
	must(err)
	must(bots.New(db).RecordGenerationExit(ctx, 1, 3, 1))
	task, err = service.Resume(ctx, task.ID, task.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || task.State != d.Recovering {
		t.Fatal("expected recoverable task", err)
	}
	detail, err := service.Store.Get(ctx, task.ID)
	must(err)
	repairs := &Repairs{DB: db, Manager: mgr, Authorize: func(_ context.Context, actor uint, path, method string, exact bool) error {
		if actor != 9 || !exact || method != "POST" || !strings.HasSuffix(path, "/resume") {
			return c.ErrInvalid
		}
		return nil
	}}
	request := app.ModuleRequest{TaskID: task.ID, ActorID: 9, Snapshot: detail.Snapshot}
	check := func(status string, count int64) {
		t.Helper()
		var actual, other rd.Delivery
		var n int64
		must(db.Take(&actual, panel.ID).Error)
		must(db.Take(&other, attempted.ID).Error)
		must(db.Model(&auditlog.AuthzAuditLog{}).Where("action = ?", "supersede_panel").Count(&n).Error)
		if actual.Status != status || other.Status != "pending" || n != count {
			t.Fatalf("statuses %s/%s audits %d", actual.Status, other.Status, n)
		}
	}
	// A failure after inserting the audit must roll back the audit as well.
	must(db.Exec(`CREATE TRIGGER reject_expiry BEFORE UPDATE OF status ON telegram_bot_deliveries BEGIN SELECT RAISE(ABORT,'test delivery failure'); END`).Error)
	if repairs.SupersedeExpired(ctx, request) == nil {
		t.Fatal("delivery update failure ignored")
	}
	check("pending", 0)
	must(db.Exec(`DROP TRIGGER reject_expiry`).Error)
	must(repairs.SupersedeExpired(ctx, request))
	must(repairs.SupersedeExpired(ctx, request))
	check("superseded", 1)
}

// A killed worker leaves leases behind and the fenced Bot never claims again.
func TestAbandonedPanelsBecomeReviewable(t *testing.T) {
	db, _, _ := fixture(t)
	past, future := time.Now().UTC().Add(-time.Minute), time.Now().UTC().Add(time.Hour)
	for i, row := range []rd.Delivery{
		{BotID: 1, Purpose: "panel", Status: "processing", Claim: "dead", ClaimedUntil: &past, Attempts: 1},
		{BotID: 2, Purpose: "panel", Status: "retry", Attempts: 1},
		{BotID: 1, Purpose: "panel", Status: "processing", Claim: "live", ClaimedUntil: &future, Attempts: 1},
		{BotID: 1, Purpose: "support_reply", Status: "processing", Claim: "dead", ClaimedUntil: &past, Attempts: 1},
		{BotID: 3, Purpose: "panel", Status: "retry", Attempts: 1},
		{BotID: 1, Purpose: "panel", Status: "pending"},
	} {
		row.ID, row.Key = uint(100+i), fmt.Sprintf("abandoned:%d", i)
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	detail := &c.Detail{Snapshot: d.Snapshot{Old: d.Endpoint{BotID: 1}, New: d.Endpoint{BotID: 2}}}
	if err := repair.QuarantineAbandoned(db, detail); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"unknown", "unknown", "processing", "processing", "retry", "pending"} {
		var row rd.Delivery
		if err := db.Take(&row, 100+i).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != want || (want == "unknown" && (row.Claim != "" || row.ClaimedUntil != nil)) {
			t.Fatalf("delivery %d: want %s got %s", i, want, row.Status)
		}
	}
}

func TestZeroTargetsPreserveHistoricalScope(t *testing.T) {
	db, service, _ := fixture(t)
	ctx := context.Background()
	if err := db.Where("bot_instance_id = 1").Delete(&groups.ModuleConfig{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&groups.Target{}).Where("bot_instance_id = 1").Update("bot_instance_id", 3).Error; err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.Backend.Snapshot(ctx, 1, 2)
	if err != nil || len(snapshot.BotRoutes) != 0 || len(snapshot.BotHistory) != 1 || snapshot.BotHistory[0].RouteVersion != 3 || len(snapshot.Scope.TargetIDs) != 1 || snapshot.Scope.TargetIDs[0] != "10" || len(snapshot.Scope.ChatIDs) != 1 || snapshot.Scope.ChatIDs[0] != "-999" {
		t.Fatal("historical scope lost", err)
	}
	if err := db.Delete(&groups.Target{}, 10).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Backend.Snapshot(ctx, 1, 2); !errors.Is(err, c.ErrConflict) {
		t.Fatal("orphan route accepted", err)
	}
}

func TestInventoryTargetLimit(t *testing.T) {
	db, service, _ := fixture(t)
	for id := uint(12); id <= 110; id++ {
		if err := db.Create(&groups.Target{ID: id, BotInstanceID: 1, TelegramChatID: -int64(id), OccupancySlot: fmt.Sprintf("chat:-%d", id), Version: 1, RouteVersion: 1, Purpose: "membership"}).Error; err != nil {
			t.Fatal(err)
		}
		if id == 109 {
			preview(t, service)
		}
	}
	if _, err := service.Backend.Snapshot(context.Background(), 1, 2); !errors.Is(err, c.ErrInvalid) {
		t.Fatal("101st target accepted", err)
	}
}

// TestFirstConfirmationRequiresExecution proves missing assembly cannot acquire any fence.
// Each case removes one dependency from an otherwise executable synthetic service.
func TestFirstConfirmationRequiresExecution(t *testing.T) {
	for _, dependency := range []string{"drain", "continuation", "probe", "modules"} {
		t.Run(dependency, func(t *testing.T) {
			db, service, _ := fixture(t)
			task, ctx := preview(t, service)
			switch dependency {
			case "drain":
				service.Drain = nil
			case "continuation":
				service.Continuation = nil
			case "probe":
				service.Probe = nil
			case "modules":
				service.Modules = nil
			}
			_, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
			if err == nil {
				t.Fatal("confirmation accepted without", dependency)
			}
			current, err := service.Store.Get(ctx, task.ID)
			if err != nil || current.Task.State != d.AwaitingConfirmation || current.Task.Version != task.Version {
				t.Fatal("blocked confirmation mutated task", current, err)
			}
			for _, model := range []any{&d.ScopeSlot{}, &d.Step{}, &groups.RecoveryFence{}} {
				var count int64
				if err := db.Model(model).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("unexpected persisted fencing %T: %d %v", model, count, err)
				}
			}
			var instances []rd.Instance
			if err := db.Find(&instances).Error; err != nil {
				t.Fatal(err)
			}
			for _, instance := range instances {
				if instance.RecoveryTaskID != 0 {
					t.Fatal("blocked confirmation fenced bot", instance.ID)
				}
			}
		})
	}
}

// TestConfirmedReplayIgnoresLaterAssemblyLoss preserves exact replay without bypassing identity.
// The original reference/version remain authoritative even after the preview expires.
func TestConfirmedReplayIgnoresLaterAssemblyLoss(t *testing.T) {
	db, service, allowed := fixture(t)
	task, ctx := preview(t, service)
	input := c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version}
	confirmed, err := service.Confirm(ctx, task.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	service.Drain, service.Continuation, service.Probe, service.Modules = nil, nil, nil, nil
	if err := db.Model(&d.Task{}).Where("id = ?", task.ID).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	replayed, err := service.Confirm(ctx, task.ID, input)
	if err != nil || replayed.Version != confirmed.Version {
		t.Fatal("accepted confirmation lost replay", replayed, err)
	}
	wrongVersion := input
	wrongVersion.ExpectedVersion++
	if _, err := service.Confirm(ctx, task.ID, wrongVersion); !errors.Is(err, c.ErrStale) {
		t.Fatal("wrong original version replay accepted", err)
	}
	wrongRef := input
	wrongRef.PreflightRef = "wrong-reference"
	if _, err := service.Confirm(ctx, task.ID, wrongRef); !errors.Is(err, c.ErrStale) {
		t.Fatal("wrong reference replay accepted", err)
	}
	*allowed = false
	if _, err := service.Confirm(ctx, task.ID, input); err == nil {
		t.Fatal("revoked confirmation replay accepted")
	}
}

// TestSingleConnectionCrashReplayAndProof preserves unknown delivery, fences and scope after restart.
func TestSingleConnectionCrashReplayAndProof(t *testing.T) {
	db, service, allowed := fixture(t)
	task, ctx := preview(t, service)
	input := c.Confirmation{PreflightRef: task.PreflightRef, ExpectedVersion: task.Version, ActorID: 9}
	confirmed, err := service.Confirm(ctx, task.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	// Reconstruct both adapters to simulate a crash after commit but before HTTP response.
	service.Backend = New(db)
	service.Store = tasks.New(db)
	// Dependencies can disappear after confirmation; exact replay must still work.
	service.Continuation, service.Probe, service.Modules = nil, nil, nil
	replay, err := service.Confirm(ctx, task.ID, input)
	if err != nil || replay.ID != confirmed.ID || replay.Version != confirmed.Version {
		t.Fatal("replay", err)
	}
	*allowed = false
	if _, err := service.Confirm(ctx, task.ID, input); err == nil {
		t.Fatal("revoked duplicate accepted")
	}
	if _, err := service.Resume(ctx, task.ID, confirmed.Version, 9); err == nil {
		t.Fatal("revoked resume accepted")
	}
	*allowed = true
	if _, err := service.Resume(ctx, task.ID, confirmed.Version, 9); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("missing exit proof", err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	advanced, err := service.Resume(ctx, task.ID, confirmed.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || advanced.State != d.Switching {
		t.Fatal("false completion", advanced, err)
	}
	again, err := service.Resume(ctx, task.ID, advanced.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || again.Version != advanced.Version {
		t.Fatal("checkpoint replay", err)
	}
	if _, err := service.Resume(ctx, task.ID, confirmed.Version, 9); !errors.Is(err, c.ErrStale) {
		t.Fatal("stale CAS accepted", err)
	}
	var instances []rd.Instance
	if err := db.Find(&instances).Error; err != nil {
		t.Fatal(err)
	}
	for _, instance := range instances {
		if instance.RecoveryTaskID != task.ID {
			t.Fatal("fence released")
		}
	}
	var delivery rd.Delivery
	if err := db.First(&delivery).Error; err != nil {
		t.Fatal(err)
	}
	if delivery.Status != "unknown" || delivery.MessageID != 9007199254740993 {
		t.Fatal("unknown delivery changed")
	}
	var slots int64
	if err := db.Model(&d.ScopeSlot{}).Where("task_id = ?", task.ID).Count(&slots).Error; err != nil || slots != 9 {
		t.Fatal("scope lost", slots, err)
	}
}

// TestSupportOnlyDutySurvivesReplacement completes a real switch: the new bot must
// not start selling, and the retired one keeps no active module.
func TestSupportOnlyDutySurvivesReplacement(t *testing.T) {
	db, service, _ := fixture(t)
	if err := db.Create(&groups.ModuleConfig{BotInstanceID: 1, Partition: "shop", Version: 1}).Error; err != nil {
		t.Fatal(err)
	}
	task, ctx := preview(t, service)
	task, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
	if err != nil {
		t.Fatal(err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	result, err := service.Resume(ctx, task.ID, task.Version, 9)
	if err != nil || result.State != d.Completed {
		t.Fatal(result, err)
	}
	var moved []groups.ModuleConfig
	if err := db.Where("bot_instance_id = ?", 2).Find(&moved).Error; err != nil || len(moved) != 2 {
		t.Fatal(moved, err)
	}
	for _, row := range moved {
		if row.Partition == "shop" && (row.Enabled || row.TargetID != 0 || row.Version != 1) {
			t.Fatalf("duty changed: %+v", row)
		}
	}
}

// TestConfirmationRollbackAndConcurrentWrites proves transaction rollback and target write exclusion.
func TestConfirmationRollbackAndConcurrentWrites(t *testing.T) {
	db, service, _ := fixture(t)
	task, ctx := preview(t, service)
	input := c.Confirmation{PreflightRef: task.PreflightRef, ExpectedVersion: task.Version, ActorID: 9}
	// Inject a crash at receipt persistence, after task/scope/fence writes in the transaction.
	if err := db.Callback().Create().Before("gorm:create").Register("test_crash", func(tx *gorm.DB) {
		if tx.Statement.Table == "telegram_recovery_steps" {
			tx.AddError(errors.New("simulated crash"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Confirm(ctx, task.ID, input); err == nil {
		t.Fatal("crash accepted")
	}
	if err := db.Callback().Create().Remove("test_crash"); err != nil {
		t.Fatal(err)
	}
	var instance rd.Instance
	if err := db.First(&instance, 2).Error; err != nil || instance.RecoveryTaskID != 0 {
		t.Fatal("partial fence", err)
	}
	current, err := service.Store.Get(ctx, task.ID)
	if err != nil || current.Task.State != d.AwaitingConfirmation {
		t.Fatal("partial task", err)
	}
	if _, err := service.Confirm(ctx, task.ID, input); err != nil {
		t.Fatal(err)
	}
	store := groupstore.New(db).WithBotRecoveryGuard(func(tx *gorm.DB, bot uint) error { return bots.New(tx).GuardRecoveryWrite(ctx, bot) })
	if err := store.Save(ctx, &groups.Target{BotInstanceID: 2, TelegramChatID: -900, Purpose: "membership"}, 0, 0); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("new target bypass", err)
	}
	if err := store.SaveModule(ctx, &groups.ModuleConfig{BotInstanceID: 2, Partition: "membership"}, 0); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("new module bypass", err)
	}
	if err := bots.New(db).SaveContact(ctx, &rd.Contact{BotID: 2, TelegramUserID: 99, ChatID: 99}); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("new contact bypass", err)
	}
	if err := bots.New(db).SaveSession(ctx, &rd.Session{BotID: 2, TelegramUserID: 99, ChatID: 99}, 0); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("new session bypass", err)
	}
	if err := bots.New(db).Enqueue(ctx, &rd.Delivery{BotID: 2, Key: "new"}); !errors.Is(err, rc.ErrRecoveryBlocked) {
		t.Fatal("new delivery bypass", err)
	}
}

// TestConcurrentConfirmCAS serializes two real confirmations on MaxOpenConns=1.
// Exactly one stale-version competitor succeeds; retries cannot create a second parent or fence.
func TestConcurrentConfirmCAS(t *testing.T) {
	db, service, _ := fixture(t)
	task, ctx := preview(t, service)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, version := range []uint64{task.Version, task.Version + 1} {
		go func(expected uint64) {
			<-start
			_, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: expected})
			results <- err
		}(version)
	}
	close(start)
	successes, conflicts := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if errors.Is(err, c.ErrStale) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatal(successes, conflicts)
	}
	var count int64
	if err := db.Model(&d.Task{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

// recoveryProbe proves HTTP-equivalent work runs outside transactions by querying the same single connection.
// It returns only synthetic permissions; no real Telegram request is made in these tests.
type recoveryProbe struct {
	db         *gorm.DB
	calls      int
	failAt     int
	visibility func(gc.RecoveryProbeInput) string
}

func (probe *recoveryProbe) ProbeRecovery(ctx context.Context, input gc.RecoveryProbeInput) (groups.Observation, error) {
	probe.calls++
	var count int64
	if err := probe.db.WithContext(ctx).Model(&d.Task{}).Count(&count).Error; err != nil {
		return groups.Observation{}, err
	}
	if probe.failAt == probe.calls {
		return groups.Observation{}, errors.New("interrupted probe")
	}
	now := time.Now().UTC()
	observation := groups.Observation{BotTelegramID: input.TelegramID, Generation: input.Generation, RouteVersion: input.RouteVersion, State: "ready", Source: "recovery", ChatType: "supergroup", IsForum: true, IsMember: true, MemberStatus: "administrator", CanInviteUsers: true, CanRestrictMembers: true, CanManageTopics: true, ObservedAt: &now}
	if probe.visibility != nil {
		if visibility := probe.visibility(input); visibility != "" {
			observation.ChatType, observation.ChannelVisibility, observation.IsForum = "channel", visibility, false
		}
	}
	return observation, nil
}

// moduleProofs implements the explicit contract; local retirement alone is intentionally insufficient.
type moduleProofs struct{ remaining uint64 }

func (proof moduleProofs) ContinueBot(context.Context, app.ModuleRequest) ([]app.ModuleProof, error) {
	return []app.ModuleProof{{Module: "membership", Receipt: "membership:1", LocalComplete: true, Remaining: proof.remaining}, {Module: "support", Receipt: "support:1", LocalComplete: true}}, nil
}

// TestMultiTargetInterruptionMatrix resumes crashes before and after each read-only target probe.
// Multiple routes retain the same chat while changing Bot, and no old generation can restart.
func TestMultiTargetInterruptionMatrix(t *testing.T) {
	for _, failAt := range []int{1, 2, 3, 4, 0} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			db, service, _ := fixture(t)
			task, ctx := preview(t, service)
			confirmation := c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version}
			task, err := service.Confirm(ctx, task.ID, confirmation)
			if err != nil {
				t.Fatal(err)
			}
			if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
				t.Fatal(err)
			}
			probe := &recoveryProbe{db: db, failAt: failAt}
			service.Probe = probe
			service.Continuation = New(db)
			service.Modules = moduleProofs{}
			result, err := service.Resume(ctx, task.ID, task.Version, 9)
			if failAt != 0 {
				if err == nil {
					t.Fatal("expected interruption")
				}
				loaded, loadErr := service.Store.Get(ctx, task.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				service.Continuation = New(db)
				probe.failAt = 0
				result, err = service.Resume(ctx, task.ID, loaded.Task.Version, 9)
			}
			if err != nil || result.State != d.Completed {
				t.Fatal(result, err)
			}
			if _, err := service.Confirm(ctx, task.ID, confirmation); err != nil {
				t.Fatal("confirmation replay", err)
			}
			if _, err := service.Resume(ctx, task.ID, result.Version, 9); err != nil {
				t.Fatal("completion replay", err)
			}
			var receipts []groups.RecoveryFence
			if err := db.Find(&receipts).Error; err != nil || len(receipts) != 2 {
				t.Fatal("parent-target receipts", err)
			}
			for _, row := range receipts {
				if row.TaskID != task.ID || row.ReleasedVersion == 0 || row.OldChatID != row.NewChatID {
					t.Fatal(row)
				}
			}
			old, err := bots.New(db).Get(ctx, 1)
			if err != nil || old.RecoveryTaskID != task.ID {
				t.Fatal("old bot released", err)
			}
			target, err := bots.New(db).Get(ctx, 2)
			if err != nil || target.Enabled || target.RecoveryTaskID != 0 || target.Generation != 0 {
				t.Fatal("target admitted prematurely", err)
			}
		})
	}
}

func TestLegacyBotRouteKindIsGroupOnly(t *testing.T) {
	db, service, _ := fixture(t)
	ctx := context.Background()
	snapshot, err := service.Backend.Snapshot(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := range snapshot.BotRoutes {
		snapshot.BotRoutes[i].TargetKind = ""
	}
	legacy, err := service.Store.CreatePreflight(ctx, c.PreflightInput{Kind: d.BotReplace, RequestKey: "legacy", Reason: "synthetic", ActorID: 9, Snapshot: snapshot, TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.Preview(ctx, 9, app.Input{SourceBotID: 1, DestinationBotID: 2, RequestKey: "legacy", Reason: "synthetic"})
	if err != nil || replayed.ID != legacy.ID || replayed.SnapshotJSON != legacy.SnapshotJSON {
		t.Fatal("legacy preflight replay changed", replayed, err)
	}
	confirmation := c.Confirmation{ActorID: 9, PreflightRef: legacy.PreflightRef, ExpectedVersion: legacy.Version}
	if err := db.Model(&groups.Target{}).Where("id = 10").Update("target_kind", "channel").Error; err != nil {
		t.Fatal(err)
	}
	if _, err = service.Preview(ctx, 9, app.Input{SourceBotID: 1, DestinationBotID: 2, RequestKey: "legacy", Reason: "synthetic"}); !errors.Is(err, c.ErrConflict) {
		t.Fatal("channel treated as a legacy group replay", err)
	}
	if _, err = service.Confirm(ctx, legacy.ID, confirmation); !errors.Is(err, c.ErrStale) {
		t.Fatal("legacy inventory accepted channel", err)
	}
	if err := db.Model(&groups.Target{}).Where("id = 10").Update("target_kind", "group").Error; err != nil {
		t.Fatal(err)
	}
	task, err := service.Confirm(ctx, legacy.ID, confirmation)
	if err != nil {
		t.Fatal(err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	result, err := service.Resume(ctx, task.ID, task.Version, 9)
	if err != nil || result.State != d.Completed || result.SnapshotJSON != legacy.SnapshotJSON {
		t.Fatal("legacy task failed or snapshot changed", result, err)
	}
}

func TestBotRecoveryTargetKind(t *testing.T) {
	for _, tc := range []struct {
		name, kind, before, after string
		state                     d.State
	}{
		{"private", "channel", "private", "private", d.Completed},
		{"channel_to_group", "channel", "", "", d.Switching},
		{"group_to_channel", "group", "private", "private", d.Switching},
		{"unknown", "channel", "unknown", "private", d.Switching},
		{"public_after_switch", "channel", "private", "public", d.Recovering},
		{"group_after_switch", "channel", "private", "", d.Recovering},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, service, _ := fixture(t)
			if err := db.Model(&groups.Target{}).Where("id = 10").Update("target_kind", tc.kind).Error; err != nil {
				t.Fatal(err)
			}
			task, ctx := preview(t, service)
			detail, err := service.Store.Get(ctx, task.ID)
			if err != nil || detail.Snapshot.BotRoutes[0].TargetKind != tc.kind || detail.Snapshot.BotRoutes[1].TargetKind != "group" {
				t.Fatal("per-target kind lost in snapshot", err)
			}
			task, err = service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
			if err != nil {
				t.Fatal(err)
			}
			if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
				t.Fatal(err)
			}
			service.Probe = &recoveryProbe{db: db, visibility: func(input gc.RecoveryProbeInput) string {
				if input.TargetID != 10 {
					return ""
				}
				if input.RouteVersion == 4 {
					return tc.before
				}
				return tc.after
			}}
			result, err := service.Resume(ctx, task.ID, task.Version, 9)
			if result == nil || result.State != tc.state || (tc.state == d.Completed && err != nil) || (tc.state != d.Completed && !errors.Is(err, app.ErrContinuationRequired)) {
				t.Fatal("wrong continuation decision", result, err)
			}
			target, err := groupstore.New(db).Get(ctx, 10)
			if err != nil || target.TargetKind != tc.kind || (tc.state == d.Switching && target.BotInstanceID != 1) || (tc.state == d.Recovering && target.RecoveryTaskID != task.ID) || (tc.state == d.Completed && target.Observation.ChannelVisibility != "private") {
				t.Fatal("wrong route or fence", target, err)
			}
		})
	}
}

// TestTargetSwitchCrashRollsBackAtomicReceipt injects failure after route writes but before step commit.
// A new adapter must replay exactly once without incrementing route versions twice.
func TestTargetSwitchCrashRollsBackAtomicReceipt(t *testing.T) {
	db, service, _ := fixture(t)
	task, ctx := preview(t, service)
	task, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
	if err != nil {
		t.Fatal(err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	task, err = service.Backend.Checkpoint(ctx, task.ID, task.Version)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Create().Before("gorm:create").Register("route_crash", func(tx *gorm.DB) {
		if tx.Statement.Table == "telegram_recovery_steps" {
			tx.AddError(errors.New("route receipt crash"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := New(db).SwitchTarget(ctx, task.ID, task.Version, 10); err == nil {
		t.Fatal("crash not injected")
	}
	if err := db.Callback().Create().Remove("route_crash"); err != nil {
		t.Fatal(err)
	}
	target, err := groupstore.New(db).Get(ctx, 10)
	if err != nil || target.BotInstanceID != 1 || target.Version != 2 || target.RouteVersion != 4 || target.RecoveryTaskID != 0 {
		t.Fatal("partial route commit", target, err)
	}
	// A retryable database failure inside the nested replacement must roll
	// back the outer freeze too, before the receipt and route are retried.
	injected := false
	if err := db.Callback().Create().After("gorm:create").Register("route_deadlock", func(tx *gorm.DB) {
		if !injected && tx.Statement.Table == (groups.Route{}).TableName() {
			injected = true
			tx.AddError(&mysql.MySQLError{Number: 1213})
		}
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := New(db).SwitchTarget(ctx, task.ID, task.Version, 10); err != nil {
			t.Fatal(err)
		}
	}
	if !injected {
		t.Fatal("replacement did not reach route insert")
	}
	target, err = groupstore.New(db).Get(ctx, 10)
	if err != nil || target.BotInstanceID != 2 || target.Version != 4 || target.RouteVersion != 5 {
		t.Fatal("duplicate switch", target, err)
	}
}

// TestModuleDriftAndRemainingRetainFences checks source CAS before switch and proof gating after switch.
func TestModuleDriftAndRemainingRetainFences(t *testing.T) {
	db, service, _ := fixture(t)
	task, ctx := preview(t, service)
	task, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
	if err != nil {
		t.Fatal(err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	task, err = service.Backend.Checkpoint(ctx, task.ID, task.Version)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&groups.ModuleConfig{}).Where("bot_instance_id = ?", 1).Update("version", 2).Error; err != nil {
		t.Fatal(err)
	}
	if err := New(db).SwitchTarget(ctx, task.ID, task.Version, 10); !errors.Is(err, c.ErrStale) {
		t.Fatal("module drift ignored", err)
	}
	if err := db.Model(&groups.ModuleConfig{}).Where("bot_instance_id = ?", 1).Update("version", 1).Error; err != nil {
		t.Fatal(err)
	}
	service.Probe = &recoveryProbe{db: db}
	service.Continuation = New(db)
	service.Modules = moduleProofs{remaining: 1}
	task, err = service.Resume(ctx, task.ID, task.Version, 9)
	if !errors.Is(err, app.ErrContinuationRequired) || task.State != d.Recovering {
		t.Fatal(task, err)
	}
	target, err := groupstore.New(db).Get(ctx, 10)
	if err != nil || target.RecoveryTaskID != task.ID {
		t.Fatal("remaining released", err)
	}
	stale := gc.RecoveryObservation{RecoveryProbeInput: gc.RecoveryProbeInput{TaskID: task.ID, TargetID: 10, BotID: 1, TelegramID: 101, ChatID: -1001, RouteVersion: 4}, ExpectedTargetVersion: 2}
	if err := New(db).Observe(ctx, task.ID, task.Version, stale); !errors.Is(err, c.ErrStale) {
		t.Fatal("old late probe accepted", err)
	}
}

// TestExplicitDestinationSwitch verifies immutable chat intent, real route CAS,
// and replay with the existing module-proof test boundary (not a live admission test).
func TestExplicitDestinationSwitch(t *testing.T) {
	db, service, _ := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	task, err := service.Preview(ctx, 9, app.Input{SourceBotID: 1, DestinationBotID: 2, RequestKey: "destination", Reason: "synthetic", Routes: []app.RouteDestination{{TargetID: 10, ChatID: -2001}}})
	if err != nil {
		t.Fatal(err)
	}
	detail, err := service.Store.Get(ctx, task.ID)
	if err != nil || detail.Snapshot.BotRoutes[0].DestinationChat() != -2001 {
		t.Fatal("destination missing", err)
	}
	found := false
	for _, chat := range detail.Snapshot.Scope.ChatIDs {
		found = found || chat == "-2001"
	}
	if !found {
		t.Fatal("destination outside task scope")
	}
	task, err = service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
	if err != nil {
		t.Fatal(err)
	}
	if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
		t.Fatal(err)
	}
	service.Probe, service.Continuation, service.Modules = &recoveryProbe{db: db}, New(db), moduleProofs{}
	result, err := service.Resume(ctx, task.ID, task.Version, 9)
	if err != nil || result.State != d.Completed {
		t.Fatal(result, err)
	}
	target, err := groupstore.New(db).Get(ctx, 10)
	if err != nil || target.TelegramChatID != -2001 || target.BotInstanceID != 2 || target.RouteVersion != 5 {
		t.Fatal("wrong destination", target, err)
	}
	var receipt groups.RecoveryFence
	if err := db.Where("task_id = ? AND target_id = ?", task.ID, 10).Take(&receipt).Error; err != nil || receipt.OldChatID != -1001 || receipt.NewChatID != -2001 {
		t.Fatal("old route lost", receipt, err)
	}
	if _, err := service.Resume(ctx, task.ID, result.Version, 9); err != nil {
		t.Fatal("completed replay", err)
	}
}

// TestDestinationIntentRejected checks user intent and occupancy again at confirmation.
// A stale preview never reserves, overwrites or steals an independently occupied chat.
func TestDestinationIntentRejected(t *testing.T) {
	for _, scenario := range []string{"duplicate", "unknown", "positive", "occupied", "support", "late_occupied"} {
		t.Run(scenario, func(t *testing.T) {
			db, service, _ := fixture(t)
			input := app.Input{SourceBotID: 1, DestinationBotID: 2, RequestKey: scenario, Reason: "synthetic", Routes: []app.RouteDestination{{TargetID: 10, ChatID: -2001}}}
			switch scenario {
			case "duplicate":
				input.Routes = append(input.Routes, input.Routes[0])
			case "unknown":
				input.Routes[0].TargetID = 99
			case "positive":
				input.Routes[0].ChatID = 100
			case "occupied":
				input.Routes[0].ChatID = -1002
			case "support":
				input.Routes[0].TargetID = 11
			}
			ctx := context.Background()
			task, err := service.Preview(ctx, 9, input)
			if scenario != "late_occupied" {
				if err == nil {
					t.Fatal("invalid destination accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&groups.Target{ID: 90, TelegramChatID: -2001, OccupancySlot: "chat:-2001", BotInstanceID: 3, Purpose: "membership"}).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, ExpectedVersion: task.Version, PreflightRef: task.PreflightRef}); err == nil {
				t.Fatal("late occupancy ignored")
			}
		})
	}
}

// TestPreflightRejectsDriftAndExistingTarget verifies exact all-route CAS, not just requested IDs.
func TestPreflightRejectsDriftAndExistingTarget(t *testing.T) {
	db, service, _ := fixture(t)
	task, ctx := preview(t, service)
	if err := db.Model(&groups.Target{}).Where("id = ?", 11).Update("version", 2).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Confirm(ctx, task.ID, c.Confirmation{PreflightRef: task.PreflightRef, ExpectedVersion: task.Version, ActorID: 9}); !errors.Is(err, c.ErrStale) {
		t.Fatal("disabled route drift ignored", err)
	}
	if err := db.Create(&rd.Contact{BotID: 2, TelegramUserID: 88, ChatID: 88}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Backend.Snapshot(ctx, 1, 2); !errors.Is(err, c.ErrConflict) {
		t.Fatal("existing target business accepted", err)
	}
}

// TestLocalAtomicCheckpointFailures proves drain/config/release have no separate
// receipt-loss window: failed receipts roll back effects before the original resume.
func TestLocalAtomicCheckpointFailures(t *testing.T) {
	for _, phase := range []string{"drain", "config", "release"} {
		t.Run(phase, func(t *testing.T) {
			db, service, _ := fixture(t)
			task, ctx := preview(t, service)
			task, err := service.Confirm(ctx, task.ID, c.Confirmation{ActorID: 9, PreflightRef: task.PreflightRef, ExpectedVersion: task.Version})
			if err != nil {
				t.Fatal(err)
			}
			if err := bots.New(db).RecordGenerationExit(ctx, 1, 3, 1); err != nil {
				t.Fatal(err)
			}
			service.Probe, service.Continuation, service.Modules = &recoveryProbe{db: db}, New(db), moduleProofs{}
			callback := "local_checkpoint_crash"
			if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
				step, ok := tx.Statement.Dest.(*d.Step)
				if ok && ((phase == "drain" && step.BusinessKey == "bot.generations_joined") || (phase == "config" && step.BusinessKey == "bot.modules_moved")) {
					tx.AddError(errors.New("synthetic checkpoint crash"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
				fields, ok := tx.Statement.Dest.(map[string]any)
				if phase == "release" && ok && tx.Statement.Table == "telegram_recovery_tasks" && fields["state"] == d.Completed {
					tx.AddError(errors.New("synthetic finalization crash"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = service.Resume(ctx, task.ID, task.Version, 9); err == nil {
				t.Fatal("interruption not injected")
			}
			if err := db.Callback().Create().Remove(callback); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Update().Remove(callback); err != nil {
				t.Fatal(err)
			}
			loaded, err := service.Store.Get(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]d.State{"drain": d.Fencing, "config": d.Switching, "release": d.Recovering}[phase]
			if loaded.Task.State != expected {
				t.Fatal("partial transaction committed", loaded.Task.State)
			}
			var unresolved int64
			if err := db.Model(&d.Step{}).Where("task_id = ? AND state <> ?", task.ID, d.StepSucceeded).Count(&unresolved).Error; err != nil || unresolved != 0 {
				t.Fatal("leaked intermediate step", unresolved, err)
			}
			if phase == "config" {
				var count int64
				if err := db.Model(&groups.ModuleConfig{}).Where("bot_instance_id = ?", 2).Count(&count).Error; err != nil || count != 0 {
					t.Fatal("config escaped rollback", count, err)
				}
			}
			if phase == "release" {
				var released int64
				if err := db.Model(&groups.RecoveryFence{}).Where("task_id = ? AND released_version <> 0", task.ID).Count(&released).Error; err != nil || released != 0 {
					t.Fatal("release escaped rollback", released, err)
				}
			}
			service.Backend, service.Continuation = New(db), New(db)
			result, err := service.Resume(ctx, task.ID, loaded.Task.Version, 9)
			if err != nil || result.State != d.Completed {
				t.Fatal(result, err)
			}
			if _, err = service.Resume(ctx, task.ID, result.Version, 9); err != nil {
				t.Fatal("duplicate resume", err)
			}
			old, err := bots.New(db).Get(ctx, 1)
			if err != nil || old.RecoveryTaskID != task.ID {
				t.Fatal("old fence released", err)
			}
		})
	}
}
