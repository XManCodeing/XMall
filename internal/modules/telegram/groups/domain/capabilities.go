package domain

// MatchesMembershipChat checks the registered kind, not permissions or visibility.
// An omitted kind in pre-channel snapshots can only describe a group.
func MatchesMembershipChat(kind, chatType string) bool {
	return (kind == "" || kind == "group") && chatType == "supergroup" || kind == "channel" && chatType == "channel"
}

// MissingCapabilities returns the purpose-specific permissions absent from a
// persisted observation. Callers separately validate freshness and route identity.
func MissingCapabilities(target Target) []string {
	missing := []string{}
	observation := target.Observation
	switch {
	case target.TargetKind == "channel" && target.Purpose == "membership":
		if !MatchesMembershipChat(target.TargetKind, observation.ChatType) {
			missing = append(missing, "target_kind_mismatch")
		} else if observation.ChannelVisibility == "public" {
			missing = append(missing, "channel_public")
		} else if observation.ChannelVisibility != "private" {
			missing = append(missing, "channel_visibility_unknown")
		}
	case target.TargetKind != "" && target.TargetKind != "group" || observation.ChatType == "channel":
		missing = append(missing, "target_kind_mismatch")
	case observation.ChatType != "supergroup":
		missing = append(missing, "supergroup")
	}
	if observation.MemberStatus != "administrator" && observation.MemberStatus != "creator" {
		missing = append(missing, "administrator")
	}
	if target.Purpose == "support" {
		if !observation.IsForum {
			missing = append(missing, "forum")
		}
		if !observation.CanManageTopics {
			missing = append(missing, "can_manage_topics")
		}
	}
	if target.Purpose == "membership" {
		if !observation.CanInviteUsers {
			missing = append(missing, "can_invite_users")
		}
		if !observation.CanRestrictMembers {
			missing = append(missing, "can_restrict_members")
		}
	}
	return missing
}
