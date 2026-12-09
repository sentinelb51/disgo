package discord

import "github.com/disgoorg/snowflake/v2"

// GuildMembersSearch is the body of a guild member search: the members matching OrQuery and AndQuery, in Sort's order,
// a page of Limit at a time.
//
// The endpoint is the one the Discord client's Members page uses. Discord doesn't document it, but serves it to bots
// with the [PermissionManageGuild] permission; its fields are named as the client sends them.
//
// See: https://docs.discord.food/resources/guild#search-guild-members
type GuildMembersSearch struct {
	// Limit is the max number of members to return (1-1000, default 25).
	Limit int `json:"limit,omitempty"`
	// Sort is the order of the members (default [MemberSearchSortJoinedAtDesc]).
	Sort MemberSearchSort `json:"sort,omitempty"`
	// OrQuery matches the members matching any of its filters.
	OrQuery MemberSearchFilter `json:"or_query,omitzero"`
	// AndQuery matches the members matching all of its filters.
	AndQuery MemberSearchFilter `json:"and_query,omitzero"`
	// Before pages to the members before this one, in Sort's order.
	Before *MemberSearchCursor `json:"before,omitempty"`
	// After pages to the members after this one, in Sort's order: [SupplementalMember.Cursor] of the last member of the
	// previous page.
	After *MemberSearchCursor `json:"after,omitempty"`
}

// MemberSearchSort is the order of the members a [GuildMembersSearch] returns.
type MemberSearchSort int

// Constants for MemberSearchSort
const (
	// MemberSearchSortJoinedAtDesc sorts by when the member joined the guild, newest first.
	MemberSearchSortJoinedAtDesc MemberSearchSort = iota + 1
	// MemberSearchSortJoinedAtAsc sorts by when the member joined the guild, oldest first.
	MemberSearchSortJoinedAtAsc
	// MemberSearchSortUserIDDesc sorts by user ID, that is when the user joined Discord, newest first.
	MemberSearchSortUserIDDesc
	// MemberSearchSortUserIDAsc sorts by user ID, that is when the user joined Discord, oldest first.
	MemberSearchSortUserIDAsc
)

// MemberSearchFilter filters the members of a [GuildMembersSearch]: each field set is one filter.
type MemberSearchFilter struct {
	// UserID matches user IDs: Or, or Range.
	UserID *SearchQuery[snowflake.ID] `json:"user_id,omitempty"`
	// Usernames matches the start of display names, usernames and nicknames: Or.
	Usernames *SearchQuery[string] `json:"usernames,omitempty"`
	// RoleIDs matches the roles of members: Or, or And.
	RoleIDs *SearchQuery[snowflake.ID] `json:"role_ids,omitempty"`
	// GuildJoinedAt matches when the member joined the guild, in Unix milliseconds: Range.
	GuildJoinedAt *SearchQuery[int64] `json:"guild_joined_at,omitempty"`
	// SafetySignals matches the [MemberSafetySignals] of members.
	SafetySignals *MemberSafetySignals `json:"safety_signals,omitempty"`
	// IsPending matches whether the member has yet to pass the guild's membership screening.
	IsPending *bool `json:"is_pending,omitempty"`
	// DidRejoin matches whether the member left the guild and joined it again. It is the only way to tell: Discord
	// leaves [MemberFlagDidRejoin] unset on the members it matches, here and from the get member endpoint alike (34 of
	// 34 in one guild, 2026-12-09), so a member's Flags read as never having rejoined.
	DidRejoin *bool `json:"did_rejoin,omitempty"`
	// JoinSourceType matches how the member joined the guild: Or.
	JoinSourceType *SearchQuery[JoinSourceType] `json:"join_source_type,omitempty"`
	// SourceInviteCode matches the invite or vanity URL code the member joined with: Or.
	SourceInviteCode *SearchQuery[string] `json:"source_invite_code,omitempty"`
}

// MemberSafetySignals filters members of a [GuildMembersSearch] by the safety flags Discord sets on them.
type MemberSafetySignals struct {
	// UnusualDMActivityUntil matches when the member's unusual DM activity flag expires, in Unix milliseconds: Range.
	UnusualDMActivityUntil *SearchQuery[int64] `json:"unusual_dm_activity_until,omitempty"`
	// CommunicationDisabledUntil matches when the member's timeout ends, in Unix milliseconds: Range.
	CommunicationDisabledUntil *SearchQuery[int64] `json:"communication_disabled_until,omitempty"`
	// UnusualAccountActivity matches whether Discord flagged the user as a likely spammer.
	UnusualAccountActivity *bool `json:"unusual_account_activity,omitempty"`
	// AutomodQuarantinedUsername matches whether AutoMod quarantined the member for their name.
	AutomodQuarantinedUsername *bool `json:"automod_quarantined_username,omitempty"`
}

// SearchQuery matches the values of one field of a [MemberSearchFilter]: any of Or, all of And, or those in Range.
// Each field takes some of them, as its comment says. Or and And take at most 10 values.
type SearchQuery[T any] struct {
	Or    []T             `json:"or_query,omitempty"`
	And   []T             `json:"and_query,omitempty"`
	Range *SearchRange[T] `json:"range,omitempty"`
}

// SearchRange is an inclusive range of a [SearchQuery]. A zero bound is left open.
type SearchRange[T any] struct {
	GTE T `json:"gte,omitzero"`
	LTE T `json:"lte,omitzero"`
}

// MemberSearchCursor is the member a [GuildMembersSearch] pages past, by the two values its results are sorted on.
type MemberSearchCursor struct {
	UserID snowflake.ID `json:"user_id"`
	// GuildJoinedAt is when the member joined the guild, in Unix milliseconds.
	GuildJoinedAt int64 `json:"guild_joined_at"`
}

// GuildMembersSearchResult is the members a [GuildMembersSearch] matched.
//
// See: https://docs.discord.food/resources/guild#search-guild-members
type GuildMembersSearchResult struct {
	GuildID snowflake.ID         `json:"guild_id"`
	Members []SupplementalMember `json:"members"`
	// PageResultCount is the number of members Discord counts in this page. Members may hold fewer: Discord leaves
	// some out (998 of 1000 in one guild, 2026-12-09), so the page is the last only when PageResultCount, not
	// len(Members), is under the search's Limit.
	PageResultCount int `json:"page_result_count"`
	// TotalResultCount is the number of members matching the search.
	TotalResultCount int `json:"total_result_count"`
}

// SupplementalMember is a [Member] with how they joined the guild.
//
// See: https://docs.discord.food/resources/guild#supplemental-guild-member-object
type SupplementalMember struct {
	// Member's Flags never carry [MemberFlagDidRejoin]: search with [MemberSearchFilter.DidRejoin] to find rejoins.
	Member         Member         `json:"member"`
	JoinSourceType JoinSourceType `json:"join_source_type"`
	// SourceInviteCode is the code of the invite or vanity URL the member joined with.
	SourceInviteCode *string `json:"source_invite_code"`
	// InviterID is the user whose invite the member joined with, or the application that added them.
	InviterID *snowflake.ID `json:"inviter_id"`
	// JoinSourceApplicationID is the application owning the linked lobby the member joined through.
	JoinSourceApplicationID *snowflake.ID `json:"join_source_application_id"`
	// JoinSourceChannelID is the channel of the linked lobby the member joined through.
	JoinSourceChannelID *snowflake.ID `json:"join_source_channel_id"`
}

// Cursor returns the [MemberSearchCursor] to page past this member with [GuildMembersSearch.After] or
// [GuildMembersSearch.Before].
func (m SupplementalMember) Cursor() MemberSearchCursor {
	cursor := MemberSearchCursor{UserID: m.Member.User.ID}
	if m.Member.JoinedAt != nil {
		cursor.GuildJoinedAt = m.Member.JoinedAt.UnixMilli()
	}
	return cursor
}

// JoinSourceType is how a member joined a guild.
//
// See: https://docs.discord.food/resources/guild#join-source-type
type JoinSourceType int

// Constants for JoinSourceType
const (
	// JoinSourceTypeUnspecified is an unknown source.
	JoinSourceTypeUnspecified JoinSourceType = iota
	// JoinSourceTypeBot is a bot adding the user with the guilds.join OAuth2 scope.
	JoinSourceTypeBot
	// JoinSourceTypeIntegration is an integration, such as Twitch, adding the user.
	JoinSourceTypeIntegration
	// JoinSourceTypeDiscovery is the user joining through Server Discovery.
	JoinSourceTypeDiscovery
	// JoinSourceTypeHub is the user joining through a Student Hub.
	JoinSourceTypeHub
	// JoinSourceTypeInvite is the user joining with an invite.
	JoinSourceTypeInvite
	// JoinSourceTypeVanityURL is the user joining with the guild's vanity URL.
	JoinSourceTypeVanityURL
	// JoinSourceTypeManualMemberVerification is the guild accepting the user's application to join.
	JoinSourceTypeManualMemberVerification
	// JoinSourceTypeLinkedLobby is the user joining through a lobby linked to a channel of the guild.
	JoinSourceTypeLinkedLobby
)
