package telegramsupportrecovery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	audit "github.com/XManCodeing/XMall/internal/bootstrap/telegramrepair"
	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/domain"
	tasks "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/infrastructure/gormstore"
	runtime "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	support "github.com/XManCodeing/XMall/internal/modules/telegram/support/contract"
	sd "github.com/XManCodeing/XMall/internal/modules/telegram/support/domain"
	"github.com/XManCodeing/XMall/internal/platform/database/dblock"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const archiveAction = "archive_support"

// deliveryKey is quoted by the active dialect: KEY is a reserved word in MySQL.
var deliveryKey = clause.Column{Name: "key"}

func hasSupportTarget(snapshot d.Snapshot) bool {
	return slices.ContainsFunc(snapshot.BotRoutes, func(route d.BotRoute) bool { return route.Purpose == "support" })
}

// SupportItems lists source consultations only. Even a disabled support group
// has a real restoration path; it must never be replaced by an archive decision.
func SupportItems(ctx context.Context, db *gorm.DB, detail *c.Detail) ([]c.RepairItem, error) {
	if db == nil || detail == nil {
		return nil, c.ErrInvalid
	}
	var items []c.RepairItem
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := archiveScope(tx, detail); err != nil {
			return err
		}
		if hasSupportTarget(detail.Snapshot) {
			return nil
		}
		_, err := scanArchives(tx, detail, func(item c.RepairItem) { items = append(items, item) })
		return err
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func archiveScope(tx *gorm.DB, detail *c.Detail) error {
	if detail.Task.Kind != d.BotReplace || detail.Task.State != d.Recovering || detail.Task.ID == 0 || detail.Task.Version == 0 || detail.Task.ConfirmedAt == nil || detail.Snapshot.Old.BotID == 0 || detail.Snapshot.New.BotID == 0 || detail.Snapshot.Old.BotID == detail.Snapshot.New.BotID {
		return c.ErrStale
	}
	saved, err := tasks.New(tx).Get(tx.Statement.Context, detail.Task.ID)
	if err != nil {
		return err
	}
	if saved.Task.Kind != d.BotReplace || saved.Task.State != d.Recovering || saved.Task.ConfirmedAt == nil || saved.Task.Version != detail.Task.Version || saved.Task.SnapshotJSON != detail.Task.SnapshotJSON || !reflect.DeepEqual(saved.Snapshot, detail.Snapshot) {
		return c.ErrStale
	}
	if err := checkScopes(tx, saved); err != nil {
		return err
	}
	return checkInventory(tx, saved.Snapshot, saved.Task.ID)
}

// ArchiveSupport runs under the caller's authorized, drained and locked task.
// It closes the consultation and cancels only work that provably never reached the
// delivery queue. In-flight or unknown work blocks; ownership and receipts are immutable.
func ArchiveSupport(ctx context.Context, tx *gorm.DB, detail *c.Detail, actor uint, input c.RepairInput) error {
	if tx == nil || tx.Statement == nil || detail == nil || actor == 0 || input.SessionID == 0 || input.BotID != 0 || input.DeliveryID != 0 || !audit.Valid(input) {
		return c.ErrInvalid
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return c.ErrInvalid
	}
	if detail.Task.Version != input.ExpectedVersion || hasSupportTarget(detail.Snapshot) {
		return c.ErrStale
	}
	tx = tx.WithContext(ctx)
	if err := archiveScope(tx, detail); err != nil {
		return err
	}
	bot := detail.Snapshot.Old.BotID
	if err := dblock.Row(tx.Model(&sd.Session{}).Where("id = ? AND bot_id = ?", input.SessionID, bot), "version", c.ErrStale); err != nil {
		return err
	}
	var session sd.Session
	if err := tx.Where("id = ? AND bot_id = ?", input.SessionID, bot).Take(&session).Error; err != nil {
		return err
	}
	item, pending, accepted, err := reviewArchive(tx, detail, session, true)
	if err != nil {
		return err
	}
	if item.SnapshotRef != input.SnapshotRef {
		return c.ErrStale
	}
	if accepted || item.Blocker != "" {
		return c.ErrConflict
	}
	// Record first so the audit keeps the consultation's original state.
	if err := audit.Record(tx, detail, actor, archiveAction, session.ID, input); err != nil {
		return err
	}
	if pending.empty() {
		return nil
	}
	if err := pending.apply(tx, session.ID); err != nil {
		return err
	}
	// The stored rows must now equal the reviewed projection, or everything rolls back.
	var closed sd.Session
	if err := tx.Take(&closed, session.ID).Error; err != nil {
		return err
	}
	_, left, accepted, err := reviewArchive(tx, detail, closed, true)
	if err != nil {
		return err
	}
	if !accepted || !left.empty() {
		return c.ErrConflict
	}
	return nil
}

// scanArchives never treats a restoration entry or a previous task's decision
// as a waiver. Recompute the exact graph on every resume, including new rows.
func scanArchives(tx *gorm.DB, detail *c.Detail, emit func(c.RepairItem)) (uint64, error) {
	var remaining uint64
	var after uint
	for {
		var sessions []sd.Session
		if err := tx.Where("bot_id = ? AND id > ?", detail.Snapshot.Old.BotID, after).Order("id").Limit(100).Find(&sessions).Error; err != nil {
			return 0, err
		}
		for _, session := range sessions {
			item, pending, accepted, err := reviewArchive(tx, detail, session, false)
			if err != nil {
				return 0, err
			}
			if !accepted || !pending.empty() {
				remaining++
				if emit != nil {
					emit(item)
				}
			}
			after = session.ID
		}
		if len(sessions) < 100 {
			return remaining, nil
		}
	}
}

func archiveRemaining(tx *gorm.DB, detail *c.Detail) (uint64, error) {
	remaining, err := scanArchives(tx, detail, nil)
	if err != nil {
		return 0, err
	}
	// Child rows with no source session cannot be waived by any session ID.
	bot := detail.Snapshot.Old.BotID
	for _, model := range []any{&sd.TopicOperation{}, &sd.Album{}, &sd.DownstreamAlbum{}} {
		var count int64
		if err := tx.Model(model).Where("bot_id = ? AND (session_id IS NULL OR session_id NOT IN (?))", bot, tx.Model(&sd.Session{}).Select("id").Where("bot_id = ?", bot)).Count(&count).Error; err != nil {
			return 0, err
		}
		remaining += uint64(count)
	}
	var count int64
	if err := tx.Model(&sd.RestorationDownstreamLiability{}).Where("source_bot_id = ? AND (state IS NULL OR state <> ? OR consumed_at IS NULL)", bot, "consumed").Count(&count).Error; err != nil {
		return 0, err
	}
	remaining += uint64(count)
	// Stable keys also cover crashes before delivery_id was copied back, and
	// missing business rows. A pending transport is not a completed consultation.
	// Verification prompts that were definitely not delivered expire with the closed
	// consultation. An unknown prompt or any customer/staff content still blocks.
	notices := tx.Session(&gorm.Session{NewDB: true}).Where("purpose IN ? AND claim = '' AND claimed_until IS NULL AND payload_held = ? AND (status IN ? OR (status = ? AND attempts = 0))",
		[]string{"support_gate", "support_gate_cleanup", support.OperationControlPurpose}, false, []string{"failed", "retry"}, "pending")
	if err := tx.Model(&runtime.Delivery{}).Not(notices).Where("bot_id = ? AND (? LIKE ? OR substr(purpose, 1, 8) = ?) AND (status IS NULL OR status NOT IN ? OR claim <> '' OR claimed_until IS NOT NULL OR payload_held = ?)", bot, deliveryKey, "support:%", "support_", []string{"sent", "superseded"}, true).Count(&count).Error; err != nil {
		return 0, err
	}
	return remaining + uint64(count), nil
}

// Only the digest leaves this package. Never query message bodies, encrypted
// payloads, challenge answers or transport secrets when building the inventory.
type archiveGraph struct {
	Session    sd.Session
	Operations []sd.TopicOperation
	Topics     []sd.TopicMapping
	Challenges []sd.Challenge
	Messages   []sd.BufferedMessage
	Dispatches []sd.ReadyDispatch
	Replies    []sd.ReplyMapping
	Downstream []sd.Downstream
	Albums     []sd.Album
	Parts      []sd.AlbumItem
	DownAlbums []sd.DownstreamAlbum
	Deliveries []runtime.Delivery
}

func reviewArchive(tx *gorm.DB, detail *c.Detail, session sd.Session, lock bool) (c.RepairItem, settlement, bool, error) {
	var pending settlement
	item := c.RepairItem{Kind: "support", ID: session.ID, BotID: session.BotID, Detail: session.State}
	graph := archiveGraph{Session: session}
	if session.Version == 0 {
		item.Blocker = "missing_version"
	} else {
		if err := graph.load(tx, lock); err != nil {
			return item, pending, false, err
		}
		pending = graph.settle()
		if graph.Session.State != "closed" {
			item.Blocker = "consultation_open"
		} else {
			item.Blocker = graph.blocker()
		}
	}
	data, err := json.Marshal(graph)
	if err != nil {
		return item, pending, false, err
	}
	item.SnapshotRef = fmt.Sprintf("%x", sha256.Sum256(data))
	if item.Blocker != "" {
		return item, pending, false, nil
	}
	accepted, err := audit.Accepted(tx, detail.Task.ID, session.BotID, detail.Snapshot.New.BotID, archiveAction, session.ID, item.SnapshotRef)
	return item, pending, accepted, err
}

func (g *archiveGraph) load(tx *gorm.DB, lock bool) error {
	query := func() *gorm.DB {
		q := tx.Order("id")
		if lock {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		return q
	}
	for _, rows := range []any{&g.Operations, &g.Topics, &g.Challenges, &g.Messages, &g.Replies, &g.Albums, &g.DownAlbums} {
		if err := query().Omit("PayloadCipher", "SourceCipher", "EnvelopeCipher", "Question", "Choices", "AnswerIndex").Where("session_id = ?", g.Session.ID).Find(rows).Error; err != nil {
			return err
		}
	}
	// A rejected reply with an envelope still schedules feedback. Fetch only
	// the presence flag, never the encrypted source or envelope itself.
	if err := query().Select("id, bot_id, session_id, topic_id, reply_mapping_id, actor_id, source_chat_id, source_message_id, thread_id, route_version, user_id, chat_id, kind, state, delivery_id, version, album_id, destination_message_id, updated_at, CASE WHEN envelope_cipher <> '' THEN 'present' ELSE '' END AS envelope_cipher").Where("session_id = ?", g.Session.ID).Find(&g.Downstream).Error; err != nil {
		return err
	}
	messages := tx.Model(&sd.BufferedMessage{}).Select("id").Where("session_id = ?", g.Session.ID)
	if err := query().Omit("PayloadCipher").Where("message_id IN (?)", messages).Find(&g.Dispatches).Error; err != nil {
		return err
	}
	albums := tx.Model(&sd.Album{}).Select("id").Where("session_id = ?", g.Session.ID)
	if err := query().Where("album_id IN (?) OR buffered_message_id IN (?)", albums, messages).Find(&g.Parts).Error; err != nil {
		return err
	}
	// Match by stable key AND check the persisted ID below. In particular, a
	// cancelled message with a detached delivery must not become dispensable.
	keys := make([]string, 0, len(g.Messages)+2*len(g.Downstream))
	for _, m := range g.Messages {
		keys = append(keys, support.ReadyBusinessRef(g.Session.ID, m.ID))
	}
	for _, row := range g.Downstream {
		keys = append(keys, support.DownstreamBusinessRef(row.ID), fmt.Sprintf("support:reply-rejected:%d", row.ID))
	}
	for chunk := range slices.Chunk(keys, 400) {
		var rows []runtime.Delivery
		if err := query().Select("id", "bot_id", "key", "status", "chat_id", "telegram_user_id", "purpose", "message_id", "message_ids", "claim", "claimed_until", "payload_held", "updated_at").Where("bot_id = ? AND ? IN ?", g.Session.BotID, deliveryKey, chunk).Find(&rows).Error; err != nil {
			return err
		}
		g.Deliveries = append(g.Deliveries, rows...)
	}
	return nil
}

func (g *archiveGraph) blocker() string {
	s := g.Session
	challengeFound := s.ChallengeID == 0
	for _, row := range g.Challenges {
		if row.BotID != s.BotID || row.UserID != s.UserID || row.ChatID != s.ChatID {
			return "orphan_challenge"
		}
		if !slices.Contains([]string{"passed", "expired", "locked", "cancelled"}, row.State) || (row.State == "expired" && row.NoticePending) {
			return "pending_challenge"
		}
		challengeFound = challengeFound || row.ID == s.ChallengeID
	}
	if !challengeFound {
		return "orphan_challenge"
	}
	operations := map[uint]sd.TopicOperation{}
	for _, op := range g.Operations {
		if op.BotID != s.BotID || op.TargetID == 0 || op.RouteVersion == 0 || op.ChatID >= 0 {
			return "orphan_operation"
		}
		if op.State != "succeeded" && op.State != "failed" {
			return "pending_operation"
		}
		operations[op.ID] = op
	}
	topics := map[uint]sd.TopicMapping{}
	for _, topic := range g.Topics {
		op, ok := operations[topic.OperationID]
		if !ok || topic.BotID != s.BotID || topic.TargetID != op.TargetID || topic.ChatID != op.ChatID || topic.RouteVersion != op.RouteVersion || topic.ThreadID <= 0 {
			return "orphan_topic"
		}
		if !slices.Contains([]string{"open", "closed", "deleted", "retired"}, topic.State) {
			return "pending_topic"
		}
		topics[topic.ID] = topic
		delete(operations, op.ID)
	}
	for _, op := range operations {
		if op.State != "failed" || op.Action != "create" {
			return "orphan_operation"
		}
	}
	messages := map[uint]sd.BufferedMessage{}
	for _, m := range g.Messages {
		if m.BotID != s.BotID || (m.UserID != 0 && m.UserID != s.UserID) || (m.ChatID != 0 && m.ChatID != s.ChatID) {
			return "orphan_message"
		}
		if !slices.Contains([]string{"delivered", "cancelled", "rejected", "expired"}, m.State) || m.FeedbackPending || m.Claim != "" || m.LeaseUntil != nil || (m.State == "delivered") != (m.DeliveryID != 0) {
			return "pending_message"
		}
		messages[m.ID] = m
	}
	deliveries := map[uint]runtime.Delivery{}
	for _, delivery := range g.Deliveries {
		if delivery.Status != "sent" || delivery.MessageID <= 0 || delivery.Claim != "" || delivery.ClaimedUntil != nil || delivery.PayloadHeld {
			return "pending_delivery"
		}
		deliveries[delivery.ID] = delivery
	}
	leaders, ok := g.albumLeaders(messages)
	if !ok {
		return "pending_album"
	}
	dispatches := map[uint]sd.ReadyDispatch{}
	for _, row := range g.Dispatches {
		if row.BotID != s.BotID || messages[row.MessageID].State != "delivered" || topics[row.TopicID].ID == 0 {
			return "pending_dispatch"
		}
		dispatches[row.MessageID] = row
	}
	replies := map[uint]sd.ReplyMapping{}
	used := map[uint]bool{}
	for _, row := range g.Replies {
		m, topic := messages[row.BufferedMessageID], topics[row.TopicID]
		leader := m.ID
		if leaders[m.ID] != 0 {
			leader = leaders[m.ID]
		}
		delivery := deliveries[row.DeliveryID]
		if row.BotID != s.BotID || row.UserID != s.UserID || m.State != "delivered" || m.DeliveryID != row.DeliveryID || row.MessageID <= 0 || topic.ID == 0 || topic.ChatID != row.ChatID || topic.ThreadID != row.ThreadID || topic.RouteVersion != row.RouteVersion || dispatches[leader].TopicID != topic.ID || delivery.Key != support.ReadyBusinessRef(s.ID, leader) || delivery.ChatID != row.ChatID || (delivery.MessageID != row.MessageID && !slices.Contains(delivery.MessageIDs, row.MessageID)) {
			return "orphan_reply"
		}
		replies[row.ID], used[delivery.ID] = row, true
		delete(messages, m.ID)
	}
	for _, m := range messages {
		if m.State == "delivered" {
			return "orphan_reply"
		}
	}
	if reason := g.downstreamBlocker(topics, replies, deliveries, used); reason != "" {
		return reason
	}
	if len(used) != len(deliveries) {
		return "orphan_delivery"
	}
	return ""
}

func (g *archiveGraph) albumLeaders(messages map[uint]sd.BufferedMessage) (map[uint]uint, bool) {
	albums := map[uint]sd.Album{}
	counts, leaders := map[uint]int{}, map[uint]uint{}
	for _, album := range g.Albums {
		if album.BotID != g.Session.BotID || (album.State != "delivered" && album.State != "cancelled") || album.Count < 1 {
			return nil, false
		}
		albums[album.ID] = album
	}
	for _, part := range g.Parts {
		album := albums[part.AlbumID]
		if album.State == "cancelled" {
			state := messages[part.BufferedMessageID].State
			if part.DestinationMessageID != 0 || state == "" || state == "delivered" {
				return nil, false
			}
			continue
		}
		if album.ID == 0 || part.DestinationMessageID <= 0 || messages[part.BufferedMessageID].State != "delivered" {
			return nil, false
		}
		counts[album.ID]++
		leaders[part.BufferedMessageID] = album.LeaderID
	}
	for _, album := range albums {
		if album.State == "cancelled" {
			continue
		}
		if counts[album.ID] != album.Count || album.LeaderID == 0 || leaders[album.LeaderID] != album.LeaderID {
			return nil, false
		}
	}
	return leaders, true
}

func (g *archiveGraph) downstreamBlocker(topics map[uint]sd.TopicMapping, replies map[uint]sd.ReplyMapping, deliveries map[uint]runtime.Delivery, used map[uint]bool) string {
	albums, counts := map[uint]sd.DownstreamAlbum{}, map[uint]int{}
	for _, album := range g.DownAlbums {
		if album.BotID != g.Session.BotID || (album.State != "delivered" && album.State != "cancelled") || album.Count < 1 || album.LeaderID == 0 {
			return "pending_downstream_album"
		}
		albums[album.ID] = album
	}
	for _, row := range g.Downstream {
		if !slices.Contains([]string{"delivered", "internal", "cancelled", "rejected"}, row.State) {
			return "pending_downstream"
		}
		topic := topics[row.TopicID]
		if row.BotID != g.Session.BotID || row.UserID != g.Session.UserID || row.ChatID != g.Session.ChatID || topic.ID == 0 || topic.ChatID != row.SourceChatID || topic.ThreadID != row.ThreadID || topic.RouteVersion != row.RouteVersion || (row.ReplyMappingID != 0 && replies[row.ReplyMappingID].TopicID != row.TopicID) {
			return "orphan_downstream"
		}
		if row.State == "internal" && row.Kind == "note" && row.DeliveryID == 0 {
			continue
		}
		if row.Kind != "reply" {
			return "orphan_downstream"
		}
		if row.State == "cancelled" || row.State == "rejected" && row.DeliveryID == 0 {
			if row.DeliveryID != 0 || row.EnvelopeCipher != "" {
				return "pending_downstream"
			}
			continue
		}
		leader := row.ID
		if row.AlbumID != 0 && row.State != "rejected" {
			album := albums[row.AlbumID]
			if album.ID == 0 || album.State != "delivered" || album.TopicID != row.TopicID || album.SourceChatID != row.SourceChatID || album.RouteVersion != row.RouteVersion {
				return "orphan_downstream"
			}
			leader = album.LeaderID
			counts[album.ID]++
		}
		delivery := deliveries[row.DeliveryID]
		if row.State == "rejected" {
			if delivery.Key != fmt.Sprintf("support:reply-rejected:%d", row.ID) || delivery.ChatID != row.SourceChatID {
				return "pending_downstream"
			}
		} else if row.State != "delivered" || delivery.Key != support.DownstreamBusinessRef(leader) || delivery.ChatID != row.ChatID || row.DestinationMessageID <= 0 || (delivery.MessageID != row.DestinationMessageID && !slices.Contains(delivery.MessageIDs, row.DestinationMessageID)) {
			return "pending_downstream"
		}
		used[delivery.ID] = true
	}
	for _, album := range albums {
		if album.State == "delivered" && counts[album.ID] != album.Count {
			return "orphan_downstream"
		}
	}
	return ""
}

// settlement lists only work that provably never reached the delivery queue. Both
// Bots are drained and fenced, so nothing can start it later. In-flight, unknown
// and already prepared work is never listed and keeps blocking the archive.
type settlement struct {
	session                             bool
	challenges, notices                 []uint
	messages, feedback, albums          []uint
	replies, rejections, downwardAlbums []uint
}

func (s settlement) empty() bool {
	return !s.session && len(s.challenges)+len(s.notices)+len(s.messages)+len(s.feedback)+len(s.albums)+
		len(s.replies)+len(s.rejections)+len(s.downwardAlbums) == 0
}

// settle projects the closed consultation onto the graph and returns the matching
// writes. The reviewed digest is taken after this projection, so apply must leave
// the database in exactly the state the administrator reviewed.
func (g *archiveGraph) settle() settlement {
	var out settlement
	if g.Session.State == "open" || g.Session.State == "waiting_verification" {
		g.Session.State = "closed"
		g.Session.Version++
		out.session = true
	}
	for i := range g.Challenges {
		row := &g.Challenges[i]
		if row.State == "pending" {
			row.State = "cancelled"
			row.Version++
			out.challenges = append(out.challenges, row.ID)
		}
		if row.NoticePending {
			row.NoticePending = false
			out.notices = append(out.notices, row.ID)
		}
	}
	queued := make(map[string]bool, len(g.Deliveries))
	for _, delivery := range g.Deliveries {
		queued[delivery.Key] = true
	}
	g.settleMessages(queued, &out)
	g.settleDownstream(queued, &out)
	return out
}

func (g *archiveGraph) settleMessages(queued map[string]bool, out *settlement) {
	prepared := make(map[uint]bool, len(g.Dispatches))
	for _, dispatch := range g.Dispatches {
		prepared[dispatch.MessageID] = true
	}
	unsent := make(map[uint]bool, len(g.Messages))
	for i := range g.Messages {
		row := &g.Messages[i]
		if slices.Contains([]string{"buffered", "ready", "claimed"}, row.State) && row.DeliveryID == 0 && !prepared[row.ID] &&
			!queued[support.ReadyBusinessRef(g.Session.ID, row.ID)] {
			row.State, row.Claim, row.LeaseUntil = "cancelled", "", nil
			out.messages = append(out.messages, row.ID)
		}
		unsent[row.ID] = slices.Contains([]string{"cancelled", "rejected", "expired"}, row.State)
		if unsent[row.ID] && row.FeedbackPending {
			row.FeedbackPending = false
			out.feedback = append(out.feedback, row.ID)
		}
	}
	for i := range g.Albums {
		album := &g.Albums[i]
		members, open := 0, false
		for _, part := range g.Parts {
			if part.AlbumID == album.ID {
				members++
				open = open || !unsent[part.BufferedMessageID] || part.DestinationMessageID != 0
			}
		}
		if members > 0 && !open && album.State != "delivered" && album.State != "cancelled" {
			album.State = "cancelled"
			out.albums = append(out.albums, album.ID)
		}
	}
}

func (g *archiveGraph) settleDownstream(queued map[string]bool, out *settlement) {
	albumLeader := make(map[uint]uint, len(g.DownAlbums))
	for _, album := range g.DownAlbums {
		albumLeader[album.ID] = album.LeaderID
	}
	members, open := map[uint]int{}, map[uint]bool{}
	for i := range g.Downstream {
		row := &g.Downstream[i]
		started := row.DeliveryID != 0 || row.DestinationMessageID != 0 || queued[support.DownstreamBusinessRef(row.ID)] ||
			(albumLeader[row.AlbumID] != 0 && queued[support.DownstreamBusinessRef(albumLeader[row.AlbumID])])
		if slices.Contains([]string{"pending", "collecting", "album_item"}, row.State) && row.Kind == "reply" && !started {
			row.State, row.EnvelopeCipher = "cancelled", ""
			row.Version++
			out.replies = append(out.replies, row.ID)
		}
		// Rejection feedback targets the staff group, which this task no longer has.
		if row.State == "rejected" && row.DeliveryID == 0 && row.EnvelopeCipher != "" && !queued[fmt.Sprintf("support:reply-rejected:%d", row.ID)] {
			row.EnvelopeCipher = ""
			row.Version++
			out.rejections = append(out.rejections, row.ID)
		}
		if row.AlbumID != 0 {
			members[row.AlbumID]++
			open[row.AlbumID] = open[row.AlbumID] || (row.State != "cancelled" && row.State != "rejected")
		}
	}
	for i := range g.DownAlbums {
		album := &g.DownAlbums[i]
		if members[album.ID] > 0 && !open[album.ID] && album.State != "delivered" && album.State != "cancelled" {
			album.State = "cancelled"
			out.downwardAlbums = append(out.downwardAlbums, album.ID)
		}
	}
}

// apply never touches timestamps: they belong to the reviewed digest. Ciphertext of
// cancelled customer messages stays available for read-only history.
func (s settlement) apply(tx *gorm.DB, session uint) error {
	next := gorm.Expr("version + 1")
	if s.session {
		if err := settleRows(tx, &sd.Session{}, []uint{session}, map[string]any{"state": "closed", "version": next}); err != nil {
			return err
		}
	}
	for _, change := range []struct {
		model  any
		ids    []uint
		values map[string]any
	}{
		{&sd.Challenge{}, s.challenges, map[string]any{"state": "cancelled", "version": next}},
		{&sd.Challenge{}, s.notices, map[string]any{"notice_pending": false}},
		{&sd.BufferedMessage{}, s.messages, map[string]any{"state": "cancelled", "claim": "", "lease_until": nil}},
		{&sd.BufferedMessage{}, s.feedback, map[string]any{"feedback_pending": false}},
		{&sd.Album{}, s.albums, map[string]any{"state": "cancelled"}},
		{&sd.Downstream{}, s.replies, map[string]any{"state": "cancelled", "envelope_cipher": "", "version": next}},
		{&sd.Downstream{}, s.rejections, map[string]any{"envelope_cipher": "", "version": next}},
		{&sd.DownstreamAlbum{}, s.downwardAlbums, map[string]any{"state": "cancelled"}},
	} {
		if err := settleRows(tx, change.model, change.ids, change.values); err != nil {
			return err
		}
	}
	return nil
}

func settleRows(tx *gorm.DB, model any, ids []uint, values map[string]any) error {
	for chunk := range slices.Chunk(ids, 400) {
		if err := tx.Model(model).Where("id IN ?", chunk).UpdateColumns(values).Error; err != nil {
			return err
		}
	}
	return nil
}
