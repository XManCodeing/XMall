package application

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/XManCodeing/XMall/internal/crypto"
	rt "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/shop/contract"
)

func TestHTMLVisibleUTF16Budget(t *testing.T) {
	for _, budget := range []int{950, 3900} {
		input := "<b>" + html.EscapeString(strings.Repeat("𠮷<&", 2000)) + "</b>"
		out := limitHTML(input, budget)
		plain := html.UnescapeString(strings.ReplaceAll(strings.ReplaceAll(out, "<b>", ""), "</b>", ""))
		if len(utf16.Encode([]rune(plain))) > budget || strings.Contains(out, "<𠮷") {
			t.Fatal("invalid Telegram budget or escaping")
		}
	}
}
func TestDisplayPanelChecksCallbackActions(t *testing.T) {
	for _, lang := range []string{"zh-CN", "zh-TW", "en-US"} {
		t.Run(lang, func(t *testing.T) {
			service, store, _ := setup()
			u := update(1, "/start")
			u.Locale = lang
			panel := run(t, service, u)[0]
			saved := savedState(t, service, store)
			matches := func() bool {
				data, err := json.Marshal(saved)
				if err != nil {
					t.Fatal(err)
				}
				return IsDisplayPanel(panel, string(data))
			}
			if !matches() || !IsDisplayPanel(panel, "") {
				t.Fatal("normal home panel blocked")
			}
			for _, unsafe := range []action{{Kind: "pay"}, {Kind: "confirm"}, {Kind: "catalog", ID: 1}, {Kind: "orders"}, {Kind: "help", Value: "custom"}} {
				saved.Actions["0"] = unsafe
				if matches() {
					t.Fatalf("navigation label disguised action %q", unsafe.Kind)
				}
			}
			delete(saved.Actions, "0")
			if matches() {
				t.Fatal("callback with no corresponding action passed")
			}
			saved.Actions["0"] = action{Kind: "catalog"}
			button := &panel.Buttons[0][0]
			original := *button
			for _, alter := range []func(){
				func() { button.URL = "unexpected" }, func() { button.Style = styleDanger },
				func() { button.Data += "x" }, func() { button.Text = "custom" },
				func() { panel.Text += " private" },
			} {
				*button = original
				alter()
				if matches() || IsDisplayPanel(panel, "") {
					t.Fatal("noncanonical panel accepted")
				}
			}
		})
	}
}

func TestDisplayPanelAcceptsLiveBrowsingOnly(t *testing.T) {
	service, store, _ := setup()
	check := func(m rt.Message) bool {
		t.Helper()
		data, err := json.Marshal(savedState(t, service, store))
		if err != nil {
			t.Fatal(err)
		}
		return IsDisplayPanel(m, string(data))
	}
	home := run(t, service, update(1, "/start"))
	st := savedState(t, service, store)
	custom := home[0]
	custom.Text = "Custom store welcome"
	if check(custom) {
		t.Fatal("text differing from the stored reply accepted")
	}
	for i := range st.Reply {
		st.Reply[i].Text = custom.Text
	}
	setSavedState(t, service, store, st)
	if !check(custom) || IsDisplayPanel(custom, "") {
		t.Fatal("custom welcome requires, and only requires, its live session")
	}
	for _, page := range []string{"purchase", "order", "channels", "pay", "membership", "account"} {
		st.Current.Kind = page
		setSavedState(t, service, store, st)
		if check(custom) {
			t.Fatal("business page accepted", page)
		}
	}
	for _, unsafe := range []action{{Kind: "confirm"}, {Kind: "channels", ID: 1}, {Kind: "membership_request"}, {Kind: "orders", Page: 1, Value: "pending_payment"}, {Kind: "product", ID: 1}} {
		if browseAction("home", unsafe, "") {
			t.Fatal("business action accepted", unsafe)
		}
	}
}

func TestRuntimePanelVersionsMatchEncryptedState(t *testing.T) {
	s, m, _ := setup()
	out := quoteFlow(t, s)
	st := savedState(t, s, m)
	row, _ := m.GetSession(context.Background(), 1, 11, 11)
	if row.PanelEpoch != st.PanelEpoch || row.PanelRevision != st.PanelRevision || out[0].PanelRevision != row.PanelRevision {
		t.Fatal("runtime would supersede panel")
	}
}
func TestPendingQueryOnlyToastsAndPreservesButtons(t *testing.T) {
	s, m, b := setup()
	out := quoteFlow(t, s)
	out = click(t, s, 6, out, "确认下单")
	before := savedState(t, s, m)
	u := update(7, "")
	u.CallbackData = button(t, out, "我已支付，查询结果")
	if msgs := run(t, s, u); len(msgs) != 0 {
		t.Fatal("pending query rerendered")
	}
	after := savedState(t, s, m)
	if after.PanelRevision != before.PanelRevision || after.Ref != before.Ref || b.payments != 1 {
		t.Fatal("query changed payment or panel version")
	}
	click(t, s, 8, out, "🏠 首页")
}

type tabbedCatalog struct{ displayCatalog }

func (tabbedCatalog) Categories(context.Context, c.Actor) ([]c.Category, error) {
	return []c.Category{{ID: 1, Name: "Cards"}, {ID: 2, Name: "Games"}}, nil
}
func (d tabbedCatalog) Products(context.Context, c.Actor, uint, int) ([]c.Product, bool, error) {
	other := d.product
	other.ID, other.Title = 3, "Other"
	return []c.Product{d.product, other}, false, nil
}
func TestCategoryTabsAreSeparatedFromProducts(t *testing.T) {
	s, m, _ := setup()
	s.d.Catalog = tabbedCatalog{displayCatalog{product: c.Product{ID: 2, Title: "Steam", Available: true, Price: "1.00", Currency: "CNY", Min: 1, Max: 10}}}
	out := run(t, s, update(1, "/start"))
	if out[0].Buttons[0][0].Style != stylePrimary {
		t.Fatal("shop entry is not the primary action")
	}
	out = click(t, s, 2, out, "🛍 逛商店")
	rows := out[0].Buttons
	if len(rows) < 3 || rows[0][0].Text != "✓ Cards" || rows[0][0].Style != stylePrimary || rows[1][0].Text != "— 商品 —" || !strings.HasPrefix(rows[2][0].Text, "Steam") {
		t.Fatalf("categories and products are not separated: %+v", rows)
	}
	before := savedState(t, s, m)
	u := update(3, "")
	u.CallbackData = rows[1][0].Data
	if msgs := run(t, s, u); len(msgs) != 0 {
		t.Fatal("divider rerendered the panel")
	}
	after := savedState(t, s, m)
	if after.Ref != before.Ref || after.PanelRevision != before.PanelRevision {
		t.Fatal("divider invalidated panel buttons")
	}
	click(t, s, 4, out, "Steam · ¥1.00")
}
func TestLanguageRestoresProductAndSelection(t *testing.T) {
	s, m, _ := setup()
	out := quoteFlow(t, s)
	before := savedState(t, s, m)
	out = run(t, s, update(6, "/language"))
	out = click(t, s, 7, out, "English")
	after := savedState(t, s, m)
	if after.Current.Kind != "purchase" || after.Selection != before.Selection || after.Operation != before.Operation || !strings.Contains(out[0].Text, "Total:") {
		t.Fatal("language reset purchase state")
	}
}

type filteredOrders struct {
	*backend
	owners  []uint
	filters []string
}

func (f *filteredOrders) PendingSummary(context.Context, c.Actor) (c.PendingSummary, error) {
	return c.PendingSummary{Count: 2, Latest: &c.Order{ID: 8, UserID: 7, Amount: "12", Currency: "CNY"}}, nil
}
func (f *filteredOrders) ListFiltered(_ context.Context, _ c.Actor, owner uint, _ int, status string) ([]c.Order, bool, error) {
	f.owners = append(f.owners, owner)
	f.filters = append(f.filters, status)
	return []c.Order{{ID: 8, UserID: owner, Number: "ORDER", Pending: true, Status: "pending_payment", Amount: "12", Currency: "CNY"}}, false, nil
}
func TestPendingSummaryUsesOptionalFilteredContract(t *testing.T) {
	s, _, b := setup()
	f := &filteredOrders{backend: b}
	s.d.Orders = f
	out := run(t, s, update(1, "/start"))
	if !strings.Contains(out[0].Text, "2 笔订单待支付") {
		t.Fatal(out)
	}
	out = click(t, s, 2, out, "继续支付")
	if len(f.filters) != 1 || f.filters[0] != "pending_payment" || f.owners[0] != 7 {
		t.Fatal(f.filters)
	}
	button(t, out, "ORDER · ")
}
func TestPersistedRuntimeTargetWinsAfterMediaReplacement(t *testing.T) {
	s, m, _ := setup()
	out := quoteFlow(t, s)
	u := update(6, "")
	u.CallbackData = button(t, out, "+")
	u.MessageID = 77
	out = run(t, s, u)
	row, _ := m.GetSession(context.Background(), 1, 11, 11)
	row.PanelMessageID = 88
	row.PanelMessageEpoch = row.PanelEpoch
	m.sessions[sessionKey(1, 11, 11)] = *row
	u = update(7, "")
	u.CallbackData = button(t, out, "+")
	u.MessageID = 88
	out = run(t, s, u)
	if len(out) != 1 || out[0].TargetMessageID != 88 || out[0].Purpose != "panel" {
		t.Fatal("current replaced target rejected", out)
	}
}
func TestOutdatedDeltaCannotChangeDifferentSKU(t *testing.T) {
	s, m, _ := setup()
	s.d.Catalog = displayCatalog{product: c.Product{ID: 2, Available: true, Min: 1, Max: 10, SKUs: []c.SKU{{ID: 3, Name: "A", Available: true}, {ID: 4, Name: "B", Available: true}}}}
	out := run(t, s, update(1, "/start"))
	out = click(t, s, 2, out, "🛍 逛商店")
	out = click(t, s, 3, out, "A ·  0.00")
	delta := button(t, out, "+")
	out = click(t, s, 4, out, "B ·  0.00")
	u := update(5, "")
	u.CallbackData = delta
	run(t, s, u)
	st := savedState(t, s, m)
	if st.Selection.SKUID != 4 || st.Selection.Quantity != 1 {
		t.Fatal("old SKU delta crossed context")
	}
}

func savedState(t *testing.T, s *Service, m *memoryStore) state {
	t.Helper()
	row, e := m.GetSession(context.Background(), 1, 11, 11)
	if e != nil || row == nil {
		t.Fatal(e)
	}
	raw, e := crypto.Decrypt(s.key, row.DataCipher)
	if e != nil {
		t.Fatal(e)
	}
	var st state
	if e = json.Unmarshal([]byte(raw), &st); e != nil {
		t.Fatal(e)
	}
	return st
}
func setSavedState(t *testing.T, s *Service, m *memoryStore, st state) {
	t.Helper()
	row, err := m.GetSession(context.Background(), 1, 11, 11)
	if err != nil || row == nil {
		t.Fatal("missing session", err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	row.DataCipher, err = crypto.Encrypt(s.key, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	row.State = st.Step
	if err = m.SaveSession(context.Background(), row, row.Version); err != nil {
		t.Fatal(err)
	}
}

func TestClickOnlyQuantityAndLegacyInputRecovery(t *testing.T) {
	s, m, _ := setup()
	s.d.Catalog = displayCatalog{product: c.Product{ID: 2, Title: "Product", Available: true, Min: 1, Max: 10000}}
	out := quoteFlow(t, s)
	out = click(t, s, 6, out, "更多数量")
	for _, a := range savedState(t, s, m).Actions {
		if a.Kind == "quantity_input" {
			t.Fatal("new panel exposes text input")
		}
	}
	out = click(t, s, 7, out, "+1000")
	if savedState(t, s, m).Selection.Quantity != 1002 {
		t.Fatal("large increment not applied")
	}
	// Duplicate updates cannot apply the increment twice.
	uReplay := update(7, "")
	uReplay.CallbackData = "ignored-on-replay"
	run(t, s, uReplay)
	if savedState(t, s, m).Selection.Quantity != 1002 {
		t.Fatal("replayed increment applied twice")
	}
	out = click(t, s, 8, out, "−1000")
	before := savedState(t, s, m)
	before.Step = "quantity"
	setSavedState(t, s, m, before)
	u := update(9, "9999")
	u.MessageID = 42
	out = run(t, s, u)
	after := savedState(t, s, m)
	if after.Step != "" || after.Selection != before.Selection || after.Operation != before.Operation {
		t.Fatal("legacy input changed selection or operation")
	}
	for _, message := range out {
		if message.Purpose == "cleanup" {
			t.Fatal("legacy quantity input deleted consultation")
		}
	}
	// A persisted pre-upgrade button must recover controls without opening input.
	after.Actions["legacy"] = action{Kind: "quantity_input"}
	setSavedState(t, s, m, after)
	u = update(10, "")
	u.CallbackData = "s:" + after.Ref + ":" + strconv.FormatUint(after.PanelRevision, 36) + ":legacy"
	run(t, s, u)
	if savedState(t, s, m).Step != "" {
		t.Fatal("legacy button re-enabled text input")
	}
}

func TestQuantityButtonStepsRespectBounds(t *testing.T) {
	for _, step := range []string{"+10", "+100", "+1000", "−10", "−100", "−1000"} {
		t.Run(step, func(t *testing.T) {
			s, m, _ := setup()
			s.d.Catalog = displayCatalog{product: c.Product{ID: 2, Title: "Product", Available: true, Min: 1, Max: 10000}}
			out := quoteFlow(t, s)
			out = click(t, s, 6, out, "更多数量")
			st := savedState(t, s, m)
			if strings.HasPrefix(step, "+") {
				st.Selection.Quantity = 10000
			} else {
				st.Selection.Quantity = 1
			}
			setSavedState(t, s, m, st)
			click(t, s, 7, out, step)
			if savedState(t, s, m).Selection != st.Selection {
				t.Fatal("out-of-range quantity step changed selection")
			}
		})
	}
}

func TestPanelQuantityBurstAndStaleConfirmation(t *testing.T) {
	s, m, b := setup()
	out := quoteFlow(t, s)
	oldConfirm := button(t, out, "确认下单")
	plus := button(t, out, "+")
	initial := savedState(t, s, m)
	for id := int64(6); id < 16; id++ {
		u := update(id, "")
		u.CallbackData = plus
		u.MessageID = 77
		out = run(t, s, u)
		if len(out) != 1 || out[0].Purpose != "panel" || out[0].Operation != "edit" || out[0].TargetMessageID != 77 {
			t.Fatalf("not one targeted panel: %+v", out)
		}
	}
	st := savedState(t, s, m)
	if st.Selection.Quantity != 12 || st.Ref != initial.Ref || st.PanelRevision != initial.PanelRevision+10 || st.Operation == initial.Operation {
		t.Fatalf("quantity context not cumulative: %+v", st)
	}
	u := update(15, "")
	u.CallbackData = plus
	run(t, s, u)
	if savedState(t, s, m).Selection.Quantity != 12 {
		t.Fatal("replayed update changed quantity")
	}
	u = update(16, "")
	u.CallbackData = oldConfirm
	run(t, s, u)
	if b.creates != 0 {
		t.Fatal("old confirmation created new selection")
	}
	u = update(14, "")
	u.CallbackData = plus
	if len(run(t, s, u)) != 0 || savedState(t, s, m).Selection.Quantity != 12 {
		t.Fatal("older update replayed")
	}
}
func TestCommandPreservedPanelStampEpochAndEscaping(t *testing.T) {
	s, m, b := setup()
	s.d.Identity = &generationIdentity{backend: b, generation: "g:7"}
	s.d.Content = htmlContent{}
	u := update(1, "/start")
	u.MessageID = 42
	out := run(t, s, u)
	if len(out) != 1 || out[0].Purpose != "panel" || out[0].IdentityStamp != "g:7" || out[0].OwnerUserID != 7 {
		t.Fatal(out)
	}
	panel := out[0]
	if panel.ParseMode != "HTML" || !panel.ReplacePanel || !strings.Contains(panel.Text, "&lt;Welcome&gt;") {
		t.Fatal(panel)
	}
	first := savedState(t, s, m)
	run(t, s, update(2, "/start"))
	if savedState(t, s, m).PanelEpoch == first.PanelEpoch {
		t.Fatal("start reused physical panel epoch")
	}
}

func TestCommandsNeverScheduleUserMessageDeletion(t *testing.T) {
	for _, command := range []string{"/start", "/start referral", "/start@shopbot", "  /start@shopbot referral  ", "/help", "/language", "/back", "/cancel"} {
		t.Run(command, func(t *testing.T) {
			s, _, _ := setup()
			for id := int64(1); id <= 2; id++ {
				u := update(id, command)
				u.MessageID = 40 + id
				out := run(t, s, u)
				if len(out) != 1 || out[0].Purpose != "panel" {
					t.Fatalf("command must produce only one panel, not user cleanup: %+v", out)
				}
				replayed := run(t, s, u)
				if len(replayed) != 1 || replayed[0].Purpose != "panel" || replayed[0].PanelEpoch != out[0].PanelEpoch || replayed[0].PanelRevision != out[0].PanelRevision {
					t.Fatal("command replay changed the panel or added cleanup")
				}
			}
		})
	}
}

func TestOrdinaryTextNeverSchedulesCleanup(t *testing.T) {
	for _, input := range []string{"你好", "2", "buyer@example.com", "123456"} {
		t.Run(input, func(t *testing.T) {
			s, _, _ := setup()
			u := update(1, input)
			u.MessageID = 42
			for _, message := range run(t, s, u) {
				if message.Purpose == "cleanup" {
					t.Fatalf("ordinary text must be preserved: %+v", message)
				}
			}
		})
	}
}

func TestLegacyBindingInputsStillScheduleCleanup(t *testing.T) {
	for _, step := range []string{"email", "code"} {
		t.Run(step, func(t *testing.T) {
			s, m, b := setup()
			s.d.Identity = &generationIdentity{backend: b, generation: "g:7"}
			run(t, s, update(1, "/start"))
			st := savedState(t, s, m)
			st.Step, st.Email = step, "buyer@example.com"
			setSavedState(t, s, m, st)
			input := "buyer@example.com"
			if step == "code" {
				input = "123456"
			}
			u := update(2, input)
			u.MessageID = 42
			out := run(t, s, u)
			if len(out) != 2 || out[0].Purpose != "cleanup" || out[0].Operation != "delete" || out[0].TargetMessageID != 42 || out[0].IdentityStamp != "g:7" || out[0].OwnerUserID != 7 {
				t.Fatalf("legacy binding cleanup missing or unauthorized: %+v", out)
			}
		})
	}
}

type htmlContent struct{}

func (htmlContent) Content(context.Context, c.Actor) (c.Content, error) {
	return c.Content{WelcomeEnabled: true, Welcome: "<Welcome> & hello"}, nil
}
func TestQuantityBoundsAndDetailsPreserveSelection(t *testing.T) {
	zero := 0
	three := 3
	p := &c.Product{Available: true, Min: 5, Max: 100, MaxQuantity: &three}
	if _, _, ok := quantityBounds(p, 0); ok {
		t.Fatal("minimum greater than stock buyable")
	}
	p.MaxQuantity = &zero
	if _, _, ok := quantityBounds(p, 0); ok {
		t.Fatal("zero stock buyable")
	}
	p.MaxQuantity = nil
	p.Min = 1
	if _, hi, ok := quantityBounds(p, 0); !ok || hi != 100 {
		t.Fatal("hidden stock treated as zero")
	}
	tiers := quantityTiers(2, 10, false)
	if len(tiers) != 3 || tiers[0] != 2 || tiers[2] != 10 {
		t.Fatal(tiers)
	}
	s, m, _ := setup()
	s.d.Catalog = displayCatalog{product: c.Product{ID: 2, Title: "<商品>", Available: true, Min: 1, Max: 100, Image: "/uploads/test.png", Description: strings.Repeat("描述<&", 2000)}}
	out := quoteFlow(t, s)
	before := savedState(t, s, m)
	if out[0].PhotoURL != "/uploads/test.png" || !strings.Contains(out[0].Text, "&lt;商品&gt;") {
		t.Fatal(out)
	}
	out = click(t, s, 6, out, "商品详情")
	if out[0].PhotoURL != "" || len([]rune(out[0].Text)) > 16000 {
		t.Fatal("details did not become bounded text")
	}
	out = click(t, s, 7, out, text("zh-CN", "nav_back"))
	after := savedState(t, s, m)
	if after.Selection != before.Selection || after.Operation != before.Operation || out[0].PhotoURL == "" {
		t.Fatal("details lost selection")
	}
}

type mutableOrders struct {
	*backend
	order    c.Order
	cancels  int
	previews int
}

func (b *mutableOrders) Detail(_ context.Context, _ c.Actor, id, owner uint) (*c.Order, error) {
	o := b.order
	o.ID = id
	o.UserID = owner
	return &o, nil
}
func (b *mutableOrders) Cancel(_ context.Context, a c.Actor, id uint) error {
	if a.UserID != b.order.UserID {
		return c.ErrDenied
	}
	b.cancels++
	b.order.Pending = false
	b.order.Status = "cancelled"
	return nil
}
func (b *mutableOrders) Preview(ctx context.Context, a c.Actor, s c.Selection) (*c.Quote, error) {
	b.previews++
	return b.backend.Preview(ctx, a, s)
}
func TestCancellationRequiresSecondClickAndRebuyPreviews(t *testing.T) {
	s, _, b := setup()
	orders := &mutableOrders{backend: b, order: c.Order{ID: 8, UserID: 7, Number: "ORDER", Pending: true, Status: "pending_payment", Items: []c.OrderItem{{ProductID: 2, Quantity: 2}}}}
	s.d.Orders = orders
	out := quoteFlow(t, s)
	out = click(t, s, 6, out, "确认下单")
	out = click(t, s, 7, out, "取消订单")
	if orders.cancels != 0 || !strings.Contains(out[0].Text, "旧二维码") {
		t.Fatal("cancel missing confirmation risk")
	}
	out = click(t, s, 8, out, "确认取消")
	if orders.cancels != 1 {
		t.Fatal("not cancelled")
	}
	before := orders.previews
	out = click(t, s, 9, out, "重新购买")
	button(t, out, "确认下单")
	if orders.previews != before+1 {
		t.Fatal("rebuy skipped quote")
	}
}
func TestDeliveryExplicitDeduplicatedAndLongDocument(t *testing.T) {
	s, _, b := setup()
	orders := &mutableOrders{backend: b, order: c.Order{ID: 8, UserID: 7, Number: "ORDER", Status: "completed", Delivered: []string{strings.Repeat("secret", 700)}}}
	s.d.Orders = orders
	out := run(t, s, update(1, "/start"))
	out = click(t, s, 2, out, "📦 我的订单")
	out = click(t, s, 3, out, "ORDER · ")
	if len(out) != 1 || strings.Contains(out[0].Text, "secret") {
		t.Fatal("detail leaked delivery")
	}
	out = click(t, s, 4, out, "重新发送交付内容")
	count := 0
	for _, msg := range out {
		if msg.Purpose == "delivery" {
			count++
			if !msg.ForceDocument || msg.OwnerUserID != 7 {
				t.Fatal(msg)
			}
		}
	}
	if count != 1 {
		t.Fatal("no explicit document")
	}
	out = click(t, s, 5, out, "重新发送交付内容")
	for _, msg := range out {
		if msg.Purpose == "delivery" {
			t.Fatal("duplicate resend")
		}
	}
}

type mixedPayments struct {
	*backend
	channels []c.Channel
	paid     []uint
}

func (p *mixedPayments) Channels(context.Context, c.Actor, uint) ([]c.Channel, error) {
	return p.channels, nil
}
func (p *mixedPayments) Pay(_ context.Context, _ c.Actor, _ uint, ch uint, _ string) (*c.Payment, error) {
	p.paid = append(p.paid, ch)
	return &c.Payment{PayURL: "https://pay.example/checkout"}, nil
}
func TestWalletIsExplicitEvenWhenNonzeroID(t *testing.T) {
	s, _, b := setup()
	p := &mixedPayments{backend: b, channels: []c.Channel{{ID: 9, Name: "Wallet", Wallet: true}, {ID: 0, Name: "External"}}}
	s.d.Payments = p
	out := quoteFlow(t, s)
	out = click(t, s, 6, out, "确认下单")
	if len(p.paid) != 1 || p.paid[0] != 0 {
		t.Fatal("wallet auto charged or ID zero treated as wallet")
	}
	label := ""
	for _, row := range out[0].Buttons {
		for _, btn := range row {
			if strings.HasPrefix(btn.Text, "余额支付") {
				label = btn.Text
			}
		}
	}
	if label == "" {
		t.Fatal("wallet explicit button absent")
	}
	click(t, s, 7, out, label)
	if len(p.paid) != 2 || p.paid[1] != 9 {
		t.Fatal("explicit wallet was not used")
	}
}

type staticContent c.Content

func (s staticContent) Content(context.Context, c.Actor) (c.Content, error) { return c.Content(s), nil }

func TestWelcomeDisabledKeepsMenuAndSkipsDefaultCopy(t *testing.T) {
	s, _, _ := setup()
	s.d.Content = staticContent{WelcomeEnabled: false, HelpEnabled: false, Menu: []c.MenuItem{{Action: "catalog", Label: "Buy"}, {Action: "help", Label: "Hidden help"}}}
	out := run(t, s, update(1, "/start"))
	if len(out) != 1 || strings.Contains(out[0].Text, "欢迎光临") || out[0].PhotoURL != "" {
		t.Fatalf("welcome disabled: %+v", out)
	}
	for _, row := range out[0].Buttons {
		for _, btn := range row {
			if btn.Text == "Hidden help" {
				t.Fatal("closed help remained on home")
			}
		}
	}
	out = run(t, s, update(2, "/help"))
	if len(out) != 1 || !strings.Contains(out[0].Text, "帮助中心已关闭") {
		t.Fatalf("help closed: %+v", out)
	}
}

func TestHelpListsItemsInsteadOfMergedBodies(t *testing.T) {
	s, _, _ := setup()
	s.d.Content = staticContent{
		WelcomeEnabled: true, HelpEnabled: true, CenterHint: "Topics", SupportURL: "https://support.example/help",
		HelpItems: []c.HelpItem{{Key: "pay", Summary: "Payment FAQ", Title: "How to pay", Body: "Scan the QR", ShowSupport: true}},
		Menu:      []c.MenuItem{{Action: "help", Label: "Help"}},
	}
	out := run(t, s, update(1, "/help"))
	if len(out) != 1 || !strings.Contains(out[0].Text, "Topics") || strings.Contains(out[0].Text, "Scan the QR") {
		t.Fatalf("help list leaked bodies: %+v", out)
	}
	out = click(t, s, 2, out, "Payment FAQ")
	if len(out) != 1 || !strings.Contains(out[0].Text, "Scan the QR") {
		t.Fatalf("help detail missing: %+v", out)
	}
	found := false
	for _, row := range out[0].Buttons {
		for _, btn := range row {
			if btn.URL == "https://support.example/help" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("support link missing")
	}
}

func TestOrderEventRefreshDoesNotNavigateAndCASFences(t *testing.T) {
	s, m, _ := setup()
	out := quoteFlow(t, s)
	out = click(t, s, 6, out, "确认下单")
	refreshed, e := s.RefreshOrderPanel(context.Background(), 1, 11, 8)
	if e != nil || len(refreshed) != 1 || refreshed[0].Purpose != "panel" {
		t.Fatalf("refresh: %+v %v", refreshed, e)
	}
	m.fail = true
	if _, e = s.RefreshOrderPanel(context.Background(), 1, 11, 8); !errors.Is(e, rt.ErrConflict) {
		t.Fatal("event refresh bypassed CAS")
	}
	out = click(t, s, 7, refreshed, "🏠 首页")
	_ = out
	if msgs, e := s.RefreshOrderPanel(context.Background(), 1, 11, 8); e != nil || len(msgs) != 0 {
		t.Fatal("event hijacked homepage")
	}
}

type bindingContent struct{ url string }

func (p bindingContent) Content(context.Context, c.Actor) (c.Content, error) {
	return c.Content{BindingURL: p.url}, nil
}

func TestNewBindingUsesWebsiteWithoutSensitiveInputState(t *testing.T) {
	for _, url := range []string{"", "https://shop.example/me/security"} {
		t.Run(url, func(t *testing.T) {
			s, m, _ := setup()
			s.d.Content = bindingContent{url: url}
			out := run(t, s, update(1, "/start"))
			out = click(t, s, 2, out, "👤 账户余额")
			out = click(t, s, 3, out, "绑定已有账号")
			st := savedState(t, s, m)
			if st.Step != "" || st.Email != "" {
				t.Fatal("new binding entered legacy sensitive input")
			}
			found := false
			for _, message := range out {
				for _, row := range message.Buttons {
					for _, b := range row {
						if b.URL == url && url != "" {
							found = true
						}
					}
				}
			}
			if found != (url != "") {
				t.Fatal("binding URL missing or unsafe fallback")
			}
			u := update(4, "buyer@example.com")
			u.MessageID = 44
			for _, message := range run(t, s, u) {
				if message.Purpose == "cleanup" {
					t.Fatal("new binding consumed email as legacy input")
				}
			}
		})
	}
}

func TestBindFailureKeepsEmailAndDeletesCode(t *testing.T) {
	s, m, b := setup()
	s.d.Identity = badCodeIdentity{b}
	run(t, s, update(1, "/start"))
	legacy := savedState(t, s, m)
	legacy.Step = "email"
	setSavedState(t, s, m, legacy)
	run(t, s, update(4, "a@example.com"))
	u := update(5, "123456")
	u.MessageID = 51
	out := run(t, s, u)
	st := savedState(t, s, m)
	if st.Email != "a@example.com" || st.Step != "code" || out[0].Purpose != "cleanup" {
		t.Fatal(st, out)
	}
	button(t, out, "重新发送验证码")
}

type badCodeIdentity struct{ *backend }

func (badCodeIdentity) Bind(context.Context, c.Actor, string, string) (uint, error) {
	return 0, c.ErrDenied
}
func TestOldPhysicalPanelOnlyCleansWithoutBusiness(t *testing.T) {
	s, _, b := setup()
	out := quoteFlow(t, s)
	u := update(6, "")
	u.MessageID = 77
	u.CallbackData = button(t, out, "+")
	out = run(t, s, u)
	u = update(7, "")
	u.MessageID = 66
	u.CallbackData = "s:old:0:no"
	out = run(t, s, u)
	if len(out) != 0 || b.creates != 0 {
		t.Fatal(out)
	}
}
func TestExpiredSessionCannotRecoverCheckout(t *testing.T) {
	s, _, b := setup()
	out := quoteFlow(t, s)
	u := update(6, "")
	u.CallbackData = button(t, out, "确认下单")
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	run(t, s, u)
	if b.creates != 0 {
		t.Fatal("expired checkout performed write")
	}
}
