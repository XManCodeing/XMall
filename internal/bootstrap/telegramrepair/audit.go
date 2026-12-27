// Package telegramrepair persists task-local recovery decisions on the caller's transaction.
package telegramrepair

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"

	log "github.com/XManCodeing/XMall/internal/modules/auditlog/domain"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	tasks "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/infrastructure/gormstore"
	"github.com/XManCodeing/XMall/internal/shared/jsonmap"
	"gorm.io/gorm"
)

var reference = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,128}$`)

// Valid requires real operator intent. Request keys are scoped to a single recovery task.
func Valid(in c.RepairInput) bool {
	return in.ExpectedVersion > 0 && in.ExpectedVersion < 1<<63 && reference.MatchString(in.RequestKey) &&
		reference.MatchString(in.EvidenceRef) && reference.MatchString(in.SnapshotRef) &&
		strings.TrimSpace(in.Reason) != "" && len(in.Reason) <= 512
}

func requestID(task uint, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("bot_replace:%d:%s", task, key))))
}

func object(task, id uint, action string) string {
	return fmt.Sprintf("bot_replace:%d:%s:%d", task, action, id)
}

func taskRef(task d.Task) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(task.SnapshotJSON)))
}

// Replay is called under the parent lock. Reusing a key for another operator, object or intent is a conflict.
func Replay(tx *gorm.DB, detail *c.Detail, actor uint, action string, id uint, in c.RepairInput) (bool, error) {
	var rows []log.AuthzAuditLog
	if err := tx.Where("request_id = ?", requestID(detail.Task.ID, in.RequestKey)).Limit(2).Find(&rows).Error; err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	r := rows[0]
	if len(rows) != 1 || r.OperatorAdminID != actor || r.Action != action || r.Object != object(detail.Task.ID, id, action) ||
		r.DetailJSON["request_key"] != in.RequestKey || r.DetailJSON["reason"] != in.Reason || r.DetailJSON["evidence_ref"] != in.EvidenceRef ||
		!matches(r, detail, id, action, in.SnapshotRef) {
		return false, c.ErrConflict
	}
	return true, nil
}

// Record must not use the best-effort AuthzService.Record. No external connection or fallback is allowed.
func Record(tx *gorm.DB, detail *c.Detail, actor uint, action string, id uint, in c.RepairInput) error {
	if tx == nil || tx.Statement == nil || detail == nil || actor == 0 || id == 0 || !Valid(in) || detail.Task.Version != in.ExpectedVersion ||
		detail.Task.Kind != d.BotReplace || detail.Task.State != d.Recovering || detail.Task.ConfirmedAt == nil || detail.Task.ID == 0 ||
		detail.Task.SnapshotJSON == "" || detail.Snapshot.Old.BotID == 0 || detail.Snapshot.New.BotID == 0 || detail.Snapshot.Old.BotID == detail.Snapshot.New.BotID {
		return c.ErrInvalid
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return c.ErrInvalid
	}
	var operator struct{ Username string }
	if err := tx.Table("admins").Select("username").Where("id = ? AND deleted_at IS NULL", actor).Take(&operator).Error; err != nil {
		return err
	}
	if strings.TrimSpace(operator.Username) == "" {
		return c.ErrInvalid
	}
	state := "unknown"
	switch action {
	case "archive_support":
		if id != in.SessionID {
			return c.ErrInvalid
		}
		var session struct{ State string }
		if err := tx.Table("telegram_support_sessions").Select("state").Where("id = ? AND bot_id = ?", id, detail.Snapshot.Old.BotID).Take(&session).Error; err != nil {
			return err
		}
		state = session.State
	case "waive_panel", "supersede_panel":
		if id != in.DeliveryID {
			return c.ErrInvalid
		}
		if action == "supersede_panel" {
			state = "pending"
		}
	default:
		return c.ErrInvalid
	}
	if strings.TrimSpace(state) == "" {
		return c.ErrInvalid
	}
	row := log.AuthzAuditLog{
		OperatorAdminID: actor, OperatorUsername: operator.Username, Action: action, Method: "POST",
		Object: object(detail.Task.ID, id, action), RequestID: requestID(detail.Task.ID, in.RequestKey), CreatedAt: time.Now().UTC(),
		DetailJSON: jsonmap.JSON{
			"task_id": fmt.Sprint(detail.Task.ID), "task_version": fmt.Sprint(in.ExpectedVersion), "task_snapshot": taskRef(detail.Task),
			"old_bot_id": fmt.Sprint(detail.Snapshot.Old.BotID), "new_bot_id": fmt.Sprint(detail.Snapshot.New.BotID),
			"object_id": fmt.Sprint(id), "snapshot_ref": in.SnapshotRef, "original_state": state,
			"request_key": in.RequestKey, "reason": in.Reason, "evidence_ref": in.EvidenceRef,
		},
	}
	result := tx.Create(&row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 || row.ID == 0 {
		return c.ErrConflict
	}
	ok, err := Replay(tx, detail, actor, action, id, in)
	if err != nil {
		return err
	}
	if !ok {
		return c.ErrConflict
	}
	return nil
}

func matches(row log.AuthzAuditLog, detail *c.Detail, id uint, action, snapshotRef string) bool {
	data := row.DetailJSON
	key, _ := data["request_key"].(string)
	reason, _ := data["reason"].(string)
	evidence, _ := data["evidence_ref"].(string)
	state, _ := data["original_state"].(string)
	validState := (action == "waive_panel" && state == "unknown") || (action == "archive_support" && (state == "closed" || state == "open" || state == "waiting_verification")) || (action == "supersede_panel" && state == "pending")
	return validState && row.ID != 0 && row.Method == "POST" && row.OperatorAdminID != 0 && strings.TrimSpace(row.OperatorUsername) != "" && !row.CreatedAt.IsZero() &&
		row.Action == action && row.Object == object(detail.Task.ID, id, action) && row.RequestID == requestID(detail.Task.ID, key) &&
		data["object_id"] == fmt.Sprint(id) && data["snapshot_ref"] == snapshotRef && data["task_id"] == fmt.Sprint(detail.Task.ID) &&
		data["old_bot_id"] == fmt.Sprint(detail.Snapshot.Old.BotID) && data["new_bot_id"] == fmt.Sprint(detail.Snapshot.New.BotID) &&
		data["task_version"] == fmt.Sprint(detail.Task.Version) && data["task_snapshot"] == taskRef(detail.Task) &&
		Valid(c.RepairInput{RequestKey: key, Reason: reason, EvidenceRef: evidence, SnapshotRef: snapshotRef, ExpectedVersion: detail.Task.Version})
}

// Accepted never grants a cross-task or cross-snapshot exemption, even for the same delivery.
func Accepted(tx *gorm.DB, taskID uint, oldBotID uint, newBotID uint, action string, id uint, snapshotRef string) (bool, error) {
	if tx == nil || taskID == 0 || oldBotID == 0 || newBotID == 0 || oldBotID == newBotID || id == 0 || snapshotRef == "" || (action != "archive_support" && action != "waive_panel") {
		return false, c.ErrInvalid
	}
	var rows []log.AuthzAuditLog
	if err := tx.Where("action = ? AND object = ?", action, object(taskID, id, action)).Order("id DESC").Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return false, err
	}
	detail, err := tasks.New(tx).Get(tx.Statement.Context, taskID)
	if err != nil {
		return false, err
	}
	return detail.Task.Kind == d.BotReplace && detail.Task.State == d.Recovering && detail.Task.ConfirmedAt != nil &&
		detail.Snapshot.Old.BotID == oldBotID && detail.Snapshot.New.BotID == newBotID && matches(rows[0], detail, id, action, snapshotRef), nil
}
