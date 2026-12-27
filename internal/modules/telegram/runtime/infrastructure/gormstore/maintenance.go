package gormstore

import (
	"context"
	"time"

	d "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	"github.com/XManCodeing/XMall/internal/platform/database/dblock"
	"gorm.io/gorm"
)

// Cleanup removes sensitive payloads without removing deduplication tombstones.
// Retained dependencies must be released before their encrypted body is eligible.
func (s *Store) Cleanup(ctx context.Context, botID uint) error {
	db := s.db.WithContext(ctx)
	now := time.Now().UTC()
	weekAgo := now.Add(-7 * 24 * time.Hour)
	eligible := "payload_held = ? AND (payload_retain_until IS NULL OR payload_retain_until <= ?)"
	if err := clearByID(db, &d.Inbox{}, "payload_cipher", func(q *gorm.DB) *gorm.DB {
		return q.Where(eligible, false, now).Where("bot_id = ? AND status = ? AND payload_cipher <> ?", botID, "done", "")
	}); err != nil {
		return err
	}
	if err := s.cleanupSessions(ctx, botID, now); err != nil {
		return err
	}
	// Unknown outcomes are never age-purged. Other terminal rows retain the
	// seven-day floor in addition to any explicit dependency hold or deadline.
	if err := clearByID(db, &d.Delivery{}, "payload_cipher", func(q *gorm.DB) *gorm.DB {
		return q.Where(eligible, false, now).Where("bot_id = ? AND status IN ? AND updated_at < ? AND payload_cipher <> ?", botID, []string{"sent", "failed", "superseded"}, weekAgo, "")
	}); err != nil {
		return err
	}
	return clearByID(db, &d.Inbox{}, "payload_cipher", func(q *gorm.DB) *gorm.DB {
		return q.Where(eligible, false, now).Where("bot_id = ? AND status = ? AND updated_at < ? AND payload_cipher <> ?", botID, "failed", weekAgo, "")
	})
}

// cleanupSessions clears expired session data once no inbox can still replay.
// Inbox chat IDs live only in encrypted payloads. Conservatively retain every
// expired session for this bot while any inbox can still replay. This also
// preserves LegacyInputThrough after a reply/enqueue failure, including failed
// or future unknown states; only done proves consumption has completed.
// Accept takes the same bot lock before inserting, so holding it keeps the
// dependency check valid until commit without locking inbox rows.
func (s *Store) cleanupSessions(ctx context.Context, botID uint, now time.Time) error {
	return dblock.Transaction(ctx, s.db, func(tx *gorm.DB) error {
		if err := lockBot(tx, botID); err != nil {
			return err
		}
		var unfinished int64
		if err := tx.Model(&d.Inbox{}).Where("bot_id = ? AND status <> ?", botID, "done").Count(&unfinished).Error; err != nil || unfinished != 0 {
			return err
		}
		// SaveSession normalizes expiry to UTC. SQLite compares stored timestamp text,
		// so using local wall time here would prematurely erase live callback state.
		return clearByID(tx, &d.Session{}, "data_cipher", func(q *gorm.DB) *gorm.DB {
			return q.Where("bot_id = ? AND expires_at < ? AND data_cipher <> ?", botID, now, "")
		})
	})
}

// clearByID blanks column on matching rows. It finds them without locks, then
// writes each by primary key under the same conditions: a ranged UPDATE would
// lock other bots' rows and gaps in shared indexes.
func clearByID(db *gorm.DB, model any, column string, match func(*gorm.DB) *gorm.DB) error {
	var ids []uint
	if err := match(db.Model(model)).Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if err := match(db.Model(model)).Where("id = ?", id).Update(column, "").Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DeliveryCounts(ctx context.Context, botID uint) (int64, int64, error) {
	var pending, unknown int64
	if err := s.db.WithContext(ctx).Model(&d.Delivery{}).Where("bot_id = ? AND status IN ?", botID, []string{"pending", "retry", "processing"}).Count(&pending).Error; err != nil {
		return 0, 0, err
	}
	err := s.db.WithContext(ctx).Model(&d.Delivery{}).Where("bot_id = ? AND status = ?", botID, "unknown").Count(&unknown).Error
	return pending, unknown, err
}
func (s *Store) RecordSent(ctx context.Context, botID uint, generation uint64) error {
	return s.db.WithContext(ctx).Model(&d.Instance{}).Where("id = ? AND generation = ?", botID, generation).Update("last_sent_at", time.Now()).Error
}
