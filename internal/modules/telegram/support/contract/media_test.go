package contract

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	r "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/contract"
)

func TestQueuedTransfersIgnoreLegacyProtection(t *testing.T) {
	contents := []r.TransferContent{{Kind: "text", Text: "hello"}}
	for _, current := range []r.Message{
		TransferEnvelope(r.TargetSupportGroup, "support:ready:1:2", "support_ready", -100, 20, 1, 0, contents),
		TransferEnvelope(r.TargetSupportPrivate, "support:reply:1", "support_reply", 42, 0, 1, 0, contents),
	} {
		raw, err := json.Marshal(current)
		if err != nil || strings.Contains(string(raw), `"protect_content"`) {
			t.Fatalf("unexpected transfer payload: %s (%v)", raw, err)
		}
		legacy := strings.Replace(string(raw), `"transfer":{`, `"transfer":{"protect_content":true,`, 1)
		var queued r.Message
		if legacy == string(raw) || json.Unmarshal([]byte(legacy), &queued) != nil || !ValidTransferEnvelope(queued) || !reflect.DeepEqual(queued, current) {
			t.Fatalf("legacy %s no longer matches the rebuilt envelope", current.Purpose)
		}
	}
}

func TestReadyTransferPreservesOriginalAndRejectsProtectedSources(t *testing.T) {
	source := r.Update{ChatID: 42, MessageID: 10, MessageKind: "photo", Caption: "caption", CaptionEntities: []r.MessageEntity{{Type: "bold", Offset: 0, Length: 2}}, Media: []r.Media{{Type: "photo", FileID: "small", Width: 2, Height: 2}, {Type: "photo", FileID: "large", Width: 100, Height: 100}}}
	message, e := EncodeReadyTransfer(source, DeliveryBinding{ChatID: -100, ThreadID: 20, RouteVersion: 1}, "support:ready:1:2")
	if e != nil || message.Transfer == nil || message.Transfer.Contents[0].FileID != "large" || message.Transfer.Contents[0].Caption != source.Caption || !ValidTransferEnvelope(message) {
		t.Fatal(message, e)
	}
	for _, mutate := range []func(*r.Message){func(m *r.Message) { m.Transfer.ChatID = -200 }, func(m *r.Message) { m.Transfer.BusinessRef = "forged" }, func(m *r.Message) { m.Text = "mixed" }, func(m *r.Message) { m.Transfer.RouteVersion = 9 }} {
		fresh, e := EncodeReadyTransfer(source, DeliveryBinding{ChatID: -100, ThreadID: 20, RouteVersion: 1}, "support:ready:1:2")
		if e != nil {
			t.Fatal(e)
		}
		mutate(&fresh)
		if ValidTransferEnvelope(fresh) {
			t.Fatal("mismatched nested destination", fresh)
		}
	}
	source.HasProtectedContent = true
	if _, e = EncodeReadyTransfer(source, DeliveryBinding{ChatID: -100, ThreadID: 20, RouteVersion: 1}, "support:ready:1:2"); e == nil {
		t.Fatal("protected source bypassed")
	}
}
