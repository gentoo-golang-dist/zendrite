// Copyright 2024 New Vector Ltd.
// Copyright 2020 The Matrix.org Foundation C.I.C.
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package storage

import (
	"context"
	"crypto/ed25519"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"

	"codefloe.com/pat-s/zendrite/roomserver/api"
	"codefloe.com/pat-s/zendrite/roomserver/state"
	"codefloe.com/pat-s/zendrite/roomserver/storage/shared"
	"codefloe.com/pat-s/zendrite/roomserver/storage/tables"
	"codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
)

type Database interface {
	UserRoomKeys
	ReportedEvents
	// SetUserErased marks a local user as erased (MSC4025), or clears the
	// mark when the account is reactivated.
	SetUserErased(ctx context.Context, userID string, erased bool) error
	// ErasedUsers returns the subset of userIDs that is erased.
	ErasedUsers(ctx context.Context, userIDs []string) (map[string]struct{}, error)
	// SetRedactedContentRetention sets how long the content of redacted
	// events is kept for room moderators (MSC2815): zero keeps none, a
	// negative value keeps it until the room is purged.
	SetRedactedContentRetention(retention time.Duration)
	// RedactedEventContent returns the JSON of a redacted event of the room
	// as it was before the redaction, or nil if it is not kept (MSC2815).
	RedactedEventContent(ctx context.Context, roomNID types.RoomNID, eventID string) ([]byte, error)
	// ExpireRedactedContent forgets the content of events redacted longer
	// ago than the retention period.
	ExpireRedactedContent(ctx context.Context) (int64, error)
	// UnredactedEventsBySender returns up to limit events of the room sent
	// by senderID that no validated redaction covers, newest first
	// (MSC4194).
	UnredactedEventsBySender(ctx context.Context, roomNID types.RoomNID, senderID spec.SenderID, limit int) ([]types.SenderEvent, error)
	// RedactSenderEventsBetween redacts the events senderID sent to the
	// room that were stored after the event afterNID and before beforeNID,
	// with because as their redacted_because (MSC4293), batch events per
	// transaction, and calls onBatch with the IDs of each batch once it is
	// stored. Events already redacted are left alone.
	RedactSenderEventsBetween(ctx context.Context, roomInfo *types.RoomInfo, senderID spec.SenderID, afterNID, beforeNID types.EventNID, because gomatrixserverlib.PDU, batch int, onBatch func(eventIDs []string) error) error
	// RedactEventBecause redacts one event, with because as its
	// redacted_because, unless it is already redacted (MSC4293).
	RedactEventBecause(ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, because gomatrixserverlib.PDU) error
	// Do we support processing input events for more than one room at a time?
	SupportsConcurrentRoomInputs() bool
	AssignRoomNID(ctx context.Context, roomID spec.RoomID, roomVersion gomatrixserverlib.RoomVersion) (roomNID types.RoomNID, err error)
	// CreateRoomNID allocates the numeric ID of a room this server is
	// creating. It reports false, and allocates nothing, if the room ID is
	// already taken.
	CreateRoomNID(ctx context.Context, roomID spec.RoomID, roomVersion gomatrixserverlib.RoomVersion) (roomNID types.RoomNID, created bool, err error)
	// RoomInfo returns room information for the given room ID, or nil if there is no room.
	RoomInfo(ctx context.Context, roomID string) (*types.RoomInfo, error)
	RoomInfoByNID(ctx context.Context, roomNID types.RoomNID) (*types.RoomInfo, error)
	// Store the room state at an event in the database
	AddState(
		ctx context.Context,
		roomNID types.RoomNID,
		stateBlockNIDs []types.StateBlockNID,
		state []types.StateEntry,
	) (types.StateSnapshotNID, error)
	// AddStateDelta stores a snapshot made of stateBlockNIDs followed by one
	// new block holding delta, keeping every delta entry even when its event
	// already appears in an earlier block.
	AddStateDelta(
		ctx context.Context,
		roomNID types.RoomNID,
		stateBlockNIDs []types.StateBlockNID,
		delta []types.StateEntry,
	) (types.StateSnapshotNID, error)

	MissingAuthPrevEvents(
		ctx context.Context, e gomatrixserverlib.PDU,
	) (missingAuth, missingPrev []string, err error)

	// Look up the state of a room at each event for a list of string event IDs.
	// Returns an error if there is an error talking to the database.
	// The length of []types.StateAtEvent is guaranteed to equal the length of eventIDs if no error is returned.
	// Returns a types.MissingEventError if the room state for the event IDs aren't in the database
	StateAtEventIDs(ctx context.Context, eventIDs []string) ([]types.StateAtEvent, error)
	// Look up the numeric IDs for a list of string event types.
	// Returns a map from string event type to numeric ID for the event type.
	EventTypeNIDs(ctx context.Context, eventTypes []string) (map[string]types.EventTypeNID, error)
	// Look up the numeric IDs for a list of string event state keys.
	// Returns a map from string state key to numeric ID for the state key.
	EventStateKeyNIDs(ctx context.Context, eventStateKeys []string) (map[string]types.EventStateKeyNID, error)
	// Look up the numeric state data IDs for each numeric state snapshot ID
	// The returned slice is sorted by numeric state snapshot ID.
	StateBlockNIDs(ctx context.Context, stateNIDs []types.StateSnapshotNID) ([]types.StateBlockNIDList, error)
	// Look up the state data for each numeric state data ID
	// The returned slice is sorted by numeric state data ID.
	StateEntries(ctx context.Context, stateBlockNIDs []types.StateBlockNID) ([]types.StateEntryList, error)
	// Look up the state data for the state key tuples for each numeric state block ID
	// This is used to fetch a subset of the room state at a snapshot.
	// If a block doesn't contain any of the requested tuples then it can be discarded from the result.
	// The returned slice is sorted by numeric state block ID.
	StateEntriesForTuples(
		ctx context.Context,
		stateBlockNIDs []types.StateBlockNID,
		stateKeyTuples []types.StateKeyTuple,
	) ([]types.StateEntryList, error)
	// Look up the Events for a list of numeric event IDs.
	// Returns a sorted list of events.
	Events(ctx context.Context, roomVersion gomatrixserverlib.RoomVersion, eventNIDs []types.EventNID) ([]types.Event, error)
	// Look up snapshot NID for an event ID string
	SnapshotNIDFromEventID(ctx context.Context, eventID string) (types.StateSnapshotNID, error)
	BulkSelectSnapshotsFromEventIDs(ctx context.Context, eventIDs []string) (map[types.StateSnapshotNID][]string, error)
	// Stores a matrix room event in the database. Returns the room NID, the state snapshot or an error.
	StoreEvent(ctx context.Context, event gomatrixserverlib.PDU, roomInfo *types.RoomInfo, eventTypeNID types.EventTypeNID, eventStateKeyNID types.EventStateKeyNID, authEventNIDs []types.EventNID, isRejected, isOutlier bool) (types.EventNID, types.StateAtEvent, error)
	// Look up the state entries for a list of string event IDs
	// Returns an error if the there is an error talking to the database
	// Returns a types.MissingEventError if the event IDs aren't in the database.
	StateEntriesForEventIDs(ctx context.Context, eventIDs []string, excludeRejected bool) ([]types.StateEntry, error)
	// Look up the string event state keys for a list of numeric event state keys
	// Returns an error if there was a problem talking to the database.
	EventStateKeys(ctx context.Context, eventStateKeyNIDs []types.EventStateKeyNID) (map[types.EventStateKeyNID]string, error)
	// Look up the numeric IDs for a list of events.
	// Returns an error if there was a problem talking to the database.
	EventNIDs(ctx context.Context, eventIDs []string) (map[string]types.EventMetadata, error)
	// Set the state at an event. FIXME TODO: "at"
	SetState(ctx context.Context, eventNID types.EventNID, stateNID types.StateSnapshotNID) error
	// Lookup the event IDs for a batch of event numeric IDs.
	// Returns an error if the retrieval went wrong.
	EventIDs(ctx context.Context, eventNIDs []types.EventNID) (map[types.EventNID]string, error)
	// Opens and returns a room updater, which locks the room and opens a transaction.
	// The GetRoomUpdater must have Commit or Rollback called on it if this doesn't return an error.
	// If this returns an error then no further action is required.
	// IsEventRejected returns true if the event is known and rejected.
	IsEventRejected(ctx context.Context, roomNID types.RoomNID, eventID string) (rejected bool, err error)
	GetRoomUpdater(ctx context.Context, roomInfo *types.RoomInfo) (*shared.RoomUpdater, error)
	// Look up event references for the latest events in the room and the current state snapshot.
	// Returns the latest events, the current state and the maximum depth of the latest events plus 1.
	// Returns an error if there was a problem talking to the database.
	LatestEventIDs(ctx context.Context, roomNID types.RoomNID) ([]string, types.StateSnapshotNID, int64, error)
	// Look up the active invites targeting a user in a room and return the
	// numeric state key IDs for the user IDs who sent them along with the event IDs for the invites.
	// Returns an error if there was a problem talking to the database.
	GetInvitesForUser(ctx context.Context, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID) (senderUserIDs []types.EventStateKeyNID, eventIDs []string, inviteEventJSON []byte, err error)
	// Save a given room alias with the room ID it refers to.
	// Returns an error if there was a problem talking to the database.
	SetRoomAlias(ctx context.Context, alias string, roomID string, creatorUserID string) error
	// Look up the room ID a given alias refers to.
	// Returns an error if there was a problem talking to the database.
	GetRoomIDForAlias(ctx context.Context, alias string) (string, error)
	// Look up all aliases referring to a given room ID.
	// Returns an error if there was a problem talking to the database.
	GetAliasesForRoomID(ctx context.Context, roomID string) ([]string, error)
	// Get the user ID of the creator of an alias.
	// Returns an error if there was a problem talking to the database.
	GetCreatorIDForAlias(ctx context.Context, alias string) (string, error)
	// Remove a given room alias.
	// Returns an error if there was a problem talking to the database.
	RemoveRoomAlias(ctx context.Context, alias string) error
	// Build a membership updater for the target user in a room.
	MembershipUpdater(ctx context.Context, roomID, targetUserID string, targetLocal bool, roomVersion gomatrixserverlib.RoomVersion) (*shared.MembershipUpdater, error)
	// Lookup the membership of a given user in a given room.
	// Returns the numeric ID of the latest membership event sent from this user
	// in this room, along a boolean set to true if the user is still in this room,
	// false if not.
	// Returns an error if there was a problem talking to the database.
	GetMembership(ctx context.Context, roomNID types.RoomNID, requestSenderID spec.SenderID) (membershipEventNID types.EventNID, stillInRoom, isRoomForgotten bool, err error)
	// Lookup the membership event numeric IDs for all user that are or have
	// been members of a given room. Only lookup events of "join" membership if
	// joinOnly is set to true.
	// Returns an error if there was a problem talking to the database.
	GetMembershipEventNIDsForRoom(ctx context.Context, roomNID types.RoomNID, joinOnly bool, localOnly bool) ([]types.EventNID, error)
	// EventsFromIDs looks up the Events for a list of event IDs. Does not error if event was
	// not found.
	// Returns an error if the retrieval went wrong.
	EventsFromIDs(ctx context.Context, roomInfo *types.RoomInfo, eventIDs []string) ([]types.Event, error)
	// PerformPublish publishes or unpublishes a room from the room directory. Returns a database error, if any.
	PublishRoom(ctx context.Context, roomID, appserviceID, networkID string, publish bool) error
	// Returns a list of room IDs for rooms which are published.
	GetPublishedRooms(ctx context.Context, networkID string, includeAllNetworks bool) ([]string, error)
	// Returns whether a given room is published or not.
	GetPublishedRoom(ctx context.Context, roomID string) (bool, error)

	// TODO: factor out - from currentstateserver

	// GetStateEvent returns the state event of a given type for a given room with a given state key
	// If no event could be found, returns nil
	// If there was an issue during the retrieval, returns an error
	GetStateEvent(ctx context.Context, roomID, evType, stateKey string) (*types.HeaderedEvent, error)
	GetStateEventsWithEventType(ctx context.Context, roomID, evType string) ([]*types.HeaderedEvent, error)
	// GetRoomsByMembership returns a list of room IDs matching the provided membership and user ID (as state_key).
	GetRoomsByMembership(ctx context.Context, userID spec.UserID, membership string) ([]string, error)
	// GetBulkStateContent returns all state events which match a given room ID and a given state key tuple. Both must be satisfied for a match.
	// If a tuple has the StateKey of '*' and allowWildcards=true then all state events with the EventType should be returned.
	GetBulkStateContent(ctx context.Context, roomIDs []string, tuples []gomatrixserverlib.StateKeyTuple, allowWildcards bool) ([]tables.StrippedEvent, error)
	// JoinedUsersSetInRooms returns how many times each of the given users appears across the given rooms.
	JoinedUsersSetInRooms(ctx context.Context, roomIDs, userIDs []string, localOnly bool) (map[string]int, error)
	// GetLocalServerInRoom returns true if we think we're in a given room or false otherwise.
	GetLocalServerInRoom(ctx context.Context, roomNID types.RoomNID) (bool, error)
	// AnyLocalMemberNotForgotten reports whether the given room has at least one
	// local membership row with forgotten = false. Used by auto-purge in
	// on_all_forgotten mode.
	AnyLocalMemberNotForgotten(ctx context.Context, roomNID types.RoomNID) (bool, error)
	// GetServerInRoom returns true if we think a server is in a given room or false otherwise.
	GetServerInRoom(ctx context.Context, roomNID types.RoomNID, serverName spec.ServerName) (bool, error)
	// GetKnownUsers searches all users that userID knows about.
	GetKnownUsers(ctx context.Context, userID, searchString string, limit int) ([]string, error)
	// GetJoinedMemberEvents returns the join events of those of userIDs whose
	// current membership in those of roomIDs that exist is join.
	GetJoinedMemberEvents(ctx context.Context, roomIDs, userIDs []string) ([]tables.JoinedMemberEvent, error)
	// UsersSharingRoom returns those of otherUserIDs that have a membership of
	// any kind in a room that userID is joined or invited to, or in a room
	// published in the room directory (MSC4263).
	UsersSharingRoom(ctx context.Context, userID string, otherUserIDs []string) ([]string, error)
	// ForgetRoom sets a flag in the membership table, that the user wishes to forget a specific room.
	// senderID is the room-specific sender ID of the user (equal to the user ID except in pseudo-ID rooms).
	ForgetRoom(ctx context.Context, senderID, roomID string, forget bool) error

	GetHistoryVisibilityState(ctx context.Context, roomInfo *types.RoomInfo, eventID string, domain string) ([]gomatrixserverlib.PDU, error)
	GetLeftUsers(ctx context.Context, userIDs []string) ([]string, error)
	// GetUsersInRooms returns which of the given users are joined, invited or
	// knocking in a room this server knows the membership of.
	GetUsersInRooms(ctx context.Context, userIDs []string) ([]string, error)
	PurgeRoom(ctx context.Context, roomID string) error
	// RetentionRoomIDs returns the IDs of every room the roomserver holds
	// events for, which a retention purge job looks at (MSC1763).
	RetentionRoomIDs(ctx context.Context) ([]string, error)
	// PurgeExpiredEvents deletes up to limit non-state events of the room
	// sent before beforeTS, in event NID order after afterNID, except the
	// room's forward extremities and the last event sent to the output log
	// (MSC1763). It returns the purged event IDs,
	// the NID to continue after, and whether the room has no more
	// candidates. Rooms with partial state are left alone.
	PurgeExpiredEvents(ctx context.Context, roomID string, beforeTS int64, afterNID types.EventNID, limit int) (purged []string, next types.EventNID, done bool, err error)
	// The state block compaction re-encodes old full state blocks as deltas;
	// see shared.Database.PrepareStateCompaction.
	StateCompactionDone(ctx context.Context) (bool, error)
	FinishStateCompaction(ctx context.Context) error
	StateCompactionRoomNIDs(ctx context.Context) ([]types.RoomNID, error)
	PrepareStateCompaction(ctx context.Context, roomNID types.RoomNID, opts shared.StateCompactionOptions, owns func() bool) (shared.StateCompactionResult, error)
	RewriteStateCompactions(ctx context.Context, opts shared.StateCompactionOptions, owns func() bool) (shared.StateCompactionResult, error)
	UpgradeRoom(ctx context.Context, oldRoomID, newRoomID, eventSender string) error

	// GetMembershipForHistoryVisibility queries the membership events for the given eventIDs.
	// Returns a map from (input) eventID -> membership event. If no membership event is found, returns an empty event, resulting in
	// a membership of "leave" when calculating history visibility.
	GetMembershipForHistoryVisibility(
		ctx context.Context, userNID types.EventStateKeyNID, info *types.RoomInfo, eventIDs ...string,
	) (map[string]*types.HeaderedEvent, error)
	GetOrCreateRoomInfo(ctx context.Context, event gomatrixserverlib.PDU) (*types.RoomInfo, error)
	GetRoomVersion(ctx context.Context, roomID string) (gomatrixserverlib.RoomVersion, error)
	GetOrCreateEventTypeNID(ctx context.Context, eventType string) (eventTypeNID types.EventTypeNID, err error)
	GetOrCreateEventStateKeyNID(ctx context.Context, eventStateKey *string) (types.EventStateKeyNID, error)
	MaybeRedactEvent(
		ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, event gomatrixserverlib.PDU, plResolver state.PowerLevelResolver, querier api.QuerySenderIDAPI,
	) (gomatrixserverlib.PDU, gomatrixserverlib.PDU, error)

	// RoomsWithACLs returns all room IDs for rooms with ACLs
	RoomsWithACLs(ctx context.Context) ([]string, error)

	// EmptyRooms returns all rooms that the local server has left.
	EmptyRooms(ctx context.Context) ([]string, error)
	// PurgeableRooms returns the room IDs eligible for auto-purge under the
	// given mode. Returns nil for AutoPurgeNever.
	PurgeableRooms(ctx context.Context, mode config.AutoPurgeMode) ([]string, error)
	// GetBulkStateACLs returns all server ACLs for the given rooms.
	GetBulkStateACLs(ctx context.Context, roomIDs []string) ([]tables.StrippedEvent, error)
	QueryAdminEventReports(ctx context.Context, from uint64, limit uint64, backwards bool, userID string, roomID string) ([]api.QueryAdminEventReportsResponse, int64, error)
	QueryAdminEventReport(ctx context.Context, reportID uint64) (api.QueryAdminEventReportResponse, error)
	AdminDeleteEventReport(ctx context.Context, reportID uint64) error
	InsertReportedRoom(ctx context.Context, roomID, userID, reason string) (int64, error)
	QueryAdminRoomReports(ctx context.Context, from, limit uint64, backwards bool, userID, roomID string) ([]api.QueryAdminRoomReportsResponse, int64, error)
	InsertReportedUser(ctx context.Context, targetUserID, userID, reason string) (int64, error)
	QueryAdminUserReports(ctx context.Context, from, limit uint64, backwards bool, userID, targetUserID string) ([]api.QueryAdminUserReportsResponse, int64, error)
	ClientTransactionEventID(ctx context.Context, roomID, senderID string, sessionID int64, transactionID string) (string, error)
	StoreClientTransaction(ctx context.Context, roomID, senderID string, sessionID int64, transactionID, eventID string) error
	EventSentToOutput(ctx context.Context, eventNID types.EventNID) (bool, error)
	UnvalidateRedaction(ctx context.Context, redactionEventID string) error
	MarkRedactionPublished(ctx context.Context, redactionEventID string) error
	ExpireClientTransactions(ctx context.Context, before time.Time) (int64, error)
	StoreAnnotation(ctx context.Context, roomInfo *types.RoomInfo, event gomatrixserverlib.PDU) error
	// AnnotationExists reports whether the sender has an unredacted annotation
	// of the given event type and key on the target event (MSC2677), other
	// than the event excludeEventID, which may be empty.
	AnnotationExists(ctx context.Context, roomID, targetEventID string, senderID spec.SenderID, eventType, key, excludeEventID string) (bool, error)

	// Partial state methods for MSC3706 faster joins
	// IsRoomPartialState returns true if the room has partial state from a faster join
	IsRoomPartialState(ctx context.Context, roomNID types.RoomNID) (bool, error)
	// GetPartialStateServers returns the list of servers known to be in a partial state room
	GetPartialStateServers(ctx context.Context, roomNID types.RoomNID) ([]string, error)
	// GetPartialStateJoinServer returns the server we joined through for a partial state room
	GetPartialStateJoinServer(ctx context.Context, roomNID types.RoomNID) (string, error)
	// SetRoomPartialState marks a room as having partial state after a faster join
	// deviceListStreamID is the current device list stream position at join time (for device list replay)
	SetRoomPartialState(ctx context.Context, roomNID types.RoomNID, joinEventNID types.EventNID, joinedVia string, serversInRoom []string, deviceListStreamID int64) error
	// ClearRoomPartialState removes the partial state flag from a room after state has been fully synced
	// Returns the device list stream ID that was stored at join time for device list replay
	ClearRoomPartialState(ctx context.Context, roomNID types.RoomNID) (deviceListStreamID int64, err error)
	// GetPartialStateDeviceListStreamID returns the device list stream ID for a partial state room
	GetPartialStateDeviceListStreamID(ctx context.Context, roomNID types.RoomNID) (int64, error)
	// GetAllPartialStateRooms returns all rooms that currently have partial state
	GetAllPartialStateRooms(ctx context.Context) ([]types.RoomNID, error)
	// MarkPartialStateEvent records that the state of an event was calculated
	// from partial state (MSC3902); a join is also recorded as the room's join
	// event unless it has one already.
	MarkPartialStateEvent(ctx context.Context, roomNID types.RoomNID, eventNID types.EventNID, isJoin bool) error
	// PartialStateEventNIDs returns up to limit partial-state events of the room, oldest first.
	PartialStateEventNIDs(ctx context.Context, roomNID types.RoomNID, limit int) ([]types.EventNID, error)
	// PartialStateEvents returns which of the given events have partial state.
	PartialStateEvents(ctx context.Context, eventNIDs []types.EventNID) ([]types.EventNID, error)
	// GetPartialStateJoinEventNID returns the join event of a partial state room, or 0.
	GetPartialStateJoinEventNID(ctx context.Context, roomNID types.RoomNID) (types.EventNID, error)
	// ResyncRepairPendingRooms returns the rooms whose forward extremities still
	// need repairing after a partial state resync.
	ResyncRepairPendingRooms(ctx context.Context) ([]types.RoomNID, error)
	// StateKeyRepairCursor returns the event NID up to which the repair of
	// state events stored under the wrong state key NID has checked events,
	// and false if the repair is not pending.
	StateKeyRepairCursor(ctx context.Context) (types.EventNID, bool, error)
	// MiskeyedStateEventsAfter checks up to limit events after afterEventNID
	// that can be auth events and returns those stored under the wrong state
	// key NID, the last event NID checked and whether none remain.
	MiskeyedStateEventsAfter(ctx context.Context, afterEventNID types.EventNID, limit int) ([]shared.MiskeyedStateEvent, types.EventNID, bool, error)
	// AdvanceStateKeyRepair records the progress of the repair, or ends it.
	AdvanceStateKeyRepair(ctx context.Context, afterEventNID types.EventNID, done bool) error
	// RejectedRecheckCursor returns the room NID up to which the recheck of
	// rejected events has checked rooms, and false if it is not pending.
	RejectedRecheckCursor(ctx context.Context) (types.RoomNID, bool, error)
	// RoomsWithRejectedEventsAfter returns up to limit rooms after
	// afterRoomNID that hold rejected events with state or accepted outlier
	// memberships.
	RoomsWithRejectedEventsAfter(ctx context.Context, afterRoomNID types.RoomNID, limit int) ([]types.RoomNID, error)
	// AdvanceRejectedRecheck records the progress of the recheck, or ends it.
	AdvanceRejectedRecheck(ctx context.Context, afterRoomNID types.RoomNID, done bool) error
	// RoomIDFromNID returns the room ID for a given room NID
	RoomIDFromNID(ctx context.Context, roomNID types.RoomNID) (string, error)
}

type UserRoomKeys interface {
	// InsertUserRoomPrivatePublicKey inserts the given private key as well as the public key for it. This should be used
	// when creating keys locally.
	InsertUserRoomPrivatePublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID, key ed25519.PrivateKey) (result ed25519.PrivateKey, err error)
	// InsertUserRoomPublicKey inserts the given public key, this should be used for users NOT local to this server
	InsertUserRoomPublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID, key ed25519.PublicKey) (result ed25519.PublicKey, err error)
	// SelectUserRoomPrivateKey selects the private key for the given user and room combination
	SelectUserRoomPrivateKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID) (key ed25519.PrivateKey, err error)
	// SelectUserRoomPublicKey selects the public key for the given user and room combination
	SelectUserRoomPublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID) (key ed25519.PublicKey, err error)
	// SelectUserIDsForPublicKeys selects all userIDs for the requested senderKeys. Returns a map from roomID -> map from publicKey to userID.
	// If a senderKey can't be found, it is omitted in the result.
	// TODO: Why is the result map indexed by string not public key?
	// TODO: Shouldn't the input & result map be changed to be indexed by string instead of the RoomID struct?
	SelectUserIDsForPublicKeys(ctx context.Context, publicKeys map[spec.RoomID][]ed25519.PublicKey) (map[spec.RoomID]map[string]string, error)
}

type RoomDatabase interface {
	// RedactSenderEventsBetween redacts the events senderID sent to the
	// room that were stored after the event afterNID and before beforeNID,
	// with because as their redacted_because (MSC4293), batch events per
	// transaction, and calls onBatch with the IDs of each batch once it is
	// stored. Events already redacted are left alone.
	RedactSenderEventsBetween(ctx context.Context, roomInfo *types.RoomInfo, senderID spec.SenderID, afterNID, beforeNID types.EventNID, because gomatrixserverlib.PDU, batch int, onBatch func(eventIDs []string) error) error
	// RedactEventBecause redacts one event, with because as its
	// redacted_because, unless it is already redacted (MSC4293).
	RedactEventBecause(ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, because gomatrixserverlib.PDU) error
	EventDatabase
	UserRoomKeys
	AssignRoomNID(ctx context.Context, roomID spec.RoomID, roomVersion gomatrixserverlib.RoomVersion) (roomNID types.RoomNID, err error)
	// RoomInfo returns room information for the given room ID, or nil if there is no room.
	RoomInfo(ctx context.Context, roomID string) (*types.RoomInfo, error)
	RoomInfoByNID(ctx context.Context, roomNID types.RoomNID) (*types.RoomInfo, error)
	// GetLocalServerInRoom returns true if we think we're in a given room or false otherwise.
	GetLocalServerInRoom(ctx context.Context, roomNID types.RoomNID) (bool, error)
	// IsEventRejected returns true if the event is known and rejected.
	IsEventRejected(ctx context.Context, roomNID types.RoomNID, eventID string) (rejected bool, err error)
	MissingAuthPrevEvents(ctx context.Context, e gomatrixserverlib.PDU) (missingAuth, missingPrev []string, err error)
	UpgradeRoom(ctx context.Context, oldRoomID, newRoomID, eventSender string) error
	GetRoomUpdater(ctx context.Context, roomInfo *types.RoomInfo) (*shared.RoomUpdater, error)
	GetMembershipEventNIDsForRoom(ctx context.Context, roomNID types.RoomNID, joinOnly bool, localOnly bool) ([]types.EventNID, error)
	AnyLocalMemberNotForgotten(ctx context.Context, roomNID types.RoomNID) (bool, error)
	StateBlockNIDs(ctx context.Context, stateNIDs []types.StateSnapshotNID) ([]types.StateBlockNIDList, error)
	StateEntries(ctx context.Context, stateBlockNIDs []types.StateBlockNID) ([]types.StateEntryList, error)
	BulkSelectSnapshotsFromEventIDs(ctx context.Context, eventIDs []string) (map[types.StateSnapshotNID][]string, error)
	StateEntriesForTuples(ctx context.Context, stateBlockNIDs []types.StateBlockNID, stateKeyTuples []types.StateKeyTuple) ([]types.StateEntryList, error)
	AddState(ctx context.Context, roomNID types.RoomNID, stateBlockNIDs []types.StateBlockNID, state []types.StateEntry) (types.StateSnapshotNID, error)
	AddStateDelta(ctx context.Context, roomNID types.RoomNID, stateBlockNIDs []types.StateBlockNID, delta []types.StateEntry) (types.StateSnapshotNID, error)
	LatestEventIDs(ctx context.Context, roomNID types.RoomNID) ([]string, types.StateSnapshotNID, int64, error)
	GetOrCreateRoomInfo(ctx context.Context, event gomatrixserverlib.PDU) (*types.RoomInfo, error)
	GetOrCreateEventTypeNID(ctx context.Context, eventType string) (eventTypeNID types.EventTypeNID, err error)
	GetOrCreateEventStateKeyNID(ctx context.Context, eventStateKey *string) (types.EventStateKeyNID, error)
	GetStateEvent(ctx context.Context, roomID, evType, stateKey string) (*types.HeaderedEvent, error)
	// GetServerInRoom returns true if we think a server is in a given room or false otherwise.
	GetServerInRoom(ctx context.Context, roomNID types.RoomNID, serverName spec.ServerName) (bool, error)
	// IsRoomPartialState returns true if the room has partial state from a faster join (MSC3706)
	IsRoomPartialState(ctx context.Context, roomNID types.RoomNID) (bool, error)
	// GetPartialStateJoinServer returns the server we joined through for a partial state room
	GetPartialStateJoinServer(ctx context.Context, roomNID types.RoomNID) (string, error)
	// ResyncRepairPendingRooms returns the rooms whose forward extremities still
	// need repairing after a partial state resync.
	ResyncRepairPendingRooms(ctx context.Context) ([]types.RoomNID, error)
	// MarkPartialStateEvent records that the state of an event was calculated
	// from partial state (MSC3902); a join is also recorded as the room's join
	// event unless it has one already.
	MarkPartialStateEvent(ctx context.Context, roomNID types.RoomNID, eventNID types.EventNID, isJoin bool) error
	// PartialStateEventNIDs returns up to limit partial-state events of the room, oldest first.
	PartialStateEventNIDs(ctx context.Context, roomNID types.RoomNID, limit int) ([]types.EventNID, error)
	// PartialStateEvents returns which of the given events have partial state.
	PartialStateEvents(ctx context.Context, eventNIDs []types.EventNID) ([]types.EventNID, error)
	// GetPartialStateJoinEventNID returns the join event of a partial state room, or 0.
	GetPartialStateJoinEventNID(ctx context.Context, roomNID types.RoomNID) (types.EventNID, error)
	// StateKeyRepairCursor returns the event NID up to which the repair of
	// state events stored under the wrong state key NID has checked events,
	// and false if the repair is not pending.
	StateKeyRepairCursor(ctx context.Context) (types.EventNID, bool, error)
	// MiskeyedStateEventsAfter checks up to limit events after afterEventNID
	// that can be auth events and returns those stored under the wrong state
	// key NID, the last event NID checked and whether none remain.
	MiskeyedStateEventsAfter(ctx context.Context, afterEventNID types.EventNID, limit int) ([]shared.MiskeyedStateEvent, types.EventNID, bool, error)
	// AdvanceStateKeyRepair records the progress of the repair, or ends it.
	AdvanceStateKeyRepair(ctx context.Context, afterEventNID types.EventNID, done bool) error
	// RoomIDFromNID returns the room ID for a given room NID.
	RoomIDFromNID(ctx context.Context, roomNID types.RoomNID) (string, error)
	// RejectedRecheckCursor returns the room NID up to which the recheck of
	// rejected events has checked rooms, and false if it is not pending.
	RejectedRecheckCursor(ctx context.Context) (types.RoomNID, bool, error)
	// RoomsWithRejectedEventsAfter returns up to limit rooms after
	// afterRoomNID that hold rejected events with state or accepted outlier
	// memberships.
	RoomsWithRejectedEventsAfter(ctx context.Context, afterRoomNID types.RoomNID, limit int) ([]types.RoomNID, error)
	// AdvanceRejectedRecheck records the progress of the recheck, or ends it.
	AdvanceRejectedRecheck(ctx context.Context, afterRoomNID types.RoomNID, done bool) error
	// ClientTransactionEventID returns the event a client transaction produced,
	// or "" if the transaction is unknown.
	ClientTransactionEventID(ctx context.Context, roomID, senderID string, sessionID int64, transactionID string) (string, error)
	// StoreClientTransaction records the event a client transaction produced.
	StoreClientTransaction(ctx context.Context, roomID, senderID string, sessionID int64, transactionID, eventID string) error
	// EventSentToOutput reports whether the event's output events were
	// published and the room updated with it.
	EventSentToOutput(ctx context.Context, eventNID types.EventNID) (bool, error)
	// UnvalidateRedaction marks a redaction as not applied, for one whose
	// output events could not be published, so that MSC4194 offers the
	// event it covers for redaction again.
	UnvalidateRedaction(ctx context.Context, redactionEventID string) error
	// MarkRedactionPublished records that the output events of a redaction
	// were published, so that MSC4194 counts the event it covers as
	// redacted. Until then MSC4194 offers it again.
	MarkRedactionPublished(ctx context.Context, redactionEventID string) error
	// ExpireClientTransactions forgets transactions recorded before the given time.
	ExpireClientTransactions(ctx context.Context, before time.Time) (int64, error)
	// ExpireRedactedContent forgets the content of events redacted longer
	// ago than the retention period (MSC2815).
	ExpireRedactedContent(ctx context.Context) (int64, error)
	// RetentionRoomIDs and PurgeExpiredEvents run retention purge jobs
	// (MSC1763); see Database.
	RetentionRoomIDs(ctx context.Context) ([]string, error)
	PurgeExpiredEvents(ctx context.Context, roomID string, beforeTS int64, afterNID types.EventNID, limit int) (purged []string, next types.EventNID, done bool, err error)
	// The state block compaction re-encodes old full state blocks as deltas;
	// see shared.Database.PrepareStateCompaction.
	StateCompactionDone(ctx context.Context) (bool, error)
	FinishStateCompaction(ctx context.Context) error
	StateCompactionRoomNIDs(ctx context.Context) ([]types.RoomNID, error)
	PrepareStateCompaction(ctx context.Context, roomNID types.RoomNID, opts shared.StateCompactionOptions, owns func() bool) (shared.StateCompactionResult, error)
	RewriteStateCompactions(ctx context.Context, opts shared.StateCompactionOptions, owns func() bool) (shared.StateCompactionResult, error)
	// StoreAnnotation records the event if it is an annotation (MSC2677) that
	// has not been redacted.
	StoreAnnotation(ctx context.Context, roomInfo *types.RoomInfo, event gomatrixserverlib.PDU) error
}

type EventDatabase interface {
	EventTypeNIDs(ctx context.Context, eventTypes []string) (map[string]types.EventTypeNID, error)
	EventStateKeys(ctx context.Context, eventStateKeyNIDs []types.EventStateKeyNID) (map[types.EventStateKeyNID]string, error)
	EventStateKeyNIDs(ctx context.Context, eventStateKeys []string) (map[string]types.EventStateKeyNID, error)
	StateEntriesForEventIDs(ctx context.Context, eventIDs []string, excludeRejected bool) ([]types.StateEntry, error)
	EventNIDs(ctx context.Context, eventIDs []string) (map[string]types.EventMetadata, error)
	SetState(ctx context.Context, eventNID types.EventNID, stateNID types.StateSnapshotNID) error
	StateAtEventIDs(ctx context.Context, eventIDs []string) ([]types.StateAtEvent, error)
	SnapshotNIDFromEventID(ctx context.Context, eventID string) (types.StateSnapshotNID, error)
	EventIDs(ctx context.Context, eventNIDs []types.EventNID) (map[types.EventNID]string, error)
	EventsFromIDs(ctx context.Context, roomInfo *types.RoomInfo, eventIDs []string) ([]types.Event, error)
	Events(ctx context.Context, roomVersion gomatrixserverlib.RoomVersion, eventNIDs []types.EventNID) ([]types.Event, error)
	// MaybeRedactEvent returns the redaction event and the redacted event if this call resulted in a redaction, else an error
	// (nil if there was nothing to do)
	MaybeRedactEvent(
		ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, event gomatrixserverlib.PDU, plResolver state.PowerLevelResolver, querier api.QuerySenderIDAPI,
	) (gomatrixserverlib.PDU, gomatrixserverlib.PDU, error)
	StoreEvent(ctx context.Context, event gomatrixserverlib.PDU, roomInfo *types.RoomInfo, eventTypeNID types.EventTypeNID, eventStateKeyNID types.EventStateKeyNID, authEventNIDs []types.EventNID, isRejected, isOutlier bool) (types.EventNID, types.StateAtEvent, error)
}

type ReportedEvents interface {
	InsertReportedEvent(
		ctx context.Context,
		roomID, eventID, reportingUserID, reason string,
		score int64,
	) (int64, error)
}
