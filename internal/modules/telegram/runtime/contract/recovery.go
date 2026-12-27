package contract

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	recovery "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
)

// RecoveryFence identifies one immutable recovery owner and the captured old
// configuration/generation. TaskID is the recovery task primary key, not a token.
type RecoveryFence struct {
	BotID, TaskID       uint
	Version, Generation uint64
}

// RecoveryFenceStore is an optional fail-closed recovery capability. BlockRecovery
// persists ownership without changing Enabled, Version or Generation. Same-owner
// retries are idempotent; different owners or snapshots conflict. RecoveryDrained
// returns ErrRecoveryBlocked unless each generation has a real join or a valid
// task-local bot replacement attestation. Lease expiry alone is not proof.
// ReleaseRecovery requires the exact owner and proven drain; it does not enable
// a disabled bot. RecordGenerationExit is runtime-only, AFTER all children/HTTP
// calls join; callers must never manufacture it from an observed stopped state.
type RecoveryFenceStore interface {
	BlockRecovery(context.Context, RecoveryFence) error
	RecoveryDrained(context.Context, RecoveryFence) error
	ReleaseRecovery(context.Context, RecoveryFence) error
	CheckRecovery(context.Context, uint, uint64, uint64) error
	RecordGenerationExit(context.Context, uint, uint64, uint64) error
}

// ErrRecoveryBlocked means recovery cannot yet prove external work is drained.
var ErrRecoveryBlocked = errors.New("telegram recovery blocked: drain not proven")

// BotLeaseKey is shared by runtime admission and administrative stop verification.
// It is keyed by Telegram identity, not the local instance primary key.
func BotLeaseKey(telegramID int64) string {
	return "xmall:telegram:bot:" + strconv.FormatInt(telegramID, 10)
}

// DrainSnapshotRef binds server-computed gaps to the entire immutable preflight.
// Use the task version at attestation, not a later resume checkpoint's version.
func DrainSnapshotRef(fence RecoveryFence, taskVersion uint64, preflight, snapshot, missing string) string {
	h := sha256.New()
	fmt.Fprintf(h, "bot_replace:drain:%d:%d:%d:%d:%d:%s:%x:%s", fence.TaskID, taskVersion, fence.BotID, fence.Version, fence.Generation, preflight, sha256.Sum256([]byte(snapshot)), missing)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// drainOwner reads only the ownership tuple, never the bot's credentials.
type drainOwner struct {
	ID, RecoveryTaskID                                       uint
	TelegramID                                               int64
	Mode                                                     string
	Version, Generation, RecoveryVersion, RecoveryGeneration uint64
}

func (drainOwner) TableName() string { return (d.Instance{}).TableName() }

// UncoveredDrain combines ordered, genuinely joined generations with at most one
// immutable task+bot attestation. read loads a record by its prefilled primary key
// on the caller's connection, leaving it unchanged when absent.
func UncoveredDrain(fence RecoveryFence, joined []uint64, read func(any) error) (string, error) {
	missing := generationGaps(fence.Generation, joined, "")
	if missing == "" || read == nil {
		return missing, nil
	}
	proof := d.DrainAttestation{TaskID: fence.TaskID, BotID: fence.BotID}
	if err := read(&proof); err != nil {
		return missing, err
	}
	if proof.TaskID == 0 || proof.BotID == 0 || proof.TaskID != fence.TaskID || proof.BotID != fence.BotID ||
		proof.ConfigVersion == 0 || proof.ConfigVersion != fence.Version || proof.Generation != fence.Generation ||
		proof.ActorID == 0 || proof.CreatedAt.IsZero() || strings.TrimSpace(proof.Reason) == "" || strings.TrimSpace(proof.EvidenceRef) == "" ||
		strings.TrimSpace(proof.RequestKey) == "" || proof.MissingRanges == "" {
		return missing, nil
	}
	var detail recovery.Detail
	task := &detail.Task
	task.ID = fence.TaskID
	if err := read(task); err != nil {
		return missing, err
	}
	if task.ID != fence.TaskID || task.Kind != "bot_replace" || task.PreflightRef == "" || task.ConfirmedAt == nil || task.ConfirmedAt.IsZero() || task.ConfirmedActorID == 0 ||
		task.ConfirmedVersion == 0 || proof.TaskVersion != task.ConfirmedVersion+1 || proof.TaskVersion > task.Version ||
		proof.SnapshotRef != DrainSnapshotRef(fence, proof.TaskVersion, task.PreflightRef, task.SnapshotJSON, proof.MissingRanges) {
		return missing, nil
	}
	switch task.State {
	case "fencing":
		if proof.TaskVersion != task.Version {
			return missing, nil
		}
	case "switching", "recovering", "needs_review", "partial_failed":
		if task.Version <= proof.TaskVersion {
			return missing, nil
		}
	default:
		return missing, nil
	}
	snapshot := &detail.Snapshot
	if err := json.Unmarshal([]byte(task.SnapshotJSON), snapshot); err != nil {
		return missing, err
	}
	old := RecoveryFence{TaskID: task.ID, BotID: snapshot.Old.BotID, Version: snapshot.ExpectedOld.Config, Generation: snapshot.ExpectedOld.Generation}
	newBot := RecoveryFence{TaskID: task.ID, BotID: snapshot.New.BotID, Version: snapshot.ExpectedNew.Config, Generation: snapshot.ExpectedNew.Generation}
	if (fence != old && fence != newBot) || old.BotID == newBot.BotID || old.BotID == 0 || newBot.BotID == 0 || old.Version == 0 || newBot.Version == 0 ||
		snapshot.Old.TelegramID <= 0 || snapshot.New.TelegramID <= 0 || snapshot.Old.TelegramID == snapshot.New.TelegramID {
		return missing, nil
	}
	// The peer must still be fenced by this same exchange; a detached proof
	// cannot revive a cancelled, released or partially replaced pair.
	for _, side := range []struct {
		fence      RecoveryFence
		telegramID int64
	}{{old, snapshot.Old.TelegramID}, {newBot, snapshot.New.TelegramID}} {
		instance := drainOwner{ID: side.fence.BotID}
		if err := read(&instance); err != nil {
			return missing, err
		}
		if instance.ID != side.fence.BotID || instance.Mode != "internal" || instance.TelegramID != side.telegramID || instance.RecoveryTaskID != task.ID ||
			instance.Version != side.fence.Version || instance.RecoveryVersion != side.fence.Version ||
			instance.Generation != side.fence.Generation || instance.RecoveryGeneration != side.fence.Generation {
			return missing, nil
		}
	}
	return generationGaps(fence.Generation, joined, proof.MissingRanges), nil
}

// generationGaps merges sorted singleton joins and attested intervals. A late
// real join inside an interval is counted once. Work is proportional to evidence,
// not the potentially very large generation number of a legacy bot.
func generationGaps(last uint64, joined []uint64, ranges string) string {
	var gaps strings.Builder
	var through uint64
	gap := func(start, end uint64) {
		if gaps.Len() != 0 {
			gaps.WriteByte(',')
		}
		gaps.WriteString(strconv.FormatUint(start, 10))
		if start != end {
			gaps.WriteByte('-')
			gaps.WriteString(strconv.FormatUint(end, 10))
		}
	}
	cover := func(start, end uint64) {
		if end <= through || end > last {
			return
		}
		if start > through+1 {
			gap(through+1, start-1)
		}
		through = end
	}
	all := joined
	if ranges != "" {
		var previous uint64
		for part := range strings.SplitSeq(ranges, ",") {
			first, final, multi := strings.Cut(part, "-")
			lo, err := strconv.ParseUint(first, 10, 64)
			hi := lo
			if err == nil && multi {
				hi, err = strconv.ParseUint(final, 10, 64)
			}
			if err != nil || lo <= previous || hi < lo || hi > last || (multi && hi == lo) {
				return generationGaps(last, all, "")
			}
			for len(joined) > 0 && joined[0] < lo {
				cover(joined[0], joined[0])
				joined = joined[1:]
			}
			cover(lo, hi)
			previous = hi
		}
	}
	for _, generation := range joined {
		cover(generation, generation)
	}
	if through < last {
		gap(through+1, last)
	}
	return gaps.String()
}

// DeliveryRetry identifies an already proven failed immutable support delivery.
// All values come from trusted business storage, never from an HTTP receipt DTO.
// Callers must atomically commit business authorization and audit with the retry.
type DeliveryRetry struct {
	BotID, DeliveryID                       uint
	Generation                              uint64
	Key, TargetType, Purpose, PayloadCipher string
	ChatID, TelegramUserID                  int64
	// ReplacementPayloadCipher is set only after proven topic deletion; it
	// preserves the original consultation and changes its physical thread only.
	ReplacementPayloadCipher string
	Now                      time.Time
}

// DeliveryRecoveryStore requeues the SAME terminal failed row. Unknown, partial
// observations and active claims are rejected. A proven topic_missing rejection
// permits a transaction-authorized replacement envelope; all other retries retain it.
// No external API is called. Transaction-bound implementations use that connection.
type DeliveryRecoveryStore interface {
	RetryFailedDelivery(context.Context, DeliveryRetry) error
}
