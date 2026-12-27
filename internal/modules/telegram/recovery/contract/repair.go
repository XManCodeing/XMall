package contract

import "context"

// RepairItem identifies one reviewable object. Never expose message text, tokens or encrypted payloads.
type RepairItem struct {
	Kind        string `json:"kind"`
	ID          uint   `json:"id,string"`
	BotID       uint   `json:"bot_id,string"`
	SnapshotRef string `json:"snapshot_ref"`
	Blocker     string `json:"blocker"`
	Detail      string `json:"detail"`
}

// RepairInput only describes administrator intent. Actor and action come from the authenticated route.
type RepairInput struct {
	ExpectedVersion uint64 `json:"expected_version,string"`
	RequestKey      string `json:"request_key"`
	SnapshotRef     string `json:"snapshot_ref"`
	Reason          string `json:"reason"`
	EvidenceRef     string `json:"evidence_ref"`
	BotID           uint   `json:"bot_id,string,omitempty"`
	SessionID       uint   `json:"session_id,string,omitempty"`
	DeliveryID      uint   `json:"delivery_id,string,omitempty"`
}

// RepairManagement is deliberately separate from normal recovery execution and its resume permission.
type RepairManagement interface {
	RepairItems(ctx context.Context, taskID, actor uint) ([]RepairItem, error)
	Repair(ctx context.Context, taskID, actor uint, action string, input RepairInput) error
}
