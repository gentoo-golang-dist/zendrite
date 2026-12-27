package tables

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/tidwall/gjson"

	"codefloe.com/pat-s/zendrite/internal/eventutil"
	"codefloe.com/pat-s/zendrite/roomserver/api"
	"codefloe.com/pat-s/zendrite/roomserver/types"
)

var ErrOptimisationNotSupported = errors.New("optimisation not supported")

type EventJSONPair struct {
	EventNID  types.EventNID
	EventJSON []byte
}

type EventJSON interface {
	// Insert the event JSON. On conflict, replace the event JSON with the new value (for redactions).
	InsertEventJSON(ctx context.Context, tx *sql.Tx, eventNID types.EventNID, eventJSON []byte) error
	BulkSelectEventJSON(ctx context.Context, tx *sql.Tx, eventNIDs []types.EventNID) ([]EventJSONPair, error)
}

type EventTypes interface {
	InsertEventTypeNID(ctx context.Context, tx *sql.Tx, eventType string) (types.EventTypeNID, error)
	SelectEventTypeNID(ctx context.Context, tx *sql.Tx, eventType string) (types.EventTypeNID, error)
	BulkSelectEventTypeNID(ctx context.Context, txn *sql.Tx, eventTypes []string) (map[string]types.EventTypeNID, error)
}

type EventStateKeys interface {
	InsertEventStateKeyNID(ctx context.Context, txn *sql.Tx, eventStateKey string) (types.EventStateKeyNID, error)
	SelectEventStateKeyNID(ctx context.Context, txn *sql.Tx, eventStateKey string) (types.EventStateKeyNID, error)
	BulkSelectEventStateKeyNID(ctx context.Context, txn *sql.Tx, eventStateKeys []string) (map[string]types.EventStateKeyNID, error)
	BulkSelectEventStateKey(ctx context.Context, txn *sql.Tx, eventStateKeyNIDs []types.EventStateKeyNID) (map[types.EventStateKeyNID]string, error)
}

type Events interface {
	InsertEvent(
		ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventTypeNID types.EventTypeNID,
		eventStateKeyNID types.EventStateKeyNID, eventID string,
		authEventNIDs []types.EventNID, depth int64, isRejected bool,
	) (types.EventNID, types.StateSnapshotNID, error)
	SelectEvent(ctx context.Context, txn *sql.Tx, eventID string) (types.EventNID, types.StateSnapshotNID, error)
	BulkSelectSnapshotsFromEventIDs(ctx context.Context, txn *sql.Tx, eventIDs []string) (map[types.StateSnapshotNID][]string, error)
	// bulkSelectStateEventByID lookups a list of state events by event ID.
	// If any of the requested events are missing from the database it returns a types.MissingEventError
	BulkSelectStateEventByID(ctx context.Context, txn *sql.Tx, eventIDs []string, excludeRejected bool) ([]types.StateEntry, error)
	BulkSelectStateEventByNID(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID, stateKeyTuples []types.StateKeyTuple) ([]types.StateEntry, error)
	// BulkSelectStateAtEventByID lookups the state at a list of events by event ID.
	// If any of the requested events are missing from the database it returns a types.MissingEventError.
	// If we do not have the state for any of the requested events it returns a types.MissingEventError.
	BulkSelectStateAtEventByID(ctx context.Context, txn *sql.Tx, eventIDs []string) ([]types.StateAtEvent, error)
	UpdateEventState(ctx context.Context, txn *sql.Tx, eventNID types.EventNID, stateNID types.StateSnapshotNID) error
	SelectEventSentToOutput(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) (sentToOutput bool, err error)
	UpdateEventSentToOutput(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) error
	SelectEventID(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) (eventID string, err error)
	BulkSelectStateAtEventAndReference(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID) ([]types.StateAtEventAndReference, error)
	// BulkSelectEventID returns a map from numeric event ID to string event ID.
	BulkSelectEventID(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID) (map[types.EventNID]string, error)
	// BulkSelectEventNIDs returns a map from string event ID to numeric event ID.
	// If an event ID is not in the database then it is omitted from the map.
	BulkSelectEventNID(ctx context.Context, txn *sql.Tx, eventIDs []string) (map[string]types.EventMetadata, error)
	BulkSelectUnsentEventNID(ctx context.Context, txn *sql.Tx, eventIDs []string) (map[string]types.EventMetadata, error)
	SelectMaxEventDepth(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID) (int64, error)
	SelectRoomNIDsForEventNIDs(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID) (roomNIDs map[types.EventNID]types.RoomNID, err error)
	SelectEventRejected(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventID string) (rejected bool, err error)

	SelectRoomsWithEventTypeNID(ctx context.Context, txn *sql.Tx, eventTypeNID types.EventTypeNID) ([]types.RoomNID, error)
	// UpdateEventStateKeyNID changes the state key NID an event is stored under.
	UpdateEventStateKeyNID(ctx context.Context, txn *sql.Tx, eventNID types.EventNID, eventStateKeyNID types.EventStateKeyNID) error
	// SelectRejectedEventNIDsOfType returns the rejected events of a type in a
	// room, in event NID order.
	SelectRejectedEventNIDsOfType(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventTypeNID types.EventTypeNID) ([]types.EventNID, error)
	// SelectAcceptedOutlierEventNIDsOfType returns the accepted outliers of a
	// type in a room, in event NID order.
	SelectAcceptedOutlierEventNIDsOfType(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventTypeNID types.EventTypeNID) ([]types.EventNID, error)
	// SelectRejectedEventNIDs returns the rejected events of a room, in event
	// NID order.
	SelectRejectedEventNIDs(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]types.EventNID, error)
	// UpdateEventRejected marks an accepted event as rejected.
	UpdateEventRejected(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) error
	// UpdateEventUnrejected marks a rejected event as accepted.
	UpdateEventUnrejected(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) error
}

// SenderEvents searches for a sender's events (MSC4194).
type SenderEvents interface {
	// SelectSenderEventCandidates returns up to limit accepted events of the
	// room before beforeNID, newest first, whose JSON contains needle and
	// that no validated redaction covers (MSC4194). Create and redaction
	// events are left out. The caller checks each event's sender.
	SelectSenderEventCandidates(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, needle string, beforeNID types.EventNID, limit int) ([]SenderEventCandidate, error)
}

// SenderEventCandidate is an event that may have been sent by the sender
// whose events MSC4194 redacts.
type SenderEventCandidate struct {
	EventNID  types.EventNID
	EventID   string
	EventJSON []byte
	// Undelivered is true for an event that has state but was never
	// delivered to clients as a new event.
	Undelivered bool
}

// AuthTypeEvent is a stored event of a type that can be an auth event.
type AuthTypeEvent struct {
	EventNID         types.EventNID
	RoomNID          types.RoomNID
	EventTypeNID     types.EventTypeNID
	EventStateKeyNID types.EventStateKeyNID
	EventJSON        []byte
}

// RejectedRecheck holds the progress of the one-off recheck of rejected
// events, room by room.
type RejectedRecheck interface {
	// SelectRejectedRecheckCursor returns the room NID the recheck has
	// checked rooms up to, and false if it is not pending.
	SelectRejectedRecheckCursor(ctx context.Context, txn *sql.Tx) (afterRoomNID types.RoomNID, pending bool, err error)
	UpdateRejectedRecheckCursor(ctx context.Context, txn *sql.Tx, afterRoomNID types.RoomNID) error
	DeleteRejectedRecheck(ctx context.Context, txn *sql.Tx) error
	// SelectRoomsWithRejectedEventsAfter returns up to limit rooms after
	// afterRoomNID that hold rejected events with state or accepted outlier
	// memberships, in NID order.
	SelectRoomsWithRejectedEventsAfter(ctx context.Context, txn *sql.Tx, afterRoomNID types.RoomNID, limit int) ([]types.RoomNID, error)
}

// StateKeyRepair holds the progress of the one-off repair of state events
// stored under the wrong state key NID. It has a row while the repair is
// pending.
type StateKeyRepair interface {
	// SelectStateKeyRepairCursor returns the event NID the repair has
	// checked up to, and false once the repair has finished.
	SelectStateKeyRepairCursor(ctx context.Context, txn *sql.Tx) (afterEventNID types.EventNID, pending bool, err error)
	UpdateStateKeyRepairCursor(ctx context.Context, txn *sql.Tx, afterEventNID types.EventNID) error
	DeleteStateKeyRepair(ctx context.Context, txn *sql.Tx) error
	// SelectAuthTypeEventsAfter returns up to limit events after afterEventNID,
	// in event NID order, whose type can be an auth event (create, power
	// levels, join rules, third party invite and member), with their JSON.
	SelectAuthTypeEventsAfter(ctx context.Context, txn *sql.Tx, afterEventNID types.EventNID, limit int) ([]AuthTypeEvent, error)
}

type Rooms interface {
	InsertRoomNID(ctx context.Context, txn *sql.Tx, roomID string, roomVersion gomatrixserverlib.RoomVersion) (types.RoomNID, error)
	SelectRoomNID(ctx context.Context, txn *sql.Tx, roomID string) (types.RoomNID, error)
	SelectRoomNIDForUpdate(ctx context.Context, txn *sql.Tx, roomID string) (types.RoomNID, error)
	SelectLatestEventNIDs(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]types.EventNID, types.StateSnapshotNID, error)
	SelectLatestEventsNIDsForUpdate(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]types.EventNID, types.EventNID, types.StateSnapshotNID, error)
	UpdateLatestEventNIDs(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventNIDs []types.EventNID, lastEventSentNID types.EventNID, stateSnapshotNID types.StateSnapshotNID) error
	SelectRoomVersionsForRoomNIDs(ctx context.Context, txn *sql.Tx, roomNID []types.RoomNID) (map[types.RoomNID]gomatrixserverlib.RoomVersion, error)
	SelectRoomInfo(ctx context.Context, txn *sql.Tx, roomID string) (*types.RoomInfo, error)
	BulkSelectRoomIDs(ctx context.Context, txn *sql.Tx, roomNIDs []types.RoomNID) ([]string, error)
	BulkSelectRoomNIDs(ctx context.Context, txn *sql.Tx, roomIDs []string) ([]types.RoomNID, error)
	// SelectResyncStateNID returns the state snapshot NID recorded after a partial state resync completed.
	// Returns 0 if the room never completed a partial state resync.
	SelectResyncStateNID(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (types.StateSnapshotNID, error)
	// UpdateResyncStateNID records the state snapshot NID after a partial state resync completes.
	// This is used to detect and prevent state regressions from out-of-order events.
	UpdateResyncStateNID(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, resyncStateNID types.StateSnapshotNID) error
	// SelectResyncRepairPending returns the rooms whose forward extremities still
	// need repairing after a partial state resync completed before the repair existed.
	SelectResyncRepairPending(ctx context.Context, txn *sql.Tx) ([]types.RoomNID, error)
	// ClearResyncRepairPending marks a room's forward extremities as repaired.
	ClearResyncRepairPending(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) error
}

type StateSnapshot interface {
	InsertState(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, stateBlockNIDs types.StateBlockNIDs) (stateNID types.StateSnapshotNID, err error)
	BulkSelectStateBlockNIDs(ctx context.Context, txn *sql.Tx, stateNIDs []types.StateSnapshotNID) ([]types.StateBlockNIDList, error)
	// BulkSelectStateForHistoryVisibility is a PostgreSQL-only optimisation for finding
	// which users are in a room faster than having to load the entire room state. In the
	// case of SQLite, this will return tables.ErrOptimisationNotSupported.
	BulkSelectStateForHistoryVisibility(ctx context.Context, txn *sql.Tx, stateSnapshotNID types.StateSnapshotNID, domain string) ([]types.EventNID, error)

	BulkSelectMembershipForHistoryVisibility(
		ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, roomInfo *types.RoomInfo, eventIDs ...string,
	) (map[string]*types.HeaderedEvent, error)
}

type StateBlock interface {
	BulkInsertStateData(ctx context.Context, txn *sql.Tx, entries types.StateEntries) (types.StateBlockNID, error)
	BulkSelectStateBlockEntries(ctx context.Context, txn *sql.Tx, stateBlockNIDs types.StateBlockNIDs) ([][]types.EventNID, error)
	// BulkSelectFilteredStateBlockEntries(ctx context.Context, stateBlockNIDs []types.StateBlockNID, stateKeyTuples []types.StateKeyTuple) ([]types.StateEntryList, error)
}

type RoomAliases interface {
	InsertRoomAlias(ctx context.Context, txn *sql.Tx, alias string, roomID string, creatorUserID string) (err error)
	SelectRoomIDFromAlias(ctx context.Context, txn *sql.Tx, alias string) (roomID string, err error)
	SelectAliasesFromRoomID(ctx context.Context, txn *sql.Tx, roomID string) ([]string, error)
	SelectCreatorIDFromAlias(ctx context.Context, txn *sql.Tx, alias string) (creatorID string, err error)
	DeleteRoomAlias(ctx context.Context, txn *sql.Tx, alias string) (err error)
}

type PreviousEvents interface {
	InsertPreviousEvent(ctx context.Context, txn *sql.Tx, previousEventID string, eventNID types.EventNID) error
	// Check if the event reference exists
	// Returns sql.ErrNoRows if the event reference doesn't exist.
	SelectPreviousEventExists(ctx context.Context, txn *sql.Tx, eventID string) error
}

type Invites interface {
	InsertInviteEvent(ctx context.Context, txn *sql.Tx, inviteEventID string, roomNID types.RoomNID, targetUserNID, senderUserNID types.EventStateKeyNID, inviteEventJSON []byte) (bool, error)
	UpdateInviteRetired(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID) ([]string, error)
	// SelectInviteActiveForUserInRoom returns a list of sender state key NIDs and invite event IDs matching those nids.
	SelectInviteActiveForUserInRoom(ctx context.Context, txn *sql.Tx, targetUserNID types.EventStateKeyNID, roomNID types.RoomNID) ([]types.EventStateKeyNID, []string, []byte, error)
}

type ReportedEvents interface {
	InsertReportedEvent(
		ctx context.Context,
		txn *sql.Tx,
		roomNID types.RoomNID,
		eventNID types.EventNID,
		reportingUserID types.EventStateKeyNID,
		eventSenderID types.EventStateKeyNID,
		reason string,
		score int64,
	) (int64, error)
	SelectReportedEvents(
		ctx context.Context,
		txn *sql.Tx,
		from, limit uint64,
		backwards bool,
		reportingUserID types.EventStateKeyNID,
		roomNID types.RoomNID,
	) ([]api.QueryAdminEventReportsResponse, int64, error)
	SelectReportedEvent(
		ctx context.Context,
		txn *sql.Tx,
		reportID uint64,
	) (api.QueryAdminEventReportResponse, error)
	DeleteReportedEvent(ctx context.Context, txn *sql.Tx, reportID uint64) error
}

// ReportedRooms stores room reports (MSC4151).
type ReportedRooms interface {
	InsertReportedRoom(ctx context.Context, txn *sql.Tx, roomID, userID, reason string) (int64, error)
	// SelectReportedRooms returns a page of reports, filtered by reporting
	// user and room when they are not empty, and the number of matches.
	SelectReportedRooms(ctx context.Context, txn *sql.Tx, from, limit uint64, backwards bool, userID, roomID string) ([]api.QueryAdminRoomReportsResponse, int64, error)
}

// ReportedUsers stores user reports (MSC4260).
type ReportedUsers interface {
	InsertReportedUser(ctx context.Context, txn *sql.Tx, targetUserID, userID, reason string) (int64, error)
	// SelectReportedUsers returns a page of reports, filtered by reporting
	// and reported user when they are not empty, and the number of matches.
	SelectReportedUsers(ctx context.Context, txn *sql.Tx, from, limit uint64, backwards bool, userID, targetUserID string) ([]api.QueryAdminUserReportsResponse, int64, error)
}

// JoinedMemberEvent is the m.room.member event that joined a user to a room.
type JoinedMemberEvent struct {
	RoomID      string
	RoomVersion gomatrixserverlib.RoomVersion
	UserID      string
	EventJSON   []byte
}

type MembershipState int64

const (
	MembershipStateLeaveOrBan MembershipState = 1
	MembershipStateInvite     MembershipState = 2
	MembershipStateJoin       MembershipState = 3
	MembershipStateKnock      MembershipState = 4
)

type Membership interface {
	InsertMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID, localTarget bool) error
	SelectMembershipForUpdate(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID) (MembershipState, error)
	SelectMembershipFromRoomAndTarget(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID) (types.EventNID, MembershipState, bool, error)
	SelectMembershipsFromRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, localOnly bool) (eventNIDs []types.EventNID, err error)
	SelectMembershipsFromRoomAndMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, membership MembershipState, localOnly bool) (eventNIDs []types.EventNID, err error)
	UpdateMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID, senderUserNID types.EventStateKeyNID, membership MembershipState, eventNID types.EventNID, forgotten bool) (bool, error)
	SelectRoomsWithMembership(ctx context.Context, txn *sql.Tx, userID types.EventStateKeyNID, membershipState MembershipState) ([]types.RoomNID, error)
	// SelectJoinedUsersSetForRooms returns how many times each of the given users appears across the given rooms.
	SelectJoinedUsersSetForRooms(ctx context.Context, txn *sql.Tx, roomNIDs []types.RoomNID, userNIDs []types.EventStateKeyNID, localOnly bool) (map[types.EventStateKeyNID]int, error)
	SelectKnownUsers(ctx context.Context, txn *sql.Tx, userID types.EventStateKeyNID, searchString string, limit int) ([]string, error)
	// SelectUsersSharingRoom returns those of otherNIDs that have a membership
	// of any kind in a room that userNID is joined or invited to, or in a room
	// published in the room directory.
	SelectUsersSharingRoom(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, otherNIDs []types.EventStateKeyNID) ([]types.EventStateKeyNID, error)
	// SelectJoinedMemberEvents returns the join events of those of userIDs
	// whose current membership is join in those of roomIDs that exist.
	SelectJoinedMemberEvents(ctx context.Context, txn *sql.Tx, roomIDs, userIDs []string) ([]JoinedMemberEvent, error)
	UpdateForgetMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID, forget bool) error
	SelectLocalServerInRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (bool, error)
	SelectServerInRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, serverName spec.ServerName) (bool, error)
	// SelectAnyLocalMemberNotForgotten reports whether the given room has
	// at least one local membership row where forgotten = false. Any
	// membership state (join, invite, knock, leave, ban) counts as long as
	// the user has not forgotten it.
	SelectAnyLocalMemberNotForgotten(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (bool, error)
	// SelectAnyLocalMembership reports whether the given room has any local
	// membership row, in any state and whether forgotten or not.
	SelectAnyLocalMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (bool, error)
	DeleteMembership(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetUserNID types.EventStateKeyNID) error
	SelectJoinedUsers(ctx context.Context, txn *sql.Tx, targetUserNIDs []types.EventStateKeyNID) ([]types.EventStateKeyNID, error)
}

// ClientTransactions records which event a client's transaction ID produced,
// so that a retry of the same transaction does not store a second event even
// when it reaches another process after an HA takeover.
type ClientTransactions interface {
	InsertClientTransaction(ctx context.Context, txn *sql.Tx, roomID, senderID string, sessionID int64, transactionID, eventID string, insertedTS int64) error
	SelectClientTransactionEventID(ctx context.Context, txn *sql.Tx, roomID, senderID string, sessionID int64, transactionID string) (string, error)
	DeleteClientTransactionsBefore(ctx context.Context, txn *sql.Tx, insertedTS int64) (int64, error)
}

// Annotations indexes the m.annotation relations (MSC2677) of accepted,
// unredacted events, so that a user can be stopped from sending the same
// annotation twice.
type Annotations interface {
	// InsertAnnotation records an annotation unless a validated redaction of
	// it is already known.
	InsertAnnotation(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, annotationEventID, targetEventID, senderID, eventType, key string) error
	// SelectAnnotationExists reports whether a matching annotation other than
	// excludeEventID is recorded.
	SelectAnnotationExists(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, targetEventID, senderID, eventType, key, excludeEventID string) (bool, error)
	DeleteAnnotation(ctx context.Context, txn *sql.Tx, annotationEventID string) error
}

// RedactedContent keeps the JSON of redacted events as it was before the
// redaction, for the room moderators who may view it (MSC2815).
type RedactedContent interface {
	// InsertRedactedContent records the original JSON of a redacted event,
	// keeping a row already recorded for it.
	InsertRedactedContent(ctx context.Context, txn *sql.Tx, eventNID types.EventNID, roomNID types.RoomNID, eventJSON []byte, redactedTS int64) error
	// SelectRedactedContent returns the original JSON of the event if it was
	// redacted at or after notBeforeTS, or nil.
	SelectRedactedContent(ctx context.Context, txn *sql.Tx, eventNID types.EventNID, notBeforeTS int64) ([]byte, error)
	// DeleteRedactedContentBefore forgets the content of events redacted
	// before redactedTS.
	DeleteRedactedContentBefore(ctx context.Context, txn *sql.Tx, redactedTS int64) (int64, error)
}

// ErasedUsers records local users who asked for erasure when deactivating
// their account (MSC4025).
type ErasedUsers interface {
	InsertErasedUser(ctx context.Context, txn *sql.Tx, userID string, erasedTS int64) error
	DeleteErasedUser(ctx context.Context, txn *sql.Tx, userID string) error
	// SelectErasedUsers returns the subset of userIDs that is erased.
	SelectErasedUsers(ctx context.Context, txn *sql.Tx, userIDs []string) (map[string]struct{}, error)
}

type Published interface {
	UpsertRoomPublished(ctx context.Context, txn *sql.Tx, roomID, appserviceID, networkID string, published bool) (err error)
	SelectPublishedFromRoomID(ctx context.Context, txn *sql.Tx, roomID string) (published bool, err error)
	SelectAllPublishedRooms(ctx context.Context, txn *sql.Tx, networkdID string, published, includeAllNetworks bool) ([]string, error)
}

type RedactionInfo struct {
	// whether this redaction is validated (we have both events)
	Validated bool
	// the ID of the event being redacted
	RedactsEventID string
	// the ID of the redaction event
	RedactionEventID string
}

type Redactions interface {
	InsertRedaction(ctx context.Context, txn *sql.Tx, info RedactionInfo) error
	// SelectRedactionInfoByRedactionEventID returns the redaction info for the given redaction event ID, or nil if there is no match.
	SelectRedactionInfoByRedactionEventID(ctx context.Context, txn *sql.Tx, redactionEventID string) (*RedactionInfo, error)
	// SelectRedactionInfoByEventBeingRedacted returns the redaction info for the given redacted event ID, or nil if there is no match.
	SelectRedactionInfoByEventBeingRedacted(ctx context.Context, txn *sql.Tx, eventID string) (*RedactionInfo, error)
	// Mark this redaction event as having been validated. This means we have both sides of the redaction and have
	// successfully redacted the event JSON.
	MarkRedactionValidated(ctx context.Context, txn *sql.Tx, redactionEventID string, validated bool) error
	// MarkRedactionPublished records that the output events of a redaction
	// were published, so that MSC4194 counts the event it covers as redacted.
	MarkRedactionPublished(ctx context.Context, txn *sql.Tx, redactionEventID string) error
}

type Purge interface {
	PurgeRoom(
		ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, roomID string,
	) error
}

// ExpiredEventCandidate is a non-state event that may be past its room's
// retention policy (MSC1763).
type ExpiredEventCandidate struct {
	EventNID  types.EventNID
	EventID   string
	EventJSON []byte
}

// RetentionPurge deletes events past their room's retention policy.
type RetentionPurge interface {
	// SelectExpiredEventCandidates returns up to limit non-state events of
	// the room with an event NID above afterNID, in NID order, that may
	// have an origin_server_ts before beforeTS. It may return newer events,
	// so the caller checks the timestamp.
	SelectExpiredEventCandidates(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, afterNID types.EventNID, beforeTS int64, limit int) ([]ExpiredEventCandidate, error)
	// PurgeEvent deletes a non-state event and the rows that refer to it.
	PurgeEvent(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, roomID string, eventNID types.EventNID, eventID string) error
}

// PartialState tracks rooms with partial state from MSC3706 faster joins.
type PartialState interface {
	// InsertPartialStateRoom inserts a new partial state room entry
	// deviceListStreamID is the current device list stream position at the time of the partial state join
	InsertPartialStateRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, joinEventNID types.EventNID, joinedVia string, serversInRoom []string, deviceListStreamID int64) error
	// SelectPartialStateRoom returns true if the room has partial state
	SelectPartialStateRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (bool, error)
	// SelectPartialStateServers returns the servers known to be in a partial state room
	SelectPartialStateServers(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]string, error)
	// SelectAllPartialStateRooms returns all rooms with partial state
	SelectAllPartialStateRooms(ctx context.Context, txn *sql.Tx) ([]types.RoomNID, error)
	// SelectDeviceListStreamID returns the device list stream ID stored when the room entered partial state
	SelectDeviceListStreamID(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (int64, error)
	// SelectPartialStateJoinedVia returns the server we joined through for a partial state room
	SelectPartialStateJoinedVia(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (string, error)
	// DeletePartialStateRoom removes a room from partial state tracking and returns the stored device list stream ID
	DeletePartialStateRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (int64, error)
	// UpdatePartialStateJoinEventNID records the join event of a partial state room, unless one is recorded already
	UpdatePartialStateJoinEventNID(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, joinEventNID types.EventNID) error
	// SelectPartialStateJoinEventNID returns the join event of a partial state room, or 0
	SelectPartialStateJoinEventNID(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (types.EventNID, error)
}

// PartialStateEvents tracks the events whose state was calculated from
// partial state after a faster join (MSC3706, MSC3902), until the
// partial-state resync recalculates it from the full state.
type PartialStateEvents interface {
	InsertPartialStateEvent(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, eventNID types.EventNID) error
	DeletePartialStateEvent(ctx context.Context, txn *sql.Tx, eventNID types.EventNID) error
	DeletePartialStateEventsForRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) error
	// SelectPartialStateEventsForRoom returns up to limit partial-state events of the room, oldest first.
	SelectPartialStateEventsForRoom(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, limit int) ([]types.EventNID, error)
	// SelectPartialStateEvents returns which of the given events have partial state.
	SelectPartialStateEvents(ctx context.Context, txn *sql.Tx, eventNIDs []types.EventNID) ([]types.EventNID, error)
	SelectPartialStateEventCount(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) (int64, error)
}

type UserRoomKeys interface {
	// InsertUserRoomPrivatePublicKey inserts the given private key as well as the public key for it. This should be used
	// when creating keys locally.
	InsertUserRoomPrivatePublicKey(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, roomNID types.RoomNID, key ed25519.PrivateKey) (ed25519.PrivateKey, error)
	// InsertUserRoomPublicKey inserts the given public key, this should be used for users NOT local to this server
	InsertUserRoomPublicKey(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, roomNID types.RoomNID, key ed25519.PublicKey) (ed25519.PublicKey, error)
	// SelectUserRoomPrivateKey selects the private key for the given user and room combination
	SelectUserRoomPrivateKey(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, roomNID types.RoomNID) (ed25519.PrivateKey, error)
	// SelectUserRoomPublicKey selects the public key for the given user and room combination
	SelectUserRoomPublicKey(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID, roomNID types.RoomNID) (ed25519.PublicKey, error)
	// BulkSelectUserNIDs selects all userIDs for the requested senderKeys. Returns a map from publicKey -> types.UserRoomKeyPair.
	// If a senderKey can't be found, it is omitted in the result.
	BulkSelectUserNIDs(ctx context.Context, txn *sql.Tx, senderKeys map[types.RoomNID][]ed25519.PublicKey) (map[string]types.UserRoomKeyPair, error)
	// SelectAllPublicKeysForUser returns all known public keys for a user. Returns a map from room NID -> public key
	SelectAllPublicKeysForUser(ctx context.Context, txn *sql.Tx, userNID types.EventStateKeyNID) (map[types.RoomNID]ed25519.PublicKey, error)
}

// StrippedEvent represents a stripped event for returning extracted content values.
type StrippedEvent struct {
	RoomID       string
	EventType    string
	StateKey     string
	ContentValue string
}

// ExtractContentValue from the given state event. For example, given an m.room.name event with:
// content: { name: "Foo" }
// this returns "Foo".
func ExtractContentValue(ev *types.HeaderedEvent) string {
	content := ev.Content()
	key := ""
	switch ev.Type() {
	case spec.MRoomCreate:
		// Return the entire content so consumers can extract room_type, creator, etc.
		// This is needed for MSC3266 room summary to determine if a room is a space.
		return string(content)
	case spec.MRoomCanonicalAlias:
		key = "alias"
	case spec.MRoomHistoryVisibility:
		key = "history_visibility"
	case spec.MRoomJoinRules:
		key = "join_rule"
	case spec.MRoomEncryption:
		key = "algorithm"
	case spec.MRoomMember:
		key = "membership"
	case spec.MRoomName:
		key = "name"
	case "m.room.avatar":
		key = "url"
	case "m.room.topic":
		return eventutil.PlainTextTopic(content)
	case "m.room.guest_access":
		key = "guest_access"
	case "m.room.server_acl":
		// We need the entire content and not only one key, so we can use it
		// on startup to generate the ACLs. This is merely a workaround.
		return string(content)
	}
	result := gjson.GetBytes(content, key)
	if !result.Exists() {
		return ""
	}
	// this returns the empty string if this is not a string type
	return result.Str
}

// The states of a state block compaction plan.
const (
	// StateCompactionPrepared: every snapshot that starts with the block also
	// holds the base block just before it, and the block still holds its full
	// state.
	StateCompactionPrepared = "prepared"
	// StateCompactionRewritten: the block holds only its differences from
	// the base block.
	StateCompactionRewritten = "rewritten"
	// StateCompactionAbandoned: the block keeps its full state for good.
	StateCompactionAbandoned = "abandoned"
)

// StateCompactionPlan records that a state block holding a full room state is
// re-encoded as its differences from an earlier base block of the same room.
type StateCompactionPlan struct {
	BlockNID types.StateBlockNID
	RoomNID  types.RoomNID
	BaseNID  types.StateBlockNID
	// PreparedAt is when, in Unix milliseconds, the base block was last added
	// to snapshots that start with the block.
	PreparedAt int64
	State      string
}

// StateCompaction stores the plans of the state block compaction and gives it
// guarded access to the snapshots and blocks it rewrites.
type StateCompaction interface {
	// InsertPlan stores a plan and reports false if the block has one.
	InsertPlan(ctx context.Context, txn *sql.Tx, plan StateCompactionPlan) (bool, error)
	SelectPlans(ctx context.Context, txn *sql.Tx, state string) ([]StateCompactionPlan, error)
	SelectRoomPlans(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]StateCompactionPlan, error)
	// LockPlan returns the block's plan, locking it until txn ends where the
	// database supports row locks, or nil if there is none.
	LockPlan(ctx context.Context, txn *sql.Tx, blockNID types.StateBlockNID) (*StateCompactionPlan, error)
	UpdatePlan(ctx context.Context, txn *sql.Tx, blockNID types.StateBlockNID, state string, preparedAt int64) error
	// SelectBases returns the base of each given block whose plan is
	// prepared or rewritten: a snapshot holding such a block needs its base
	// just before it.
	SelectBases(ctx context.Context, txn *sql.Tx, blockNIDs []types.StateBlockNID) (map[types.StateBlockNID]types.StateBlockNID, error)
	// SelectDone reports whether the compaction has finished for good.
	SelectDone(ctx context.Context, txn *sql.Tx) (bool, error)
	InsertDone(ctx context.Context, txn *sql.Tx) error

	SelectRoomNIDs(ctx context.Context, txn *sql.Tx) ([]types.RoomNID, error)
	SelectRoomSnapshots(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID) ([]types.StateBlockNIDList, error)
	SelectSnapshotsWithBlock(ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, blockNID types.StateBlockNID) ([]types.StateBlockNIDList, error)
	// UpdateSnapshotBlocks replaces the blocks of a snapshot that still has
	// oldBlocks, and its hash, and reports whether it did.
	UpdateSnapshotBlocks(ctx context.Context, txn *sql.Tx, snapshotNID types.StateSnapshotNID, oldBlocks, newBlocks types.StateBlockNIDs) (bool, error)
	SnapshotExists(ctx context.Context, txn *sql.Tx, blocks types.StateBlockNIDs) (bool, error)
	// UpdateBlockEvents replaces the events of a block that still holds
	// oldEvents, and its hash, and reports whether it did. Both lists are in
	// the order blocks store them.
	UpdateBlockEvents(ctx context.Context, txn *sql.Tx, blockNID types.StateBlockNID, oldEvents, newEvents types.EventNIDs) (bool, error)
	BlockExists(ctx context.Context, txn *sql.Tx, events types.EventNIDs) (bool, error)
	// SelectOldestTransactionStart returns when, in Unix milliseconds, the
	// oldest open transaction of another client of the database started,
	// and false if there is none or the database cannot tell.
	SelectOldestTransactionStart(ctx context.Context, txn *sql.Tx) (int64, bool, error)
}
