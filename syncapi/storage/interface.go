// Copyright 2024 New Vector Ltd.
// Copyright 2020 The Matrix.org Foundation C.I.C.
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package storage

import (
	"context"
	"database/sql"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"

	"codefloe.com/pat-s/zendrite/internal/eventutil"
	"codefloe.com/pat-s/zendrite/internal/sqlutil"
	"codefloe.com/pat-s/zendrite/roomserver/api"
	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
	"codefloe.com/pat-s/zendrite/syncapi/storage/shared"
	"codefloe.com/pat-s/zendrite/syncapi/storage/tables"
	"codefloe.com/pat-s/zendrite/syncapi/synctypes"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	userapi "codefloe.com/pat-s/zendrite/userapi/api"
)

type DatabaseTransaction interface {
	// EventsByTimestamp returns candidates in timestamp order, including backfilled events.
	EventsByTimestamp(ctx context.Context, roomID string, timestamp int64, afterID types.StreamPosition, backwards bool, limit int) ([]types.StreamEvent, error)
	sqlutil.Transaction
	SharedUsers

	MaxStreamPositionForPDUs(ctx context.Context) (types.StreamPosition, error)
	// LatestSyncEventAfter returns the newest event after the given position
	// that a sync can return, or 0 if there is none.
	LatestSyncEventAfter(ctx context.Context, after types.StreamPosition) (types.StreamPosition, error)
	MaxStreamPositionForReceipts(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForInvites(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForAccountData(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForSendToDeviceMessages(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForNotificationData(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForPresence(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForRelations(ctx context.Context) (types.StreamPosition, error)
	MaxStreamPositionForStickyEvents(ctx context.Context) (types.StreamPosition, error)
	// StickyEventsInRooms returns the MSC4354 sticky events in the given rooms
	// that are unexpired at now, with stream positions after from and up to
	// and including to, in stream order. A limit of zero or less returns them all.
	StickyEventsInRooms(ctx context.Context, roomIDs []string, from, to types.StreamPosition, now spec.Timestamp, limit int) ([]types.StickyEvent, error)
	// StickyEventsByID returns those of the given events that are unexpired
	// MSC4354 sticky events at now.
	StickyEventsByID(ctx context.Context, eventIDs []string, now spec.Timestamp) ([]types.StickyEvent, error)
	MaxStreamPositionForProfileUpdates(ctx context.Context) (types.StreamPosition, error)
	// ProfileUpdatesInRange returns at most limit changes to local users'
	// profiles with positions after from and up to and including to, in
	// stream order (MSC4262).
	ProfileUpdatesInRange(ctx context.Context, from, to types.StreamPosition, limit int) ([]types.ProfileUpdate, error)

	CurrentState(ctx context.Context, roomID string, stateFilterPart *synctypes.StateFilter, excludeEventIDs []string) ([]*rstypes.HeaderedEvent, error)
	GetStateDeltasForFullStateSync(ctx context.Context, device *userapi.Device, r types.Range, userID string, stateFilter *synctypes.StateFilter, rsAPI api.SyncRoomserverAPI) ([]types.StateDelta, []string, error)
	GetStateDeltas(ctx context.Context, device *userapi.Device, r types.Range, userID string, stateFilter *synctypes.StateFilter, rsAPI api.SyncRoomserverAPI) ([]types.StateDelta, []string, error)
	// RoomStateDelta returns the state events of one room added within the
	// range that are still part of its state at the end of the range.
	RoomStateDelta(ctx context.Context, device *userapi.Device, roomID string, r types.Range, stateFilter *synctypes.StateFilter, rsAPI api.SyncRoomserverAPI) ([]*rstypes.HeaderedEvent, error)
	RoomIDsWithMembership(ctx context.Context, userID string, membership string) ([]string, error)
	// KickedRoomIDs returns rooms where the user was kicked (leave membership where sender != user).
	// Per MSC4186/Synapse behavior, kicked rooms should be included in the sliding sync room list.
	KickedRoomIDs(ctx context.Context, userID string) ([]string, error)
	MembershipCount(ctx context.Context, roomID, membership string, pos types.StreamPosition) (int, error)
	GetRoomSummary(ctx context.Context, roomID, userID string) (summary *types.Summary, err error)
	// MembershipCounts is MembershipCount for many rooms and memberships,
	// keyed by room ID and membership. Zero counts are absent.
	MembershipCounts(ctx context.Context, roomIDs, memberships []string, pos types.StreamPosition) (map[string]map[string]int, error)
	// GetRoomSummaries is GetRoomSummary for many rooms, keyed by room ID.
	GetRoomSummaries(ctx context.Context, roomIDs []string, userID string) (map[string]*types.Summary, error)
	// MembershipsForUser is SelectMembershipForUser for many rooms, each at
	// the position at the same index. Rooms in which the user has no
	// membership at that position are absent.
	MembershipsForUser(ctx context.Context, userID string, roomIDs []string, positions []int64) (map[string]types.MembershipAt, error)
	RecentEvents(ctx context.Context, roomIDs []string, r types.Range, eventFilter *synctypes.RoomEventFilter, chronologicalOrder bool, onlySyncEvents bool) (map[string]types.RecentEvents, error)
	// RecentEventsByTopology returns the latest events of each room up to the stream
	// position `to` in topological order, oldest first, for the timeline of a room
	// a sync sends for the first time (MSC4445). Events kept from sync are left out.
	RecentEventsByTopology(ctx context.Context, roomIDs []string, to types.StreamPosition, eventFilter *synctypes.RoomEventFilter) (map[string]types.RecentEvents, error)
	// RoomsWithEventsSince returns a list of room IDs that have events with stream_position > since
	// This is used for incremental sync to filter rooms that haven't changed
	RoomsWithEventsSince(ctx context.Context, roomIDs []string, since types.StreamPosition) ([]string, error)
	// MaxStreamPositionsForRooms returns the maximum stream position (latest event) for each room.
	// This is used by sliding sync to sort rooms by activity (bump_stamp).
	MaxStreamPositionsForRooms(ctx context.Context, roomIDs []string) (map[string]types.StreamPosition, error)
	GetBackwardTopologyPos(ctx context.Context, events []*rstypes.HeaderedEvent) (types.TopologyToken, error)
	PositionInTopology(ctx context.Context, eventID string) (pos types.StreamPosition, spos types.StreamPosition, err error)
	InviteEventsInRange(ctx context.Context, targetUserID string, r types.Range) (map[string]*rstypes.HeaderedEvent, map[string]*rstypes.HeaderedEvent, types.StreamPosition, error)
	// RoomsWithInvitesSince returns a list of room IDs that have invite events for the user with stream position > since
	// Used for incremental sync to filter rooms with invite changes
	RoomsWithInvitesSince(ctx context.Context, targetUserID string, roomIDs []string, since types.StreamPosition) ([]string, error)
	PeeksInRange(ctx context.Context, userID, deviceID string, r types.Range) (peeks []types.Peek, err error)
	RoomReceiptsAfter(ctx context.Context, roomIDs []string, streamPos types.StreamPosition) (types.StreamPosition, []types.OutputReceiptEvent, error)
	// SelectConnectionReceiptState returns the current receipts of the rooms
	// and what a sliding sync connection holds of them (MSC4551).
	SelectConnectionReceiptState(ctx context.Context, connectionKey int64, roomIDs []string) (*types.ConnectionReceiptState, error)
	// AllJoinedUsersInRooms returns a map of room ID to a list of all joined user IDs.
	AllJoinedUsersInRooms(ctx context.Context) (map[string][]string, error)
	// AllJoinedUsersInRoom returns a map of room ID to a list of all joined user IDs for a given room.
	AllJoinedUsersInRoom(ctx context.Context, roomIDs []string) (map[string][]string, error)
	// AllPeekingDevicesInRooms returns a map of room ID to a list of all peeking devices.
	AllPeekingDevicesInRooms(ctx context.Context) (map[string][]types.PeekingDevice, error)
	// Events lookups a list of event by their event ID.
	// Returns a list of events matching the requested IDs found in the database.
	// If an event is not found in the database then it will be omitted from the list.
	// Returns an error if there was a problem talking with the database.
	// Does not include any transaction IDs in the returned events.
	Events(ctx context.Context, eventIDs []string) ([]*rstypes.HeaderedEvent, error)
	// EventsForDevice is Events, but adds the transaction ID to the unsigned
	// section of the events the given device sent.
	EventsForDevice(ctx context.Context, device *userapi.Device, eventIDs []string, rsAPI api.SyncRoomserverAPI) ([]*rstypes.HeaderedEvent, error)
	// GetStateEvent returns the Matrix state event of a given type for a given room with a given state key
	// If no event could be found, returns nil
	// If there was an issue during the retrieval, returns an error
	GetStateEvent(ctx context.Context, roomID, evType, stateKey string) (*rstypes.HeaderedEvent, error)
	// GetStateEvents is GetStateEvent for many type and state key pairs at
	// once, keyed by pair. Pairs with no current state are absent.
	GetStateEvents(ctx context.Context, roomID string, keys []gomatrixserverlib.StateKeyTuple) (map[gomatrixserverlib.StateKeyTuple]*rstypes.HeaderedEvent, error)
	// GetStateEventsForRoom fetches the state events for a given room.
	// Returns an empty slice if no state events could be found for this room.
	// Returns an error if there was an issue with the retrieval.
	GetStateEventsForRoom(ctx context.Context, roomID string, stateFilterPart *synctypes.StateFilter) (stateEvents []*rstypes.HeaderedEvent, err error)
	// GetStateEventsForRooms is GetStateEvent for many slots, across rooms.
	// Slots with no current state are absent.
	GetStateEventsForRooms(ctx context.Context, keys []types.RoomStateKey) (map[types.RoomStateKey]*rstypes.HeaderedEvent, error)
	// GetCurrentStateForRooms is GetStateEventsForRoom for many rooms, keyed
	// by room ID.
	GetCurrentStateForRooms(ctx context.Context, roomIDs []string, stateFilterPart *synctypes.StateFilter) (map[string][]*rstypes.HeaderedEvent, error)
	// GetAccountDataInRange returns all account data for a given user inserted or
	// updated between two given positions
	// Returns a map following the format data[roomID] = []dataTypes
	// If no data is retrieved, returns an empty map
	// If there was an issue with the retrieval, returns an error
	GetAccountDataInRange(ctx context.Context, userID string, r types.Range, accountDataFilterPart *synctypes.EventFilter) (map[string][]string, types.StreamPosition, error)
	// GetEventsInTopologicalRange retrieves all of the events on a given ordering using the given extremities and limit.
	// If backwardsOrdering is true, the most recent event must be first, else last.
	// Returns the filtered StreamEvents on success. Returns **unfiltered** StreamEvents and ErrNoEventsForFilter if
	// the provided filter removed all events, this can be used to still calculate the start/end position. (e.g for `/messages`)
	GetEventsInTopologicalRange(ctx context.Context, from, to *types.TopologyToken, roomID string, filter *synctypes.RoomEventFilter, backwardOrdering bool) (events []types.StreamEvent, start, end types.TopologyToken, err error)
	// EventPositionInTopology returns the depth and stream position of the given event.
	EventPositionInTopology(ctx context.Context, eventID string) (types.TopologyToken, error)
	// BackwardExtremitiesForRoom returns a map of backwards extremity event ID to a list of its prev_events.
	BackwardExtremitiesForRoom(ctx context.Context, roomID string) (backwardExtremities map[string][]string, err error)
	// StreamEventsToEvents converts streamEvent to Event. If device is non-nil and
	// matches the streamevent.transactionID device then the transaction ID gets
	// added to the unsigned section of the output event.
	StreamEventsToEvents(ctx context.Context, device *userapi.Device, in []types.StreamEvent, rsAPI api.SyncRoomserverAPI) []*rstypes.HeaderedEvent
	// SendToDeviceUpdatesForSync returns a list of send-to-device updates. It returns the
	// relevant events within the given ranges for the supplied user ID and device ID.
	SendToDeviceUpdatesForSync(ctx context.Context, userID, deviceID string, from, to types.StreamPosition) (pos types.StreamPosition, events []types.SendToDeviceEvent, err error)
	// GetRoomReceipts gets all receipts for a given roomID
	GetRoomReceipts(ctx context.Context, roomIDs []string, streamPos types.StreamPosition) ([]types.OutputReceiptEvent, error)
	SelectContextEvent(ctx context.Context, roomID, eventID string) (int, rstypes.HeaderedEvent, error)
	SelectContextBeforeEvent(ctx context.Context, id int, roomID string, filter *synctypes.RoomEventFilter) ([]*rstypes.HeaderedEvent, error)
	SelectContextAfterEvent(ctx context.Context, id int, roomID string, filter *synctypes.RoomEventFilter) (int, []*rstypes.HeaderedEvent, error)
	StreamToTopologicalPosition(ctx context.Context, roomID string, streamPos types.StreamPosition, backwardOrdering bool) (types.TopologyToken, error)
	IgnoresForUser(ctx context.Context, userID string) (*types.IgnoredUsers, error)
	// SelectMembershipForUser returns the membership of the user before and including the given position. If no membership can be found
	// returns "leave", the topological position and no error. If an error occurs, other than sql.ErrNoRows, returns that and an empty
	// string as the membership.
	SelectMembershipForUser(ctx context.Context, roomID, userID string, pos int64) (membership string, topologicalPos int64, err error)
	// getUserUnreadNotificationCountsForRooms returns the unread notifications for the given rooms
	GetUserUnreadNotificationCountsForRooms(ctx context.Context, userID string, roomIDs map[string]string) (map[string]*eventutil.NotificationData, error)
	// RoomsWithUpdatedNotificationCounts returns the user's rooms whose counts changed after from, up to to.
	RoomsWithUpdatedNotificationCounts(ctx context.Context, userID string, from, to types.StreamPosition) ([]string, error)
	GetPresences(ctx context.Context, userID []string) ([]*types.PresenceInternal, error)
	PresenceAfter(ctx context.Context, after types.StreamPosition, filter synctypes.EventFilter) (map[string]*types.PresenceInternal, error)
	ThreadRelations(ctx context.Context, roomID string, watermark types.StreamPosition, before types.TopologyToken, limit int) ([]types.ThreadRelation, error)
	// RelationsInTopologicalRange returns a page of a parent's children, following relations
	// of relations up to maxDepth levels, in topology order.
	RelationsInTopologicalRange(ctx context.Context, roomID, eventID, relType, eventType string, maxDepth int, from, to types.TopologyToken, backwards bool, limit int) ([]types.TopologicalRelation, error)
	// RelationTypesFor reports which of relTypes have children for each parent event, up to the relation watermark.
	RelationTypesFor(ctx context.Context, roomID string, eventIDs, relTypes []string, watermark types.StreamPosition) (map[string]map[string]bool, error)
	RelationsFor(ctx context.Context, roomID, eventID, relType, eventType string, from, to types.StreamPosition, backwards bool, limit int) (events []types.StreamEvent, prevBatch, nextBatch string, err error)
	// UnPartialStatedRoomsInRange returns room IDs that became fully-stated (completed
	// partial state resync) for a user in the given range. MSC3706 faster joins.
	UnPartialStatedRoomsInRange(ctx context.Context, userID string, r types.Range) ([]string, error)
	// PartialStateRooms returns the rooms that a sync of the user up to the
	// given position still sees with partial state (MSC3706): those whose
	// partial-state join this component has not settled yet, and those whose
	// un-partial-stated record for the user comes after the position.
	PartialStateRooms(ctx context.Context, userID string, to types.StreamPosition) ([]string, error)
}

type Database interface {
	Presence
	Notifications
	SlidingSync

	NewDatabaseSnapshot(ctx context.Context) (*shared.DatabaseTransaction, error)
	// SetRetentionConfig sets the retention configuration (MSC1763) that
	// the history visibility filters apply.
	SetRetentionConfig(cfg *config.Retention)
	// RetentionRoomIDs and PurgeExpiredEvents run retention purge jobs
	// (MSC1763).
	RetentionRoomIDs(ctx context.Context) ([]string, error)
	PurgeExpiredEvents(ctx context.Context, roomID string, cursor shared.RetentionCursor, limit int) (purged []string, next shared.RetentionCursor, done bool, err error)
	// CompactStateDeltas removes redundant re-added state event IDs from the
	// room's rows up to maxID (see shared.Database.CompactStateDeltas).
	CompactStateDeltas(ctx context.Context, roomID string, maxID types.StreamPosition, owns func() bool) (rows, ids int, err error)
	NewDatabaseTransaction(ctx context.Context) (*shared.DatabaseTransaction, error)

	// Events lookups a list of event by their event ID.
	// Returns a list of events matching the requested IDs found in the database.
	// If an event is not found in the database then it will be omitted from the list.
	// Returns an error if there was a problem talking with the database.
	// Does not include any transaction IDs in the returned events.
	Events(ctx context.Context, eventIDs []string) ([]*rstypes.HeaderedEvent, error)
	// WriteEvent into the database. It is not safe to call this function from multiple goroutines, as it would create races
	// when generating the sync stream position for this event. Returns the sync stream position for the inserted event.
	// Returns an error if there was a problem inserting this event.
	WriteEvent(ctx context.Context, ev *rstypes.HeaderedEvent, addStateEvents []*rstypes.HeaderedEvent,
		addStateEventIDs []string, removeStateEventIDs []string, transactionID *api.TransactionID, excludeFromSync bool,
		historyVisibility gomatrixserverlib.HistoryVisibility,
	) (types.StreamPosition, error)
	// InsertStickyEvent adds an MSC4354 sticky event to the sticky events
	// stream and returns its position, which an event already in the stream
	// keeps. It first removes the events that have expired by now.
	InsertStickyEvent(ctx context.Context, roomID, eventID, sender string, expiresAt, now spec.Timestamp) (types.StreamPosition, error)
	// InsertProfileUpdates records that the given fields of a local user's
	// profile changed, and returns the position of the last one in the
	// profile updates stream (MSC4262).
	InsertProfileUpdates(ctx context.Context, userID string, fields []string) (types.StreamPosition, error)
	// PurgeRoomState completely purges room state from the sync API. This is done when
	// receiving an output event that completely resets the state.
	PurgeRoomState(ctx context.Context, roomID string) error
	// CurrentStateEventIDs returns the event IDs of a room's current state in
	// the sync API, which is empty if the sync API has no state for the room.
	CurrentStateEventIDs(ctx context.Context, roomID string) ([]string, error)
	// PurgeRoom entirely eliminates a room from the sync API, timeline, state and all.
	PurgeRoom(ctx context.Context, roomID string) error
	// UpsertAccountData keeps track of new or updated account data, by saving the type
	// of the new/updated data, and the user ID and room ID the data is related to (empty)
	// room ID means the data isn't specific to any room)
	// If no data with the given type, user ID and room ID exists in the database,
	// creates a new row, else update the existing one
	// Returns an error if there was an issue with the upsert
	UpsertAccountData(ctx context.Context, userID, roomID, dataType string) (types.StreamPosition, error)
	// AddInviteEvent stores a new invite event for a user.
	// If the invite was successfully stored this returns the stream ID it was stored at.
	// Returns an error if there was a problem communicating with the database.
	AddInviteEvent(ctx context.Context, inviteEvent *rstypes.HeaderedEvent) (types.StreamPosition, error)
	// RetireInviteEvent removes an old invite event from the database. Returns the new position of the retired invite.
	// Returns an error if there was a problem communicating with the database.
	RetireInviteEvent(ctx context.Context, inviteEventID string) (types.StreamPosition, error)
	// AddPeek adds a new peek to our DB for a given room by a given user's device.
	// Returns an error if there was a problem communicating with the database.
	AddPeek(ctx context.Context, RoomID, UserID, DeviceID string) (types.StreamPosition, error)
	// DeletePeek removes an existing peek from the database for a given room by a user's device.
	// Returns an error if there was a problem communicating with the database.
	DeletePeek(ctx context.Context, roomID, userID, deviceID string) (sp types.StreamPosition, err error)
	// DeletePeek deletes all peeks for a given room by a given user
	// Returns an error if there was a problem communicating with the database.
	DeletePeeks(ctx context.Context, RoomID, UserID string) (types.StreamPosition, error)
	// StoreNewSendForDeviceMessage stores a new send-to-device event for a user's device.
	StoreNewSendForDeviceMessage(ctx context.Context, userID, deviceID string, event gomatrixserverlib.SendToDeviceEvent) (types.StreamPosition, error)
	// CleanSendToDeviceUpdates removes all send-to-device messages BEFORE the specified
	// from position, preventing the send-to-device table from growing indefinitely.
	CleanSendToDeviceUpdates(ctx context.Context, userID, deviceID string, before types.StreamPosition) (err error)
	// GetFilter looks up the filter associated with a given local user and filter ID
	// and populates the target filter. Otherwise returns an error if no such filter exists
	// or if there was an error talking to the database.
	GetFilter(ctx context.Context, target *synctypes.Filter, localpart string, filterID string) error
	// PutFilter puts the passed filter into the database.
	// Returns the filterID as a string. Otherwise returns an error if something
	// goes wrong.
	PutFilter(ctx context.Context, localpart string, filter *synctypes.Filter) (string, error)
	// RedactEvent wipes an event in the database and sets the unsigned.redacted_because key to the redaction event
	RedactEvent(ctx context.Context, redactedEventID string, redactedBecause *rstypes.HeaderedEvent, querier api.QuerySenderIDAPI) error
	// StoreReceipt stores new receipt events
	StoreReceipt(ctx context.Context, roomId, receiptType, userId, eventId, threadID string, timestamp spec.Timestamp) (pos types.StreamPosition, err error)
	UpdateIgnoresForUser(ctx context.Context, userID string, ignores *types.IgnoredUsers) error
	ReIndex(ctx context.Context, limit, afterID int64) (map[int64]rstypes.HeaderedEvent, error)
	UpdateRelations(ctx context.Context, event *rstypes.HeaderedEvent) error
	RedactRelations(ctx context.Context, roomID, redactedEventID string) error
	SelectMemberships(
		ctx context.Context,
		roomID string, pos types.TopologyToken,
		membership, notMembership *string,
	) (eventIDs []string, err error)
	// SetPartialStateJoin records whether a local user's join, which replaced
	// the room's state, was made with partial state (MSC3706).
	SetPartialStateJoin(ctx context.Context, roomID string, partial bool) error
	// InsertUnPartialStatedRooms records, for each of the local users, that a
	// room has completed its partial state resync (MSC3706), and settles the
	// room's partial-state join in the same transaction. It returns the last
	// position written, or 0 for no users.
	InsertUnPartialStatedRooms(ctx context.Context, roomID string, userIDs []string) (types.StreamPosition, error)
	// PopulateRoomStateAfterResync populates the sync API's current_room_state table after a
	// partial state resync completes (MSC3706). This is needed because state events stored as
	// outliers don't go through the normal WriteEvent flow that populates this table.
	// DeleteRejectedEvent removes an event the roomserver rejected after the
	// sync API received it (MSC3902).
	DeleteRejectedEvent(ctx context.Context, eventID string) error
	PopulateRoomStateAfterResync(ctx context.Context, stateEvents []*rstypes.HeaderedEvent) (types.StreamPosition, error)
}

type Presence interface {
	GetPresences(ctx context.Context, userIDs []string) ([]*types.PresenceInternal, error)
	UpdatePresence(ctx context.Context, userID string, presence types.Presence, statusMsg *string, lastActiveTS spec.Timestamp, fromSync bool) (types.StreamPosition, error)
}

type SharedUsers interface {
	// SharedUsers returns a subset of otherUserIDs that share a room with userID.
	SharedUsers(ctx context.Context, userID string, otherUserIDs []string) ([]string, error)
}

type Notifications interface {
	// UpsertRoomUnreadNotificationCounts updates the notification statistics about a (user, room) key.
	UpsertRoomUnreadNotificationCounts(ctx context.Context, userID string, data *eventutil.NotificationData) (types.StreamPosition, error)
}

type SlidingSync interface {
	// ===== Room Metadata (Phase 12 optimization) =====
	// GetSlidingSyncRoomMetadata returns the interface for room metadata operations
	GetSlidingSyncRoomMetadata() tables.SlidingSyncRoomMetadata
	// WriteSlidingSyncRoomMetadata runs writes to the room metadata tables
	// through the database's writer, in one transaction.
	WriteSlidingSyncRoomMetadata(ctx context.Context, f func(txn *sql.Tx) error) error

	// ===== Connection Management =====
	// GetOrCreateConnection retrieves an existing connection or creates a new one
	// Returns connection_key (not connection_position!)
	GetOrCreateConnection(ctx context.Context, userID, deviceID, connID string) (connectionKey int64, err error)

	// ===== Position Management =====
	// CreateConnectionPosition creates a new position for a connection
	// Returns the connection_position that goes in the pos token
	CreateConnectionPosition(ctx context.Context, connectionKey int64) (connectionPosition int64, err error)
	// ValidateConnectionPosition checks if a position token is valid for a connection.
	// A position that does not exist yields an error wrapping types.ErrConnectionPositionNotFound.
	ValidateConnectionPosition(ctx context.Context, connectionPosition int64, expectedConnectionKey int64) error

	// ===== Stream Management (Delta Tracking) =====
	// GetConnectionStreams retrieves all stream states for a connection (latest across all positions).
	// Returns map[roomID]map[stream]*StreamState.
	//
	// Deprecated: Use GetConnectionStreamsByPosition for incremental syncs to avoid old state bleeding in.
	GetConnectionStreams(ctx context.Context, connectionKey int64) (map[string]map[string]*types.SlidingSyncStreamState, error)
	// GetConnectionStreamsByPosition retrieves stream states for a specific position
	// This is used for incremental syncs to get the state as it was at that exact position
	GetConnectionStreamsByPosition(ctx context.Context, connectionPosition int64) (map[string]map[string]*types.SlidingSyncStreamState, error)
	// UpdateConnectionStream stores stream state for a room at a position
	UpdateConnectionStream(ctx context.Context, connectionPosition int64, roomID, stream, roomStatus, lastToken string) error
	// DeleteOtherConnectionPositions removes all positions except the
	// specified one (cleanup like Synapse), acknowledges the receipts its
	// response delivered, and forgets those of the other responses (MSC4551).
	DeleteOtherConnectionPositions(ctx context.Context, connectionKey int64, keepPosition int64) error
	// RecordConnectionReceipts records what the response at a connection
	// position delivers of receipts, in one transaction through the
	// database's writer. It records nothing once the context is done.
	RecordConnectionReceipts(ctx context.Context, connectionKey, connectionPosition int64, delivery types.ReceiptDelivery) error
	// DeleteConnectionReceipts removes all delivered receipt state for a connection
	// This should be called on fresh sync (no pos token) to ensure receipts are re-delivered
	DeleteConnectionReceipts(ctx context.Context, connectionKey int64) error

	// ===== Room Config Management =====
	// GetOrCreateRequiredStateID gets or creates a required_state ID for deduplication
	GetOrCreateRequiredStateID(ctx context.Context, connectionKey int64, requiredStateJSON string) (requiredStateID int64, err error)
	// UpdateRoomConfig stores the room config used at a position
	UpdateRoomConfig(ctx context.Context, connectionPosition int64, roomID string, timelineLimit int, requiredStateID int64) error
	// UpdateConnectionRoomState stores the stream states and room configs of
	// many rooms at a position, in one transaction through the database's
	// writer. Room configs without a required_state ID get the ID of their
	// required_state JSON on the connection, which is stored if it is not
	// already. It writes nothing once the context is done.
	UpdateConnectionRoomState(ctx context.Context, connectionKey, connectionPosition int64, update types.SlidingSyncRoomStateUpdate) error
	// GetLatestRoomConfig retrieves the most recent room config for a room on a connection
	GetLatestRoomConfig(ctx context.Context, connectionKey int64, roomID string) (*types.SlidingSyncRoomConfig, error)
	// GetLatestRoomConfigsBatch retrieves the most recent room configs for multiple rooms on a connection
	// This is a batch version of GetLatestRoomConfig to avoid N+1 queries
	GetLatestRoomConfigsBatch(ctx context.Context, connectionKey int64, roomIDs []string) (map[string]*types.SlidingSyncRoomConfig, error)
	// GetRoomConfigsByPosition retrieves all room configs for a specific position
	// Used to load previous room configs for copy-forward during sync
	GetRoomConfigsByPosition(ctx context.Context, connectionPosition int64) (map[string]*types.SlidingSyncRoomConfig, error)
	// GetRequiredState retrieves the required_state JSON by ID
	GetRequiredState(ctx context.Context, requiredStateID int64) (requiredStateJSON string, err error)

	// ===== List Management =====
	// GetConnectionList retrieves the cached room IDs for a list (JSON array)
	GetConnectionList(ctx context.Context, connectionKey int64, listName string) (roomIDsJSON string, exists bool, err error)
	// UpdateConnectionList stores the current room IDs for a list (JSON array)
	UpdateConnectionList(ctx context.Context, connectionKey int64, listName string, roomIDsJSON string) error
}
