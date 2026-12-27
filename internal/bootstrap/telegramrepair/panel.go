package telegramrepair

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	runtimeapp "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/application"
	rd "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	shop "github.com/XManCodeing/XMall/internal/modules/telegram/shop/application"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// panelSnapshot binds the delivery and the session that resolves its opaque button keys.
// Callers processing a decision hold the parent and delivery locks before this read.
func panelSnapshot(tx *gorm.DB, row *rd.Delivery, lock bool) (*rd.Session, string, error) {
	var session rd.Session
	query := tx.Select("id, bot_id, telegram_user_id, chat_id, version, panel_epoch, panel_revision, data_cipher, expires_at").
		Where("bot_id = ? AND telegram_user_id = ? AND chat_id = ?", row.BotID, row.TelegramUserID, row.ChatID)
	if lock {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Limit(1).Find(&session).Error; err != nil {
		return nil, "", err
	}
	// Include private fields omitted from the public Delivery JSON as well.
	data, err := json.Marshal([]any{row, row.TelegramUserID, row.UserID, row.PayloadCipher, row.PayloadHeld,
		row.PayloadRetainUntil, row.ClaimedUntil, row.Claim, row.PanelEpoch, row.PanelRevision,
		row.TargetMessageID, row.PreviousMessageID, row.MessageKind, row.ReceiptClaim,
		session.ID, session.Version, session.PanelEpoch, session.PanelRevision, session.DataCipher, session.ExpiresAt})
	if err != nil {
		return nil, "", err
	}
	return &session, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func scopedPanel(tx *gorm.DB, oldBot, newBot, id uint) (*rd.Delivery, error) {
	var row rd.Delivery
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND bot_id IN ? AND purpose = ? AND status = ?", id, []uint{oldBot, newBot}, "panel", "unknown")
	if err := query.Take(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, c.ErrStale
		}
		return nil, err
	}
	return &row, nil
}

// PanelAccepted verifies the exact ciphertext and envelope already classified at disposition.
// It is injected into cross-Bot membership scans only, never same-Bot group recovery.
func PanelAccepted(tx *gorm.DB, task, oldBot, newBot, delivery uint) (bool, error) {
	row, err := scopedPanel(tx, oldBot, newBot, delivery)
	if err != nil {
		return false, err
	}
	_, ref, err := panelSnapshot(tx, row, true)
	if err != nil {
		return false, err
	}
	return Accepted(tx, task, oldBot, newBot, "waive_panel", delivery, ref)
}

// PanelItems returns one sanitized item per delivery, not one per membership target.
func PanelItems(db *gorm.DB, detail *c.Detail, manager *runtimeapp.Manager) ([]c.RepairItem, error) {
	oldBot, newBot := detail.Snapshot.Old.BotID, detail.Snapshot.New.BotID
	var items []c.RepairItem
	var after uint
	for {
		var rows []rd.Delivery
		if err := db.Where("id > ? AND bot_id IN ? AND purpose = ? AND status NOT IN ?", after, []uint{oldBot, newBot}, "panel", []string{"failed", "sent", "superseded"}).Order("id").Limit(50).Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			row := &rows[i]
			after = row.ID
			item := c.RepairItem{Kind: "panel", ID: row.ID, BotID: row.BotID}
			if row.Status != "unknown" || row.Claim != "" || row.ClaimedUntil != nil {
				item.Blocker = "delivery_pending"
				items = append(items, item)
				continue
			}
			session, ref, err := panelSnapshot(db, row, false)
			if err != nil {
				return nil, err
			}
			if !manager.DisplayPanel(row, session, shop.IsDisplayPanel) {
				item.Blocker = "not_display_only"
			} else {
				item.SnapshotRef = ref
				ok, err := Accepted(db, detail.Task.ID, oldBot, newBot, "waive_panel", row.ID, ref)
				if err != nil {
					return nil, err
				}
				if ok {
					continue
				}
			}
			items = append(items, item)
		}
		if len(rows) < 50 {
			return items, nil
		}
	}
}

// WaivePanel is called under the authorized, drained parent lock. Never change the send result.
func WaivePanel(tx *gorm.DB, detail *c.Detail, manager *runtimeapp.Manager, actor uint, input c.RepairInput) error {
	oldBot, newBot := detail.Snapshot.Old.BotID, detail.Snapshot.New.BotID
	row, err := scopedPanel(tx, oldBot, newBot, input.DeliveryID)
	if err != nil {
		return err
	}
	session, ref, err := panelSnapshot(tx, row, true)
	if err != nil {
		return err
	}
	if ref != input.SnapshotRef || !manager.DisplayPanel(row, session, shop.IsDisplayPanel) {
		return c.ErrStale
	}
	accepted, err := Accepted(tx, detail.Task.ID, oldBot, newBot, "waive_panel", row.ID, input.SnapshotRef)
	if err != nil {
		return err
	}
	if accepted {
		return c.ErrConflict
	}
	return Record(tx, detail, actor, "waive_panel", row.ID, input)
}

// QuarantineAbandoned applies the runtime's own lease-expiry rule after a proven
// drain: a crashed worker cannot return, and a fenced Bot never claims again. The
// panel becomes unknown, never sent or resendable, so it can be reviewed.
func QuarantineAbandoned(tx *gorm.DB, detail *c.Detail) error {
	bots := []uint{detail.Snapshot.Old.BotID, detail.Snapshot.New.BotID}
	return tx.Model(&rd.Delivery{}).Where("bot_id IN ? AND purpose = ?", bots, "panel").
		Where("(status = ? AND (claimed_until IS NULL OR claimed_until <= ?)) OR (status = ? AND claim = '' AND claimed_until IS NULL)", "processing", time.Now().UTC(), "retry").
		Updates(map[string]any{"status": "unknown", "claim": "", "claimed_until": nil, "last_error": "delivery outcome unknown"}).Error
}

// SupersedeExpired requires the exact expired session, zero attempts and no claims.
// Only unattempted pending panels are eligible, never an unknown send.
func SupersedeExpired(tx *gorm.DB, detail *c.Detail, manager *runtimeapp.Manager, actor uint) error {
	now := time.Now().UTC()
	bots := []uint{detail.Snapshot.Old.BotID, detail.Snapshot.New.BotID}
	var after uint
	for {
		var rows []rd.Delivery
		query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id > ? AND bot_id IN ? AND purpose = ? AND status = ? AND attempts = 0 AND claim = ? AND claimed_until IS NULL", after, bots, "panel", "pending", "")
		if err := query.Order("id").Limit(50).Find(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			row := &rows[i]
			after = row.ID
			session, ref, err := panelSnapshot(tx, row, true)
			if err != nil {
				return err
			}
			if session.ID == 0 || session.PanelEpoch != row.PanelEpoch || session.PanelRevision != row.PanelRevision ||
				session.ExpiresAt.IsZero() || session.ExpiresAt.After(now) || !manager.DisplayPanel(row, session, shop.IsDisplayPanel) {
				continue
			}
			input := c.RepairInput{ExpectedVersion: detail.Task.Version, DeliveryID: row.ID, SnapshotRef: ref, RequestKey: fmt.Sprintf("expired:%d", row.ID), Reason: "expired_unsent_display", EvidenceRef: fmt.Sprintf("session:%d", session.ID)}
			if err := Record(tx, detail, actor, "supersede_panel", row.ID, input); err != nil {
				return err
			}
			updated := tx.Model(row).Where("status = ? AND attempts = 0 AND claim = ? AND claimed_until IS NULL", "pending", "").Update("status", "superseded")
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return c.ErrStale
			}
		}
		if len(rows) < 50 {
			return nil
		}
	}
}
