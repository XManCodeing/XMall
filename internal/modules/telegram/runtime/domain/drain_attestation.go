package domain

import "time"

// DrainAttestation records an administrator's independent stop evidence for the
// exact gaps of one frozen bot. It is not a supervisor join or a delivery receipt.
type DrainAttestation struct {
	TaskID        uint      `gorm:"primaryKey;autoIncrement:false;not null"`
	BotID         uint      `gorm:"primaryKey;autoIncrement:false;not null"`
	ConfigVersion uint64    `gorm:"not null"`
	Generation    uint64    `gorm:"not null"`
	MissingRanges string    `gorm:"type:text;not null"`
	TaskVersion   uint64    `gorm:"not null"`
	SnapshotRef   string    `gorm:"size:64;not null"`
	RequestKey    string    `gorm:"size:128;not null;uniqueIndex:uidx_bot_drain_request"`
	ActorID       uint      `gorm:"not null"`
	Reason        string    `gorm:"size:512;not null"`
	EvidenceRef   string    `gorm:"size:512;not null"`
	CreatedAt     time.Time `gorm:"not null"`
}

func (DrainAttestation) TableName() string { return "telegram_bot_drain_attestations" }
