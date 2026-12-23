package application

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/XManCodeing/XMall/internal/modules/telegram/groups/contract"
	d "github.com/XManCodeing/XMall/internal/modules/telegram/groups/domain"
)

// resolveChatID accepts an explicit negative Bot API ID unchanged, or resolves a
// positive user-supplied number through read-only Telegram probes. It returns a
// canonical group ID and its successful probe, if performed, for same-request reuse.
func (s *Service) resolveChatID(ctx context.Context, bot uint, input, purpose string) (int64, *c.ProbeResult, error) {
	value := strings.TrimSpace(input)
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed == 0 || strconv.FormatInt(parsed, 10) != value {
		return 0, nil, c.ErrInvalid
	}
	if parsed < 0 {
		return parsed, nil, nil
	}
	// Telegram marks channel/supergroup IDs by -(1000000000000 + raw ID),
	// not by concatenating "-100" (which is wrong for non-ten-digit raw IDs).
	const channelOffset int64 = 1000000000000
	candidates := []int64{-parsed}
	if parsed < channelOffset {
		candidates = append(candidates, -(channelOffset + parsed))
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var matches []int64
	var matched *c.ProbeResult
	for _, candidate := range candidates {
		result := s.Probe.Check(probeCtx, bot, candidate)
		if result.ErrorClass == "resource_inaccessible" {
			continue
		}
		if result.ErrorClass == "channel_guard_unsupported" || result.ErrorClass == "channel_direct_messages" {
			return 0, nil, c.ChannelRejection(result.ErrorClass)
		}
		if result.ErrorClass != "" {
			return 0, nil, c.ErrChatUnresolved
		}
		kind := result.Observation.ChatType
		// Count all matching candidates before evaluating channel visibility.
		if (candidate > -channelOffset && kind == "group") || (candidate < -channelOffset && (kind == "supergroup" || kind == "channel" && purpose == "membership")) {
			matches = append(matches, candidate)
			matched = &result
		}
	}
	if len(matches) > 1 {
		return 0, nil, c.ErrChatAmbiguous
	}
	if len(matches) == 0 {
		return 0, nil, c.ErrChatUnresolved
	}
	return matches[0], matched, nil
}

// creationProbe verifies a new or changed route; only creation takes its name from Telegram.
// resolved is reusable only within this request for the same bot/chat. Titles that
// cannot fit the existing 120-character name column are rejected, never truncated.
func (s *Service) creationProbe(ctx context.Context, target *d.Target, resolved *c.ProbeResult) (*c.ProbeResult, error) {
	if resolved == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		result := s.Probe.Check(probeCtx, target.BotInstanceID, target.TelegramChatID)
		resolved = &result
	}
	observation := resolved.Observation
	if resolved.ErrorClass == "channel_guard_unsupported" || resolved.ErrorClass == "channel_direct_messages" {
		return nil, c.ChannelRejection(resolved.ErrorClass)
	}
	if resolved.ErrorClass != "" {
		return nil, c.ErrChatUnresolved
	}
	kind := "group"
	switch observation.ChatType {
	case "channel":
		if target.Purpose != "membership" {
			return nil, c.ErrChatUnresolved
		}
		if observation.ChannelVisibility == "public" {
			return nil, c.ChannelRejection("channel_public")
		}
		if observation.ChannelVisibility != "private" {
			return nil, c.ChannelRejection("channel_visibility_unknown")
		}
		kind = "channel"
	case "group", "supergroup":
	default:
		return nil, c.ErrChatUnresolved
	}
	if target.ID != 0 {
		if target.TargetKind != kind {
			return nil, c.ErrConflict
		}
		return resolved, nil
	}
	target.TargetKind = kind
	if strings.TrimSpace(observation.Title) == "" {
		return nil, c.ErrChatUnresolved
	}
	if !utf8.ValidString(observation.Title) || utf8.RuneCountInString(observation.Title) > 120 {
		return nil, c.ErrInvalid
	}
	return resolved, nil
}
