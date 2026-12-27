package application

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/XManCodeing/XMall/internal/crypto"
	rt "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/shop/contract"
)

// IsDisplayPanel checks the static copy and the actual actions behind live buttons.
// Empty session data is allowed only for inert keyboards verified by the runtime.
func IsDisplayPanel(m rt.Message, session string) bool {
	return isStaticPanel(m, session) || isBrowsePanel(m, session)
}

// isBrowsePanel accepts custom welcome copy and public catalog pages only while the
// live session still holds the identical reply. The page and every button must be
// read-only browsing; orders awaiting payment, quotes and memberships never qualify.
func isBrowsePanel(m rt.Message, session string) bool {
	var saved state
	if session == "" || len(m.Buttons) == 0 || json.Unmarshal([]byte(session), &saved) != nil || saved.Ref == "" ||
		saved.PanelEpoch != m.PanelEpoch || saved.PanelRevision != m.PanelRevision || m.PanelRevision == 0 {
		return false
	}
	page := saved.Current.Kind
	switch page {
	case "home", "catalog", "products", "details", "help", "language":
	default:
		return false
	}
	same := 0
	for _, reply := range saved.Reply {
		if reply.Purpose == "panel" {
			if reply.Text != m.Text || !reflect.DeepEqual(reply.Buttons, m.Buttons) {
				return false
			}
			same++
		}
	}
	if same != 1 {
		return false
	}
	prefix := "s:" + saved.Ref + ":" + strconv.FormatUint(m.PanelRevision, 36) + ":"
	n := 0
	for _, row := range m.Buttons {
		for _, button := range row {
			if button.URL != "" {
				// Administrator-configured menu and support links exist on these pages only.
				if button.Data != "" || (page != "home" && page != "help") {
					return false
				}
				continue
			}
			key := strconv.FormatInt(int64(n), 36)
			a, ok := saved.Actions[key]
			if !ok || button.Data != prefix+key || !browseAction(page, a, button.Style) {
				return false
			}
			n++
		}
	}
	return n == len(saved.Actions)
}

func browseAction(page string, a action, style string) bool {
	if a.Owner != 0 {
		return false
	}
	switch a.Kind {
	case "home", "back", "orders", "account", "memberships", "language":
		return a == action{Kind: a.Kind} && style == ""
	case "catalog":
		return a.ID == 0 && a.Value == "" && (page != "home" || (a.Page == 0 && style == stylePrimary))
	case "help":
		return a.ID == 0 && a.Page == 0 && style == "" && (a.Value == "" || page == "help")
	case "products", "product", "label":
		return page == "catalog" || page == "products"
	case "details":
		return page == "details"
	case "locale":
		return page == "language"
	}
	return false
}

func isStaticPanel(m rt.Message, session string) bool {
	if !staticShopText(m.Text, "welcome", "use_buttons", "help_text", "help_closed", "catalog_empty", "orders_empty", "stale", "failed", "guest_account_required", "identity_unavailable", "account_disabled", "registration_disabled") {
		return false
	}
	if len(m.Buttons) == 0 {
		return true
	}
	if len(m.Buttons[0]) == 0 || m.PanelRevision == 0 {
		return false
	}
	parts := strings.Split(m.Buttons[0][0].Data, ":")
	if len(parts) != 4 || len(parts[1]) != 24 {
		return false
	}
	ref := parts[1]
	if _, err := hex.DecodeString(ref); err != nil {
		return false
	}
	if session == "" {
		return legacyNavigation(m, ref)
	}
	var saved struct {
		PanelEpoch, Ref string
		PanelRevision   uint64
		Actions         map[string]action
	}
	if json.Unmarshal([]byte(session), &saved) != nil || saved.PanelEpoch != m.PanelEpoch || saved.PanelRevision != m.PanelRevision || saved.Ref != ref {
		return false
	}
	prefix := "s:" + ref + ":" + strconv.FormatUint(m.PanelRevision, 36) + ":"
	n := 0
	for _, row := range m.Buttons {
		if len(row) == 0 {
			return false
		}
		for _, button := range row {
			key := strconv.FormatInt(int64(n), 36)
			a := saved.Actions[key]
			if button.URL != "" || button.Data != prefix+key || a != (action{Kind: a.Kind}) {
				return false
			}
			label, style := a.Kind, ""
			switch a.Kind {
			case "catalog":
				style = stylePrimary
			case "orders", "account", "memberships", "language", "help":
			case "home":
				label = "back"
			case "back":
				label = "nav_back"
			default:
				return false
			}
			if button.Style != style || !staticShopText(button.Text, label) {
				return false
			}
			n++
		}
	}
	return n == len(saved.Actions)
}

// Expired or superseded sessions lack an action map. Reproduce only the exact
// built-in home and back keyboards, including ordering, styles and callback keys.
func legacyNavigation(m rt.Message, ref string) bool {
	for _, locale := range []string{"zh-CN", "zh-TW", "en-US"} {
		v := view{state: &state{Ref: ref, PanelRevision: m.PanelRevision - 1}, actor: c.Actor{Locale: locale}}
		switch m.Text {
		case text(locale, "welcome"), text(locale, "use_buttons"):
			v.homeMenu()
		case text(locale, "help_text"), text(locale, "help_closed"), text(locale, "failed"), text(locale, "guest_account_required"):
			v.homeButton()
		default:
			continue
		}
		if reflect.DeepEqual(v.panel().Buttons, m.Buttons) {
			return true
		}
	}
	return false
}

func staticShopText(value string, keys ...string) bool {
	for _, key := range keys {
		for _, label := range texts[key] {
			if value != "" && value == label {
				return true
			}
		}
	}
	return false
}

// AuthorizePublicReply validates a public capability against its exact encrypted reply.
// Neither contact ownership nor owner zero can authorize a private message.
func (s *Service) AuthorizePublicReply(ctx context.Context, bot uint, message rt.Message) error {
	if message.PanelCleanup != nil {
		return c.ErrDenied
	}
	ref := message.PublicReply
	if ref == nil || bot == 0 || ref.BotID != bot || ref.TelegramID <= 0 || message.ChatID != ref.TelegramID || ref.Generation == "" || !ref.ExpiresAt.After(s.now()) {
		return c.ErrDenied
	}
	if message.TargetType != rt.TargetShopPrivate || message.OwnerUserID != 0 || message.IdentityStamp != "" || message.InviteDelivery != nil || message.ReminderDelivery != nil || message.Transfer != nil || message.ThreadID != 0 || message.BusinessRef != "" {
		return c.ErrDenied
	}
	if message.Purpose != "panel" && message.Purpose != "public_notice" {
		return c.ErrDenied
	}
	row, err := s.d.Store.GetSession(ctx, bot, ref.TelegramID, ref.TelegramID)
	if err != nil {
		return err
	}
	if row == nil || !row.ExpiresAt.After(s.now()) {
		return c.ErrDenied
	}
	plain, err := crypto.Decrypt(s.key, row.DataCipher)
	if err != nil {
		return err
	}
	var saved state
	if err := json.Unmarshal([]byte(plain), &saved); err != nil {
		return err
	}
	if saved.UserID != 0 || saved.PublicGeneration != ref.Generation {
		return c.ErrDenied
	}
	uid, err := s.d.Identity.Resolve(ctx, c.Actor{BotID: bot, TelegramID: ref.TelegramID}, false)
	if saved.IdentityFailure == "identity_unavailable" {
		if !errors.Is(err, c.ErrDenied) {
			return c.ErrDenied
		}
	} else if saved.IdentityFailure == "account_disabled" {
		if !errors.Is(err, c.ErrAccountDisabled) {
			return c.ErrDenied
		}
	} else if err != nil {
		return err
	} else if uid != 0 {
		return c.ErrDenied
	}
	actual, err := json.Marshal(message)
	if err != nil {
		return err
	}
	for _, expected := range saved.Reply {
		encoded, err := json.Marshal(expected)
		if err != nil {
			return err
		}
		if bytes.Equal(encoded, actual) {
			return nil
		}
	}
	return c.ErrDenied
}
