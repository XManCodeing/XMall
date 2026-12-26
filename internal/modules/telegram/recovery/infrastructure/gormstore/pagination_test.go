package gormstore_test

import (
	"errors"
	"fmt"
	"testing"

	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
)

// TestNumberedTasks exercises bounded direct jumps, exact filtered counts and the unchanged cursor path.
func TestNumberedTasks(t *testing.T) {
	h := setup(t)
	for index := 0; index < 25; index++ {
		preflight(t, h, fmt.Sprintf("page-%d", index))
	}
	page, err := h.store.ListPage(h.ctx, c.ListFilter{Kind: d.GroupReplace, State: d.AwaitingConfirmation}, c.PageQuery{Page: 3, PageSize: 10})
	if err != nil || page.Total != 25 || page.TotalPage != 3 || len(page.Items) != 5 || page.Items[0].ID != 21 {
		t.Fatalf("jump: %+v %v", page, err)
	}
	page, err = h.store.ListPage(h.ctx, c.ListFilter{}, c.PageQuery{Page: 99, PageSize: 20})
	if err != nil || page.Page != 2 || page.Total != 25 || len(page.Items) != 5 {
		t.Fatalf("clamp: %+v %v", page, err)
	}
	page, err = h.store.ListPage(h.ctx, c.ListFilter{State: d.Completed}, c.PageQuery{})
	if err != nil || page.Total != 0 || page.Page != 1 || page.TotalPage != 1 || len(page.Items) != 0 {
		t.Fatalf("empty filter: %+v %v", page, err)
	}
	for _, filter := range []c.ListFilter{{Kind: "invalid"}, {State: "invalid"}, {AfterID: 1}, {Limit: 20}} {
		if _, err := h.store.ListPage(h.ctx, filter, c.PageQuery{}); !errors.Is(err, c.ErrInvalid) {
			t.Fatalf("accepted filter %+v: %v", filter, err)
		}
	}
	cursor, err := h.store.List(h.ctx, c.ListFilter{Limit: 10})
	if err != nil || cursor.NextAfterID != 10 || cursor.PageInfo != nil {
		t.Fatalf("cursor: %+v %v", cursor, err)
	}
}

// TestTaskBotScopeFilter 验证换群、换机器人两端、多实例身份迁移和无占用槽的历史快照。
func TestTaskBotScopeFilter(t *testing.T) {
	h := setup(t)
	create := func(in c.PreflightInput) uint {
		t.Helper()
		task, err := h.store.CreatePreflight(h.ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	other := input("other")
	other.Snapshot.Scope.BotIDs = []string{"12"}
	other.Snapshot.Old.BotID, other.Snapshot.New.BotID = 12, 12
	other.Snapshot.Scope.TargetIDs = []string{"2"}
	other.Snapshot.Old.TargetID, other.Snapshot.New.TargetID = 2, 2
	create(other)
	group := create(input("group"))
	bot := input("bot")
	bot.Kind = d.BotReplace
	bot.Snapshot = d.Snapshot{
		Scope: d.Scope{BotIDs: []string{"2", "20"}},
		Old:   d.Endpoint{BotID: 2}, New: d.Endpoint{BotID: 20},
	}
	replacement := create(bot)
	if _, err := h.store.Cancel(h.ctx, c.Cancellation{TaskID: replacement, ExpectedVersion: 1, ActorID: 7}); err != nil {
		t.Fatal(err)
	}
	identity := input("identity")
	identity.Kind = d.IdentityTransfer
	identity.Snapshot = d.Snapshot{
		Scope: d.Scope{
			AccountIDs: []string{"7"}, TelegramIDs: []string{"8", "9"},
			BotIDs: []string{"2", "9007199254740993"}, TargetIDs: []string{"5", "6"}, ChatIDs: []string{"-5", "-6"},
		},
		Old: d.Endpoint{AccountID: 7, TelegramID: 8}, New: d.Endpoint{AccountID: 7, TelegramID: 9},
		IdentityTargets: []d.IdentityTarget{
			{TargetID: "5", BotID: "2", ChatID: "-5"},
			{TargetID: "6", BotID: "9007199254740993", ChatID: "-6"},
		},
	}
	transfer := create(identity)

	page, err := h.store.ListPage(h.ctx, c.ListFilter{BotID: 2}, c.PageQuery{Page: 2, PageSize: 2})
	if err != nil || page.Total != 3 || page.TotalPage != 2 || len(page.Items) != 1 || page.Items[0].ID != transfer {
		t.Fatalf("filtered page: %+v %v", page, err)
	}
	cursor, err := h.store.List(h.ctx, c.ListFilter{BotID: 2, Limit: 2})
	if err != nil || len(cursor.Items) != 2 || cursor.Items[0].ID != group || cursor.Items[1].ID != replacement || cursor.NextAfterID != replacement {
		t.Fatalf("first cursor: %+v %v", cursor, err)
	}
	cursor, err = h.store.List(h.ctx, c.ListFilter{BotID: 2, AfterID: cursor.NextAfterID, Limit: 2})
	if err != nil || len(cursor.Items) != 1 || cursor.Items[0].ID != transfer || cursor.NextAfterID != 0 {
		t.Fatalf("last cursor: %+v %v", cursor, err)
	}
	for _, tc := range []struct {
		filter c.ListFilter
		want   uint
	}{
		{c.ListFilter{BotID: 20}, replacement},
		{c.ListFilter{BotID: 9007199254740993}, transfer},
		{c.ListFilter{BotID: 2, Kind: d.GroupReplace, State: d.AwaitingConfirmation}, group},
		{c.ListFilter{BotID: 2, Kind: d.BotReplace, State: d.AwaitingConfirmation}, 0},
		{c.ListFilter{BotID: 9007199254740992}, 0},
		{c.ListFilter{BotID: 8}, 0},
	} {
		page, err := h.store.ListPage(h.ctx, tc.filter, c.PageQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tc.want == 0 {
			if page.Total != 0 || len(page.Items) != 0 {
				t.Fatalf("unexpected match %+v: %+v", tc.filter, page)
			}
		} else if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != tc.want {
			t.Fatalf("wrong match %+v: %+v", tc.filter, page)
		}
	}
}

// TestNumberedSteps proves parent isolation, empty/missing task handling and single-connection safety.
func TestNumberedSteps(t *testing.T) {
	h := setup(t)
	task := confirmed(t, h, "owner")
	other := preflight(t, h, "other")
	if err := h.db.Model(&d.Task{}).Where("id = ?", other.ID).Update("state", d.Fencing).Error; err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 25; index++ {
		planned(t, h, task.ID, fmt.Sprintf("step-%d", index))
	}
	planned(t, h, other.ID, "other-step")
	page, err := h.store.ListStepsPage(h.ctx, task.ID, c.PageQuery{Page: 3, PageSize: 10})
	if err != nil || page.Total != 25 || page.Page != 3 || len(page.Items) != 5 || page.Items[0].ID != 21 {
		t.Fatalf("steps jump: %+v %v", page, err)
	}
	page, err = h.store.ListStepsPage(h.ctx, other.ID, c.PageQuery{Page: 99, PageSize: 50})
	if err != nil || page.Total != 1 || page.Page != 1 || len(page.Items) != 1 || page.Items[0].TaskID != other.ID {
		t.Fatalf("scope: %+v %v", page, err)
	}
	empty := preflight(t, h, "empty")
	page, err = h.store.ListStepsPage(h.ctx, empty.ID, c.PageQuery{})
	if err != nil || page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("empty: %+v %v", page, err)
	}
	if _, err := h.store.ListStepsPage(h.ctx, 999, c.PageQuery{}); !errors.Is(err, c.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := h.store.ListStepsPage(h.ctx, task.ID, c.PageQuery{PageSize: 101}); !errors.Is(err, c.ErrInvalid) {
		t.Fatal(err)
	}
	cursor, err := h.store.ListSteps(h.ctx, task.ID, 10, 10)
	if err != nil || cursor.NextAfterID != 20 || cursor.PageInfo != nil {
		t.Fatalf("cursor: %+v %v", cursor, err)
	}
}
