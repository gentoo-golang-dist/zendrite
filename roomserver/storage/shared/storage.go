package shared

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/matrix-org/util"
	"github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"

	"codefloe.com/pat-s/zendrite/internal/caching"
	"codefloe.com/pat-s/zendrite/internal/eventutil"
	"codefloe.com/pat-s/zendrite/internal/sqlutil"
	"codefloe.com/pat-s/zendrite/roomserver/api"
	"codefloe.com/pat-s/zendrite/roomserver/state"
	"codefloe.com/pat-s/zendrite/roomserver/storage/tables"
	"codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
)

// Ideally, when we have both events we should redact the event JSON and forget about the redaction, but we currently
// don't because the redaction code is brand new. When we are more certain that redactions don't misbehave or are
// vulnerable to attacks from remote servers (e.g a server bypassing event auth rules shouldn't redact our data)
// then we should flip this to true. This will mean redactions /actually delete information irretrievably/ which
// will be necessary for compliance with the law. Note that downstream components (syncapi) WILL delete information
// in their database on receipt of a redaction. Also note that we still modify the event JSON to set the field
// unsigned.redacted_because - we just don't clear out the content fields yet.
const redactionsArePermanent = true

type Database struct {
	DB *sql.DB
	EventDatabase
	Cache              caching.RoomServerCaches
	Writer             sqlutil.Writer
	RoomsTable         tables.Rooms
	StateSnapshotTable tables.StateSnapshot
	StateBlockTable    tables.StateBlock
	// StateCompactionTable stores the plans of the state block compaction.
	StateCompactionTable tables.StateCompaction
	RoomAliasesTable     tables.RoomAliases
	InvitesTable         tables.Invites
	MembershipTable      tables.Membership
	PublishedTable       tables.Published
	Purge                tables.Purge
	RetentionPurge       tables.RetentionPurge
	// SenderEvents searches for a sender's events (MSC4194).
	SenderEvents      tables.SenderEvents
	UserRoomKeyTable  tables.UserRoomKeys
	PartialStateTable tables.PartialState
	// PartialStateEventsTable tracks the events with partial state (MSC3902).
	PartialStateEventsTable tables.PartialStateEvents
	// ErasedUsersTable records users erased on deactivation (MSC4025).
	ErasedUsersTable tables.ErasedUsers
	// ReportedRoomsTable stores room reports (MSC4151).
	ReportedRoomsTable tables.ReportedRooms
	// ReportedUsersTable stores user reports (MSC4260).
	ReportedUsersTable tables.ReportedUsers
	// ClientTransactionsTable maps client transaction IDs to their events.
	ClientTransactionsTable tables.ClientTransactions
	// StateKeyRepairTable tracks the one-off repair of state events stored
	// under the wrong state key NID.
	StateKeyRepairTable tables.StateKeyRepair
	// RejectedRecheckTable tracks the one-off recheck of rejected events.
	RejectedRecheckTable tables.RejectedRecheck
	GetRoomUpdaterFn     func(ctx context.Context, roomInfo *types.RoomInfo) (*RoomUpdater, error)
}

// EventDatabase contains all tables needed to work with events.
type EventDatabase struct {
	DB                  *sql.DB
	Cache               caching.RoomServerCaches
	Writer              sqlutil.Writer
	EventsTable         tables.Events
	EventJSONTable      tables.EventJSON
	EventTypesTable     tables.EventTypes
	EventStateKeysTable tables.EventStateKeys
	PrevEventsTable     tables.PreviousEvents
	RedactionsTable     tables.Redactions
	ReportedEventsTable tables.ReportedEvents
	// AnnotationsTable indexes unredacted annotations (MSC2677).
	AnnotationsTable tables.Annotations
	// RedactedContentTable keeps the original JSON of redacted events for
	// room moderators (MSC2815).
	RedactedContentTable tables.RedactedContent
	// RedactedContentRetention is how long RedactedContentTable keeps the
	// content of a redacted event: zero keeps none, a negative value keeps
	// it until the room is purged.
	RedactedContentRetention time.Duration
}

func (d *Database) SupportsConcurrentRoomInputs() bool {
	return true
}

func (d *Database) GetMembershipForHistoryVisibility(
	ctx context.Context, userNID types.EventStateKeyNID, roomInfo *types.RoomInfo, eventIDs ...string,
) (map[string]*types.HeaderedEvent, error) {
	return d.StateSnapshotTable.BulkSelectMembershipForHistoryVisibility(ctx, nil, userNID, roomInfo, eventIDs...)
}

func (d *EventDatabase) EventTypeNIDs(
	ctx context.Context, eventTypes []string,
) (map[string]types.EventTypeNID, error) {
	return d.eventTypeNIDs(ctx, nil, eventTypes)
}

func (d *EventDatabase) eventTypeNIDs(
	ctx context.Context, txn *sql.Tx, eventTypes []string,
) (map[string]types.EventTypeNID, error) {
	result := make(map[string]types.EventTypeNID)
	// first try the cache
	fetchEventTypes := make([]string, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		eventTypeNID, ok := d.Cache.GetEventTypeKey(eventType)
		if ok {
			result[eventType] = eventTypeNID
			continue
		}
		fetchEventTypes = append(fetchEventTypes, eventType)
	}
	if len(fetchEventTypes) > 0 {
		nids, err := d.EventTypesTable.BulkSelectEventTypeNID(ctx, txn, fetchEventTypes)
		if err != nil {
			return nil, err
		}
		for eventType, nid := range nids {
			result[eventType] = nid
			d.Cache.StoreEventTypeKey(nid, eventType)
		}
	}
	return result, nil
}

func (d *EventDatabase) EventStateKeys(
	ctx context.Context, eventStateKeyNIDs []types.EventStateKeyNID,
) (map[types.EventStateKeyNID]string, error) {
	result := make(map[types.EventStateKeyNID]string, len(eventStateKeyNIDs))
	fetch := make([]types.EventStateKeyNID, 0, len(eventStateKeyNIDs))
	for _, nid := range eventStateKeyNIDs {
		if key, ok := d.Cache.GetEventStateKey(nid); ok {
			result[nid] = key
		} else {
			fetch = append(fetch, nid)
		}
	}
	if len(fetch) > 0 {
		fromDB, err := d.EventStateKeysTable.BulkSelectEventStateKey(ctx, nil, fetch)
		if err != nil {
			return nil, err
		}
		for nid, key := range fromDB {
			result[nid] = key
			d.Cache.StoreEventStateKey(nid, key)
		}
	}
	return result, nil
}

func (d *EventDatabase) EventStateKeyNIDs(
	ctx context.Context, eventStateKeys []string,
) (map[string]types.EventStateKeyNID, error) {
	return d.eventStateKeyNIDs(ctx, nil, eventStateKeys)
}

func (d *EventDatabase) eventStateKeyNIDs(
	ctx context.Context, txn *sql.Tx, eventStateKeys []string,
) (map[string]types.EventStateKeyNID, error) {
	result := make(map[string]types.EventStateKeyNID)
	eventStateKeys = util.UniqueStrings(eventStateKeys)
	// first ask the cache about these keys
	fetchEventStateKeys := make([]string, 0, len(eventStateKeys))
	for _, eventStateKey := range eventStateKeys {
		eventStateKeyNID, ok := d.Cache.GetEventStateKeyNID(eventStateKey)
		if ok {
			result[eventStateKey] = eventStateKeyNID
			continue
		}
		fetchEventStateKeys = append(fetchEventStateKeys, eventStateKey)
	}

	if len(fetchEventStateKeys) > 0 {
		nids, err := d.EventStateKeysTable.BulkSelectEventStateKeyNID(ctx, txn, fetchEventStateKeys)
		if err != nil {
			return nil, err
		}
		for eventStateKey, nid := range nids {
			result[eventStateKey] = nid
			d.Cache.StoreEventStateKey(nid, eventStateKey)
		}
	}

	// We received some nids, but are still missing some, work out which and create them
	if len(eventStateKeys) > len(result) {
		var nid types.EventStateKeyNID
		var err error
		err = d.Writer.Do(d.DB, txn, func(txn *sql.Tx) error {
			for _, eventStateKey := range eventStateKeys {
				if _, ok := result[eventStateKey]; ok {
					continue
				}

				nid, err = d.assignStateKeyNID(ctx, txn, eventStateKey)
				if err != nil {
					return err
				}
				result[eventStateKey] = nid
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (d *EventDatabase) StateEntriesForEventIDs(
	ctx context.Context, eventIDs []string, excludeRejected bool,
) ([]types.StateEntry, error) {
	return d.EventsTable.BulkSelectStateEventByID(ctx, nil, eventIDs, excludeRejected)
}

func (d *Database) StateEntriesForTuples(
	ctx context.Context,
	stateBlockNIDs []types.StateBlockNID,
	stateKeyTuples []types.StateKeyTuple,
) ([]types.StateEntryList, error) {
	return d.stateEntriesForTuples(ctx, nil, stateBlockNIDs, stateKeyTuples)
}

func (d *Database) stateEntriesForTuples(
	ctx context.Context, txn *sql.Tx,
	stateBlockNIDs []types.StateBlockNID,
	stateKeyTuples []types.StateKeyTuple,
) ([]types.StateEntryList, error) {
	entries, err := d.StateBlockTable.BulkSelectStateBlockEntries(
		ctx, txn, stateBlockNIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("d.StateBlockTable.BulkSelectStateBlockEntries: %w", err)
	}
	lists := []types.StateEntryList{}
	for i, entry := range entries {
		entries, err := d.EventsTable.BulkSelectStateEventByNID(ctx, txn, entry, stateKeyTuples)
		if err != nil {
			return nil, fmt.Errorf("d.EventsTable.BulkSelectStateEventByNID: %w", err)
		}
		lists = append(lists, types.StateEntryList{
			StateBlockNID: stateBlockNIDs[i],
			StateEntries:  entries,
		})
	}
	return lists, nil
}

func (d *Database) RoomInfoByNID(ctx context.Context, roomNID types.RoomNID) (*types.RoomInfo, error) {
	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, []types.RoomNID{roomNID})
	if err != nil {
		return nil, err
	}
	if len(roomIDs) == 0 {
		return nil, types.ErrRoomNotFound
	}
	return d.roomInfo(ctx, nil, roomIDs[0])
}

func (d *Database) RoomInfo(ctx context.Context, roomID string) (*types.RoomInfo, error) {
	return d.roomInfo(ctx, nil, roomID)
}

func (d *Database) roomInfo(ctx context.Context, txn *sql.Tx, roomID string) (*types.RoomInfo, error) {
	roomInfo, err := d.RoomsTable.SelectRoomInfo(ctx, txn, roomID)
	if err != nil {
		return nil, err
	}
	if roomInfo != nil {
		d.Cache.StoreRoomServerRoomID(roomInfo.RoomNID, roomID)
		d.Cache.StoreRoomVersion(roomID, roomInfo.RoomVersion)
	}
	return roomInfo, err
}

func (d *Database) AddState(
	ctx context.Context,
	roomNID types.RoomNID,
	stateBlockNIDs []types.StateBlockNID,
	state []types.StateEntry,
) (stateNID types.StateSnapshotNID, err error) {
	return d.addState(ctx, nil, roomNID, stateBlockNIDs, state)
}

// AddStateDelta stores a snapshot made of stateBlockNIDs followed by one new
// block holding delta. Unlike AddState it keeps every delta entry, including
// one whose event already appears in an earlier block: a delta may restore an
// entry that a later block of stateBlockNIDs overrides, and dropping it would
// let the overriding entry win.
func (d *Database) AddStateDelta(
	ctx context.Context,
	roomNID types.RoomNID,
	stateBlockNIDs []types.StateBlockNID,
	delta []types.StateEntry,
) (types.StateSnapshotNID, error) {
	return d.addStateBlocks(ctx, nil, roomNID, stateBlockNIDs, delta)
}

func (d *Database) addState(
	ctx context.Context, txn *sql.Tx,
	roomNID types.RoomNID,
	stateBlockNIDs []types.StateBlockNID,
	state []types.StateEntry,
) (stateNID types.StateSnapshotNID, err error) {
	if len(stateBlockNIDs) > 0 && len(state) > 0 {
		var err error
		if state, err = d.dropCurrentEntries(ctx, txn, stateBlockNIDs, state); err != nil {
			return 0, err
		}
	}
	return d.addStateBlocks(ctx, txn, roomNID, stateBlockNIDs, state)
}

// dropCurrentEntries returns state without the entries that the blocks
// already resolve to, which would only add excess blocks and snapshots. An
// entry whose event only appears in a block that a later one overrides for
// its key is kept: it changes the state back, as a resync or a compacted
// block's base can make it do.
func (d *Database) dropCurrentEntries(
	ctx context.Context, txn *sql.Tx, stateBlockNIDs []types.StateBlockNID, state []types.StateEntry,
) ([]types.StateEntry, error) {
	blocks, err := d.StateBlockTable.BulkSelectStateBlockEntries(ctx, txn, stateBlockNIDs)
	if err != nil {
		return nil, fmt.Errorf("d.StateBlockTable.BulkSelectStateBlockEntries: %w", err)
	}
	stored := map[types.EventNID]struct{}{}
	for _, events := range blocks {
		for _, event := range events {
			stored[event] = struct{}{}
		}
	}
	// Most entries are new events; only look up the keys of the others.
	var tuples []types.StateKeyTuple
	for _, entry := range state {
		if _, ok := stored[entry.EventNID]; ok {
			tuples = append(tuples, entry.StateKeyTuple)
		}
	}
	if len(tuples) == 0 {
		return state, nil
	}
	sorted := slices.Clone(stateBlockNIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	lists, err := d.stateEntriesForTuples(ctx, txn, sorted, tuples)
	if err != nil {
		return nil, err
	}
	byBlock := make(map[types.StateBlockNID][]types.StateEntry, len(lists))
	for _, list := range lists {
		byBlock[list.StateBlockNID] = list.StateEntries
	}
	current := map[types.StateKeyTuple]types.EventNID{}
	for _, block := range stateBlockNIDs {
		for _, entry := range byBlock[block] {
			current[entry.StateKeyTuple] = entry.EventNID
		}
	}
	kept := make([]types.StateEntry, 0, len(state))
	for _, entry := range state {
		if event, ok := current[entry.StateKeyTuple]; ok && event == entry.EventNID {
			continue
		}
		kept = append(kept, entry)
	}
	return kept, nil
}

// addStateBlocks stores a snapshot made of stateBlockNIDs followed, when state
// is not empty, by one block holding state.
func (d *Database) addStateBlocks(
	ctx context.Context, txn *sql.Tx,
	roomNID types.RoomNID,
	stateBlockNIDs []types.StateBlockNID,
	state []types.StateEntry,
) (stateNID types.StateSnapshotNID, err error) {
	err = d.Writer.Do(d.DB, txn, func(txn *sql.Tx) error {
		// The blocks may have been read before the state compaction
		// re-encoded one of them against a base.
		var ok bool
		if stateBlockNIDs, ok, err = d.addCompactionBases(ctx, txn, stateBlockNIDs); err != nil {
			return err
		}
		if !ok {
			if state, err = d.combineWithCompactionBases(ctx, txn, stateBlockNIDs, state); err != nil {
				return err
			}
			stateBlockNIDs = nil
		}
		if len(state) > 0 {
			// If there's any state left to add then let's add new blocks.
			var stateBlockNID types.StateBlockNID
			stateBlockNID, err = d.StateBlockTable.BulkInsertStateData(ctx, txn, state)
			if err != nil {
				return fmt.Errorf("d.StateBlockTable.BulkInsertStateData: %w", err)
			}
			if len(stateBlockNIDs) > 0 && stateBlockNID <= slices.Max(stateBlockNIDs) {
				// Blocks are shared between snapshots with the same entries,
				// and a snapshot keeps its blocks sorted, so that a later
				// block overrides an earlier one only while blocks are
				// created in order. An older block reused for the new
				// entries would be overridden by the blocks it should
				// override, as when a partial-state resync recalculates the
				// state of events (MSC3902). Store the whole state in one
				// block instead.
				var full []types.StateEntry
				if full, err = d.combineStateBlocks(ctx, txn, stateBlockNIDs, state); err != nil {
					return err
				}
				if stateBlockNID, err = d.StateBlockTable.BulkInsertStateData(ctx, txn, full); err != nil {
					return fmt.Errorf("d.StateBlockTable.BulkInsertStateData: %w", err)
				}
				stateBlockNIDs = nil
			}
			stateBlockNIDs = append(stateBlockNIDs[:len(stateBlockNIDs):len(stateBlockNIDs)], stateBlockNID)
			// The new entries may match a compacted block, which then needs
			// its base too.
			var withBases []types.StateBlockNID
			if withBases, ok, err = d.addCompactionBases(ctx, txn, stateBlockNIDs); err != nil {
				return err
			}
			if !ok {
				var full []types.StateEntry
				if full, err = d.combineWithCompactionBases(ctx, txn, stateBlockNIDs, nil); err != nil {
					return err
				}
				if stateBlockNID, err = d.StateBlockTable.BulkInsertStateData(ctx, txn, full); err != nil {
					return fmt.Errorf("d.StateBlockTable.BulkInsertStateData: %w", err)
				}
				withBases = []types.StateBlockNID{stateBlockNID}
			}
			stateBlockNIDs = withBases
		}
		stateNID, err = d.StateSnapshotTable.InsertState(ctx, txn, roomNID, stateBlockNIDs)
		if err != nil {
			return fmt.Errorf("d.StateSnapshotTable.InsertState: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("d.Writer.Do: %w", err)
	}
	return
}

func (d *EventDatabase) EventNIDs(
	ctx context.Context, eventIDs []string,
) (map[string]types.EventMetadata, error) {
	return d.eventNIDs(ctx, nil, eventIDs, NoFilter)
}

type UnsentFilter bool

const (
	NoFilter         UnsentFilter = false
	FilterUnsentOnly UnsentFilter = true
)

func (d *EventDatabase) eventNIDs(
	ctx context.Context, txn *sql.Tx, eventIDs []string, filter UnsentFilter,
) (map[string]types.EventMetadata, error) {
	switch filter {
	case FilterUnsentOnly:
		return d.EventsTable.BulkSelectUnsentEventNID(ctx, txn, eventIDs)
	case NoFilter:
		return d.EventsTable.BulkSelectEventNID(ctx, txn, eventIDs)
	default:
		panic("impossible case")
	}
}

func (d *EventDatabase) SetState(
	ctx context.Context, eventNID types.EventNID, stateNID types.StateSnapshotNID,
) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.EventsTable.UpdateEventState(ctx, txn, eventNID, stateNID)
	})
}

func (d *EventDatabase) StateAtEventIDs(
	ctx context.Context, eventIDs []string,
) ([]types.StateAtEvent, error) {
	return d.EventsTable.BulkSelectStateAtEventByID(ctx, nil, eventIDs)
}

func (d *EventDatabase) SnapshotNIDFromEventID(
	ctx context.Context, eventID string,
) (types.StateSnapshotNID, error) {
	return d.snapshotNIDFromEventID(ctx, nil, eventID)
}

func (d *EventDatabase) snapshotNIDFromEventID(
	ctx context.Context, txn *sql.Tx, eventID string,
) (types.StateSnapshotNID, error) {
	_, stateNID, err := d.EventsTable.SelectEvent(ctx, txn, eventID)
	if err != nil {
		return 0, err
	}
	if stateNID == 0 {
		return 0, sql.ErrNoRows // effectively there's no state entry
	}
	return stateNID, err
}

func (d *EventDatabase) EventIDs(
	ctx context.Context, eventNIDs []types.EventNID,
) (map[types.EventNID]string, error) {
	return d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
}

func (d *EventDatabase) EventsFromIDs(ctx context.Context, roomInfo *types.RoomInfo, eventIDs []string) ([]types.Event, error) {
	return d.eventsFromIDs(ctx, nil, roomInfo, eventIDs, NoFilter)
}

func (d *EventDatabase) eventsFromIDs(ctx context.Context, txn *sql.Tx, roomInfo *types.RoomInfo, eventIDs []string, filter UnsentFilter) ([]types.Event, error) {
	nidMap, err := d.eventNIDs(ctx, txn, eventIDs, filter)
	if err != nil {
		return nil, err
	}

	var nids []types.EventNID
	for _, nid := range nidMap {
		nids = append(nids, nid.EventNID)
	}

	if roomInfo == nil {
		return nil, types.ErrorInvalidRoomInfo
	}
	return d.events(ctx, txn, roomInfo.RoomVersion, nids)
}

func (d *Database) LatestEventIDs(ctx context.Context, roomNID types.RoomNID) (references []string, currentStateSnapshotNID types.StateSnapshotNID, depth int64, err error) {
	var eventNIDs []types.EventNID
	eventNIDs, currentStateSnapshotNID, err = d.RoomsTable.SelectLatestEventNIDs(ctx, nil, roomNID)
	if err != nil {
		return
	}
	eventNIDMap, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		return
	}
	depth, err = d.EventsTable.SelectMaxEventDepth(ctx, nil, eventNIDs)
	if err != nil {
		return
	}
	for _, eventID := range eventNIDMap {
		references = append(references, eventID)
	}
	return
}

func (d *Database) StateBlockNIDs(
	ctx context.Context, stateNIDs []types.StateSnapshotNID,
) ([]types.StateBlockNIDList, error) {
	return d.stateBlockNIDs(ctx, nil, stateNIDs)
}

func (d *Database) stateBlockNIDs(
	ctx context.Context, txn *sql.Tx, stateNIDs []types.StateSnapshotNID,
) ([]types.StateBlockNIDList, error) {
	return d.StateSnapshotTable.BulkSelectStateBlockNIDs(ctx, txn, stateNIDs)
}

func (d *Database) StateEntries(
	ctx context.Context, stateBlockNIDs []types.StateBlockNID,
) ([]types.StateEntryList, error) {
	return d.stateEntries(ctx, nil, stateBlockNIDs)
}

// combineStateBlocks returns the state of the given blocks, in which a later
// block overrides an earlier one, with the given entries overriding them all.
func (d *Database) combineStateBlocks(
	ctx context.Context, txn *sql.Tx, stateBlockNIDs []types.StateBlockNID, state []types.StateEntry,
) ([]types.StateEntry, error) {
	sorted := slices.Clone(stateBlockNIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	lists, err := d.stateEntries(ctx, txn, sorted)
	if err != nil {
		return nil, err
	}
	byBlock := make(map[types.StateBlockNID][]types.StateEntry, len(lists))
	for _, list := range lists {
		byBlock[list.StateBlockNID] = list.StateEntries
	}
	byKey := map[types.StateKeyTuple]types.StateEntry{}
	for _, blockNID := range stateBlockNIDs {
		for _, entry := range byBlock[blockNID] {
			byKey[entry.StateKeyTuple] = entry
		}
	}
	for _, entry := range state {
		byKey[entry.StateKeyTuple] = entry
	}
	full := make([]types.StateEntry, 0, len(byKey))
	for _, entry := range byKey {
		full = append(full, entry)
	}
	return full, nil
}

func (d *Database) stateEntries(
	ctx context.Context, txn *sql.Tx, stateBlockNIDs []types.StateBlockNID,
) ([]types.StateEntryList, error) {
	entries, err := d.StateBlockTable.BulkSelectStateBlockEntries(
		ctx, txn, stateBlockNIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("d.StateBlockTable.BulkSelectStateBlockEntries: %w", err)
	}
	lists := make([]types.StateEntryList, 0, len(entries))
	for i, entry := range entries {
		eventNIDs, err := d.EventsTable.BulkSelectStateEventByNID(ctx, txn, entry, nil)
		if err != nil {
			return nil, fmt.Errorf("d.EventsTable.BulkSelectStateEventByNID: %w", err)
		}
		lists = append(lists, types.StateEntryList{
			StateBlockNID: stateBlockNIDs[i],
			StateEntries:  eventNIDs,
		})
	}
	return lists, nil
}

func (d *Database) SetRoomAlias(ctx context.Context, alias string, roomID string, creatorUserID string) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.RoomAliasesTable.InsertRoomAlias(ctx, txn, alias, roomID, creatorUserID)
	})
}

func (d *Database) GetRoomIDForAlias(ctx context.Context, alias string) (string, error) {
	return d.RoomAliasesTable.SelectRoomIDFromAlias(ctx, nil, alias)
}

func (d *Database) GetAliasesForRoomID(ctx context.Context, roomID string) ([]string, error) {
	return d.RoomAliasesTable.SelectAliasesFromRoomID(ctx, nil, roomID)
}

func (d *Database) GetCreatorIDForAlias(
	ctx context.Context, alias string,
) (string, error) {
	return d.RoomAliasesTable.SelectCreatorIDFromAlias(ctx, nil, alias)
}

func (d *Database) RemoveRoomAlias(ctx context.Context, alias string) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.RoomAliasesTable.DeleteRoomAlias(ctx, txn, alias)
	})
}

func (d *Database) GetMembership(ctx context.Context, roomNID types.RoomNID, requestSenderID spec.SenderID) (membershipEventNID types.EventNID, stillInRoom, isRoomforgotten bool, err error) {
	var requestSenderUserNID types.EventStateKeyNID
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		requestSenderUserNID, err = d.assignStateKeyNID(ctx, txn, string(requestSenderID))
		return err
	})
	if err != nil {
		return 0, false, false, fmt.Errorf("d.assignStateKeyNID: %w", err)
	}

	senderMembershipEventNID, senderMembership, isRoomforgotten, err := d.MembershipTable.SelectMembershipFromRoomAndTarget(
		ctx, nil, roomNID, requestSenderUserNID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		// The user has never been a member of that room
		return 0, false, false, nil
	} else if err != nil {
		return
	}

	return senderMembershipEventNID, senderMembership == tables.MembershipStateJoin, isRoomforgotten, nil
}

func (d *Database) GetMembershipEventNIDsForRoom(
	ctx context.Context, roomNID types.RoomNID, joinOnly bool, localOnly bool,
) ([]types.EventNID, error) {
	return d.getMembershipEventNIDsForRoom(ctx, nil, roomNID, joinOnly, localOnly)
}

func (d *Database) getMembershipEventNIDsForRoom(
	ctx context.Context, txn *sql.Tx, roomNID types.RoomNID, joinOnly bool, localOnly bool,
) ([]types.EventNID, error) {
	if joinOnly {
		return d.MembershipTable.SelectMembershipsFromRoomAndMembership(
			ctx, txn, roomNID, tables.MembershipStateJoin, localOnly,
		)
	}

	return d.MembershipTable.SelectMembershipsFromRoom(ctx, txn, roomNID, localOnly)
}

func (d *Database) GetInvitesForUser(
	ctx context.Context,
	roomNID types.RoomNID,
	targetUserNID types.EventStateKeyNID,
) (senderUserIDs []types.EventStateKeyNID, eventIDs []string, inviteEventJSON []byte, err error) {
	return d.InvitesTable.SelectInviteActiveForUserInRoom(ctx, nil, targetUserNID, roomNID)
}

func (d *EventDatabase) Events(ctx context.Context, roomVersion gomatrixserverlib.RoomVersion, eventNIDs []types.EventNID) ([]types.Event, error) {
	return d.events(ctx, nil, roomVersion, eventNIDs)
}

func (d *EventDatabase) events(
	ctx context.Context, txn *sql.Tx, roomVersion gomatrixserverlib.RoomVersion, inputEventNIDs types.EventNIDs,
) ([]types.Event, error) {
	sort.Sort(inputEventNIDs)
	events := make(map[types.EventNID]gomatrixserverlib.PDU, len(inputEventNIDs))
	eventNIDs := make([]types.EventNID, 0, len(inputEventNIDs))
	for _, nid := range inputEventNIDs {
		if event, ok := d.Cache.GetRoomServerEvent(nid); ok && event != nil {
			events[nid] = event
		} else {
			eventNIDs = append(eventNIDs, nid)
		}
	}
	// If we don't need to get any events from the database, short circuit now
	if len(eventNIDs) == 0 {
		results := make([]types.Event, 0, len(inputEventNIDs))
		for _, nid := range inputEventNIDs {
			event, ok := events[nid]
			if !ok || event == nil {
				return nil, types.EventJSONMissingError(nid)
			}
			results = append(results, types.Event{
				EventNID: nid,
				PDU:      event,
			})
		}
		if !redactionsArePermanent {
			d.applyRedactions(results)
		}
		return results, nil
	}
	eventJSONs, err := d.EventJSONTable.BulkSelectEventJSON(ctx, txn, eventNIDs)
	if err != nil {
		return nil, err
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, txn, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}

	verImpl, err := gomatrixserverlib.GetRoomVersion(roomVersion)
	if err != nil {
		return nil, err
	}

	for _, eventJSON := range eventJSONs {
		redacted := gjson.GetBytes(eventJSON.EventJSON, "unsigned.redacted_because").Exists()
		events[eventJSON.EventNID], err = verImpl.NewEventFromTrustedJSONWithEventID(
			eventIDs[eventJSON.EventNID], eventJSON.EventJSON, redacted,
		)
		if err != nil {
			return nil, err
		}
		if event := events[eventJSON.EventNID]; event != nil {
			d.Cache.StoreRoomServerEvent(eventJSON.EventNID, &types.HeaderedEvent{PDU: event})
		}
	}
	results := make([]types.Event, 0, len(inputEventNIDs))
	for _, nid := range inputEventNIDs {
		event, ok := events[nid]
		if !ok || event == nil {
			return nil, types.EventJSONMissingError(nid)
		}
		results = append(results, types.Event{
			EventNID: nid,
			PDU:      event,
		})
	}
	if !redactionsArePermanent {
		d.applyRedactions(results)
	}
	return results, nil
}

func (d *Database) BulkSelectSnapshotsFromEventIDs(
	ctx context.Context, eventIDs []string,
) (map[types.StateSnapshotNID][]string, error) {
	return d.EventsTable.BulkSelectSnapshotsFromEventIDs(ctx, nil, eventIDs)
}

func (d *Database) MembershipUpdater(
	ctx context.Context, roomID, targetUserID string,
	targetLocal bool, roomVersion gomatrixserverlib.RoomVersion,
) (*MembershipUpdater, error) {
	txn, err := d.DB.Begin()
	if err != nil {
		return nil, err
	}
	var updater *MembershipUpdater
	_ = d.Writer.Do(d.DB, txn, func(txn *sql.Tx) error {
		updater, err = NewMembershipUpdater(ctx, d, txn, roomID, targetUserID, targetLocal, roomVersion)
		return err
	})
	if err != nil {
		// Without the updater the caller cannot end the transaction.
		_ = txn.Rollback()
		return nil, err
	}
	return updater, nil
}

func (d *Database) GetRoomUpdater(
	ctx context.Context, roomInfo *types.RoomInfo,
) (*RoomUpdater, error) {
	if d.GetRoomUpdaterFn != nil {
		return d.GetRoomUpdaterFn(ctx, roomInfo)
	}
	txn, err := d.DB.Begin()
	if err != nil {
		return nil, err
	}
	var updater *RoomUpdater
	_ = d.Writer.Do(d.DB, txn, func(txn *sql.Tx) error {
		updater, err = NewRoomUpdater(ctx, d, txn, roomInfo)
		return err
	})
	return updater, err
}

func (d *Database) IsEventRejected(ctx context.Context, roomNID types.RoomNID, eventID string) (bool, error) {
	return d.EventsTable.SelectEventRejected(ctx, nil, roomNID, eventID)
}

// AssignRoomNID returns the numeric ID of a room, allocating one if this
// server does not know the room yet. It fails with ErrRoomVersionMismatch if
// the room is known with another version.
func (d *Database) AssignRoomNID(ctx context.Context, roomID spec.RoomID, roomVersion gomatrixserverlib.RoomVersion) (roomNID types.RoomNID, err error) {
	// This should already be checked, let's check it anyway.
	_, err = gomatrixserverlib.GetRoomVersion(roomVersion)
	if err != nil {
		return 0, err
	}
	var storedVersion gomatrixserverlib.RoomVersion
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomNID, storedVersion, err = d.assignRoomNID(ctx, txn, roomID.String(), roomVersion)
		return err
	})
	if err != nil {
		return 0, err
	}
	// The transaction is committed, so the room can be cached.
	d.cacheRoom(roomNID, roomID.String(), storedVersion)
	return roomNID, nil
}

// CreateRoomNID allocates the numeric ID of a room this server is creating.
// Unlike AssignRoomNID, it reports false, and allocates nothing, if the room
// ID is already taken, so that two rooms never share one. In room versions
// whose room ID is the hash of the create event, two create events with the
// same sender, content and millisecond timestamp give the same room ID.
func (d *Database) CreateRoomNID(ctx context.Context, roomID spec.RoomID, roomVersion gomatrixserverlib.RoomVersion) (roomNID types.RoomNID, created bool, err error) {
	if _, err = gomatrixserverlib.GetRoomVersion(roomVersion); err != nil {
		return 0, false, err
	}
	if _, ok := d.Cache.GetRoomServerRoomNID(roomID.String()); ok {
		return 0, false, nil
	}
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomNID, err = d.RoomsTable.InsertRoomNID(ctx, txn, roomID.String(), roomVersion)
		if errors.Is(err, sql.ErrNoRows) {
			// The insert did nothing, as the room ID is taken.
			return nil
		}
		created = err == nil
		return err
	})
	if err != nil || !created {
		return 0, false, err
	}
	d.Cache.StoreRoomServerRoomID(roomNID, roomID.String())
	d.Cache.StoreRoomVersion(roomID.String(), roomVersion)
	return roomNID, true, nil
}

// GetOrCreateRoomInfo gets or creates a new RoomInfo, which is only safe to use with functions only needing a roomVersion or roomNID.
func (d *Database) GetOrCreateRoomInfo(ctx context.Context, event gomatrixserverlib.PDU) (roomInfo *types.RoomInfo, err error) {
	// Get the default room version. If the client doesn't supply a room_version
	// then we will use our configured default to create the room.
	// https://matrix.org/docs/spec/client_server/r0.6.0#post-matrix-client-r0-createroom
	// Note that the below logic depends on the m.room.create event being the
	// first event that is persisted to the database when creating or joining a
	// room.
	var roomVersion gomatrixserverlib.RoomVersion
	if roomVersion, err = extractRoomVersionFromCreateEvent(event); err != nil {
		return nil, fmt.Errorf("extractRoomVersionFromCreateEvent: %w", err)
	}

	roomNID, nidOK := d.Cache.GetRoomServerRoomNID(event.RoomID().String())
	cachedRoomVersion, versionOK := d.Cache.GetRoomVersion(event.RoomID().String())
	// if we found both, the roomNID and version in our cache, no need to query the database
	if nidOK && versionOK {
		if err = checkRoomVersion(event.RoomID().String(), roomVersion, cachedRoomVersion); err != nil {
			return nil, err
		}
		return &types.RoomInfo{
			RoomNID:     roomNID,
			RoomVersion: cachedRoomVersion,
		}, nil
	}

	var storedVersion gomatrixserverlib.RoomVersion
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomNID, storedVersion, err = d.assignRoomNID(ctx, txn, event.RoomID().String(), roomVersion)
		return err
	})
	if err != nil {
		return nil, err
	}
	d.cacheRoom(roomNID, event.RoomID().String(), storedVersion)
	if storedVersion != "" {
		roomVersion = storedVersion
	}
	return &types.RoomInfo{
		RoomVersion: roomVersion,
		RoomNID:     roomNID,
	}, nil
}

func (d *Database) GetRoomVersion(ctx context.Context, roomID string) (gomatrixserverlib.RoomVersion, error) {
	cachedRoomVersion, versionOK := d.Cache.GetRoomVersion(roomID)
	if versionOK {
		return cachedRoomVersion, nil
	}

	roomInfo, err := d.RoomInfo(ctx, roomID)
	if err != nil {
		return "", err
	}
	if roomInfo == nil {
		return "", nil
	}
	return roomInfo.RoomVersion, nil
}

func (d *Database) GetOrCreateEventTypeNID(ctx context.Context, eventType string) (eventTypeNID types.EventTypeNID, err error) {
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		if eventTypeNID, err = d.assignEventTypeNID(ctx, txn, eventType); err != nil {
			return fmt.Errorf("d.assignEventTypeNID: %w", err)
		}
		return nil
	})
	return eventTypeNID, err
}

func (d *Database) GetOrCreateEventStateKeyNID(ctx context.Context, eventStateKey *string) (eventStateKeyNID types.EventStateKeyNID, err error) {
	if eventStateKey == nil {
		return 0, nil
	}

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		if eventStateKeyNID, err = d.assignStateKeyNID(ctx, txn, *eventStateKey); err != nil {
			return fmt.Errorf("d.assignStateKeyNID: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	return eventStateKeyNID, nil
}

func (d *EventDatabase) StoreEvent(
	ctx context.Context, event gomatrixserverlib.PDU,
	roomInfo *types.RoomInfo, eventTypeNID types.EventTypeNID, eventStateKeyNID types.EventStateKeyNID,
	authEventNIDs []types.EventNID, isRejected, isOutlier bool,
) (types.EventNID, types.StateAtEvent, error) {
	var (
		eventNID types.EventNID
		stateNID types.StateSnapshotNID
		err      error
	)

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		if eventNID, stateNID, err = d.EventsTable.InsertEvent(
			ctx,
			txn,
			roomInfo.RoomNID,
			eventTypeNID,
			eventStateKeyNID,
			event.EventID(),
			authEventNIDs,
			event.Depth(),
			isRejected,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// We've already inserted the event so select the numeric event ID
				eventNID, stateNID, err = d.EventsTable.SelectEvent(ctx, txn, event.EventID())
			} else if err != nil {
				return fmt.Errorf("d.EventsTable.InsertEvent: %w", err)
			}
			if err != nil {
				return fmt.Errorf("d.EventsTable.SelectEvent: %w", err)
			}
		}

		if err = d.EventJSONTable.InsertEventJSON(ctx, txn, eventNID, event.JSON()); err != nil {
			return fmt.Errorf("d.EventJSONTable.InsertEventJSON: %w", err)
		}

		// Outliers aren't part of the room DAG here, so their prev events stay
		// forward extremities. Otherwise fetching the state of a gap would drop
		// our own forward extremities, and with them the state which has to be
		// resolved against what the other server told us. The prev events are
		// recorded if the event arrives again as a regular event.
		if prevEvents := event.PrevEventIDs(); len(prevEvents) > 0 && !isOutlier {
			// Create an updater - NB: on sqlite this WILL create a txn as we are directly calling the shared DB form of
			// GetLatestEventsForUpdate - not via the SQLiteDatabase form which has `nil` txns. This
			// function only does SELECTs though so the created txn (at this point) is just a read txn like
			// any other so this is fine. If we ever update GetLatestEventsForUpdate or NewLatestEventsUpdater
			// to do writes however then this will need to go inside `Writer.Do`.

			// The following is a copy of RoomUpdater.StorePreviousEvents
			for _, eventID := range prevEvents {
				if err = d.PrevEventsTable.InsertPreviousEvent(ctx, txn, eventID, eventNID); err != nil {
					return fmt.Errorf("u.d.PrevEventsTable.InsertPreviousEvent: %w", err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return 0, types.StateAtEvent{}, fmt.Errorf("d.Writer.Do: %w", err)
	}

	// We should attempt to update the previous events table with any
	// references that this new event makes. We do this using a latest
	// events updater because it somewhat works as a mutex, ensuring
	// that there's a row-level lock on the latest room events (well,
	// on Postgres at least).

	return eventNID, types.StateAtEvent{
		BeforeStateSnapshotNID: stateNID,
		StateEntry: types.StateEntry{
			StateKeyTuple: types.StateKeyTuple{
				EventTypeNID:     eventTypeNID,
				EventStateKeyNID: eventStateKeyNID,
			},
			EventNID: eventNID,
		},
	}, err
}

func (d *Database) PublishRoom(ctx context.Context, roomID, appserviceID, networkID string, publish bool) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.PublishedTable.UpsertRoomPublished(ctx, txn, roomID, appserviceID, networkID, publish)
	})
}

func (d *Database) GetPublishedRoom(ctx context.Context, roomID string) (bool, error) {
	return d.PublishedTable.SelectPublishedFromRoomID(ctx, nil, roomID)
}

func (d *Database) GetPublishedRooms(ctx context.Context, networkID string, includeAllNetworks bool) ([]string, error) {
	return d.PublishedTable.SelectAllPublishedRooms(ctx, nil, networkID, true, includeAllNetworks)
}

func (d *Database) MissingAuthPrevEvents(
	ctx context.Context, e gomatrixserverlib.PDU,
) (missingAuth, missingPrev []string, err error) {
	authEventNIDs, err := d.EventNIDs(ctx, e.AuthEventIDs())
	if err != nil {
		return nil, nil, fmt.Errorf("d.EventNIDs: %w", err)
	}
	for _, authEventID := range e.AuthEventIDs() {
		if _, ok := authEventNIDs[authEventID]; !ok {
			missingAuth = append(missingAuth, authEventID)
		}
	}

	for _, prevEventID := range e.PrevEventIDs() {
		state, err := d.StateAtEventIDs(ctx, []string{prevEventID})
		if err != nil || len(state) == 0 || (!state[0].IsCreate() && state[0].BeforeStateSnapshotNID == 0) {
			missingPrev = append(missingPrev, prevEventID)
		}
	}

	return
}

// checkRoomVersion fails if a caller names another version for a room than the
// stored one. Either is empty if it is not known: only a create event carries
// the room version.
func checkRoomVersion(roomID string, roomVersion, storedVersion gomatrixserverlib.RoomVersion) error {
	if roomVersion != "" && storedVersion != "" && roomVersion != storedVersion {
		return fmt.Errorf("room %s has version %q, not %q: %w", roomID, storedVersion, roomVersion, types.ErrRoomVersionMismatch)
	}
	return nil
}

// cacheRoom caches the NID of a room and the version stored for it. The cache
// of room versions is immutable, so it must only ever see the stored version.
func (d *Database) cacheRoom(roomNID types.RoomNID, roomID string, storedVersion gomatrixserverlib.RoomVersion) {
	d.Cache.StoreRoomServerRoomID(roomNID, roomID)
	if storedVersion != "" {
		d.Cache.StoreRoomVersion(roomID, storedVersion)
	}
}

// assignRoomNID returns the NID of a room and the version stored for it, and
// inserts the room if there is none yet. For a room that exists, it fails with
// ErrRoomVersionMismatch if roomVersion is another version. A NID it inserts exists only once the transaction is committed,
// so it does not cache it: a NID cached from a transaction that is rolled
// back stores the room's events under a room that does not exist. Callers
// that commit the transaction themselves cache it after the commit.
func (d *Database) assignRoomNID(
	ctx context.Context, txn *sql.Tx, roomID string, roomVersion gomatrixserverlib.RoomVersion,
) (types.RoomNID, gomatrixserverlib.RoomVersion, error) {
	roomNID, nidOK := d.Cache.GetRoomServerRoomNID(roomID)
	storedVersion, versionOK := d.Cache.GetRoomVersion(roomID)
	if !nidOK {
		// Check if we already have a numeric ID in the database.
		var err error
		roomNID, err = d.RoomsTable.SelectRoomNID(ctx, txn, roomID)
		if errors.Is(err, sql.ErrNoRows) {
			// We don't have a numeric ID so insert one into the database.
			roomNID, err = d.RoomsTable.InsertRoomNID(ctx, txn, roomID, roomVersion)
			if err == nil {
				return roomNID, roomVersion, nil
			}
			if errors.Is(err, sql.ErrNoRows) {
				// We raced with another insert so run the select again.
				roomNID, err = d.RoomsTable.SelectRoomNID(ctx, txn, roomID)
			}
		}
		if err != nil {
			return 0, "", err
		}
	}
	if !versionOK {
		info, err := d.RoomsTable.SelectRoomInfo(ctx, txn, roomID)
		if err != nil {
			return 0, "", err
		}
		if info != nil {
			storedVersion = info.RoomVersion
		}
	}
	if err := checkRoomVersion(roomID, roomVersion, storedVersion); err != nil {
		return 0, "", err
	}
	d.cacheRoom(roomNID, roomID, storedVersion)
	return roomNID, storedVersion, nil
}

func (d *Database) assignEventTypeNID(
	ctx context.Context, txn *sql.Tx, eventType string,
) (types.EventTypeNID, error) {
	eventTypeNID, ok := d.Cache.GetEventTypeKey(eventType)
	if ok {
		return eventTypeNID, nil
	}
	// Check if we already have a numeric ID in the database.
	eventTypeNID, err := d.EventTypesTable.SelectEventTypeNID(ctx, txn, eventType)
	if errors.Is(err, sql.ErrNoRows) {
		// We don't have a numeric ID so insert one into the database.
		eventTypeNID, err = d.EventTypesTable.InsertEventTypeNID(ctx, txn, eventType)
		if errors.Is(err, sql.ErrNoRows) {
			// We raced with another insert so run the select again.
			eventTypeNID, err = d.EventTypesTable.SelectEventTypeNID(ctx, txn, eventType)
		}
	}
	if err != nil {
		return 0, err
	}
	d.Cache.StoreEventTypeKey(eventTypeNID, eventType)
	return eventTypeNID, nil
}

func (d *EventDatabase) assignStateKeyNID(
	ctx context.Context, txn *sql.Tx, eventStateKey string,
) (types.EventStateKeyNID, error) {
	eventStateKeyNID, ok := d.Cache.GetEventStateKeyNID(eventStateKey)
	if ok {
		return eventStateKeyNID, nil
	}
	// Check if we already have a numeric ID in the database.
	eventStateKeyNID, err := d.EventStateKeysTable.SelectEventStateKeyNID(ctx, txn, eventStateKey)
	if errors.Is(err, sql.ErrNoRows) {
		// We don't have a numeric ID so insert one into the database.
		eventStateKeyNID, err = d.EventStateKeysTable.InsertEventStateKeyNID(ctx, txn, eventStateKey)
		if errors.Is(err, sql.ErrNoRows) {
			// We raced with another insert so run the select again.
			eventStateKeyNID, err = d.EventStateKeysTable.SelectEventStateKeyNID(ctx, txn, eventStateKey)
		}
	}
	if err != nil {
		return 0, err
	}
	d.Cache.StoreEventStateKey(eventStateKeyNID, eventStateKey)
	return eventStateKeyNID, nil
}

func extractRoomVersionFromCreateEvent(event gomatrixserverlib.PDU) (
	gomatrixserverlib.RoomVersion, error,
) {
	var err error
	var roomVersion gomatrixserverlib.RoomVersion
	// Look for m.room.create events.
	if event.Type() != spec.MRoomCreate {
		return gomatrixserverlib.RoomVersion(""), nil
	}
	roomVersion = gomatrixserverlib.RoomVersionV1
	var createContent gomatrixserverlib.CreateContent
	// The m.room.create event contains an optional "room_version" key in
	// the event content, so we need to unmarshal that first.
	if err = json.Unmarshal(event.Content(), &createContent); err != nil {
		return gomatrixserverlib.RoomVersion(""), err
	}
	// A room version was specified in the event content?
	if createContent.RoomVersion != nil {
		roomVersion = *createContent.RoomVersion
	}
	return roomVersion, err
}

// MaybeRedactEvent manages the redacted status of events. There's two cases to consider in order to comply with the spec:
// "servers should not apply or send redactions to clients until both the redaction event and original event have been seen, and are valid."
// https://matrix.org/docs/spec/rooms/v3#authorization-rules-for-events
// These cases are:
//   - This is a redaction event, redact the event it references if we know about it.
//   - This is a normal event which may have been previously redacted.
//
// In the first case, check if we have the referenced event then apply the redaction, else store it
// in the redactions table with validated=FALSE. In the second case, check if there is a redaction for it:
// if there is then apply the redactions and set validated=TRUE.
//
// When an event is redacted, the redacted event JSON is modified to add an `unsigned.redacted_because` field. We use this field
// when loading events to determine whether to apply redactions. This keeps the hot-path of reading events quick as we don't need
// to cross-reference with other tables when loading.
//
// Returns the redaction event and the redacted event if this call resulted in a redaction.
//
//nolint:gocyclo
func (d *EventDatabase) MaybeRedactEvent(
	ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, event gomatrixserverlib.PDU, plResolver state.PowerLevelResolver,
	querier api.QuerySenderIDAPI,
) (gomatrixserverlib.PDU, gomatrixserverlib.PDU, error) {
	var (
		redactionEvent, redactedEvent *types.Event
		err                           error
		validated                     bool
		ignoreRedaction               bool
	)

	wErr := d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		isRedactionEvent := event.Type() == spec.MRoomRedaction && event.StateKey() == nil
		if isRedactionEvent {
			// an event which redacts itself should be ignored
			if event.EventID() == event.Redacts() {
				return nil
			}

			err = d.RedactionsTable.InsertRedaction(ctx, txn, tables.RedactionInfo{
				Validated:        false,
				RedactionEventID: event.EventID(),
				RedactsEventID:   event.Redacts(),
			})
			if err != nil {
				return fmt.Errorf("d.RedactionsTable.InsertRedaction: %w", err)
			}
		}

		redactionEvent, redactedEvent, validated, err = d.loadRedactionPair(ctx, txn, roomInfo, eventNID, event)
		switch {
		case err != nil:
			return fmt.Errorf("d.loadRedactionPair: %w", err)
		case validated || redactedEvent == nil || redactionEvent == nil:
			// we've seen this redaction before or there is nothing to redact
			return nil
		case redactedEvent.RoomID().String() != redactionEvent.RoomID().String():
			// redactions across rooms aren't allowed
			ignoreRedaction = true
			return nil
		}

		sender1Domain := ""
		sender1, err1 := querier.QueryUserIDForSender(ctx, redactedEvent.RoomID(), redactedEvent.SenderID())
		if err1 == nil {
			sender1Domain = string(sender1.Domain())
		}
		sender2Domain := ""
		sender2, err2 := querier.QueryUserIDForSender(ctx, redactedEvent.RoomID(), redactionEvent.SenderID())
		if err2 == nil {
			sender2Domain = string(sender2.Domain())
		}
		var powerlevels *gomatrixserverlib.PowerLevelContent
		powerlevels, err = plResolver.Resolve(ctx, redactionEvent.EventID())
		if err != nil {
			return err
		}

		// On v12+ rooms the room creator (and any additional_creators) has
		// implicit infinite power and is not listed in m.room.power_levels.
		isPrivilegedCreator := false
		createEvent, createErr := plResolver.CreateEvent(ctx, redactionEvent.EventID())
		if createErr == nil && createEvent != nil {
			verImpl, verErr := gomatrixserverlib.GetRoomVersion(createEvent.Version())
			if verErr == nil && verImpl.PrivilegedCreators() &&
				slices.Contains(gomatrixserverlib.CreatorsFromCreateEvent(createEvent), string(redactionEvent.SenderID())) {
				isPrivilegedCreator = true
			}
		}

		senderLevel := powerlevels.UserLevel(redactionEvent.SenderID())
		switch {
		case isPrivilegedCreator:
			// The sender is a privileged creator (v12+); they have implicit power to redact.
		case senderLevel >= powerlevels.Redact:
			// 1. The power level of the redaction event’s sender is greater than or equal to the redact level.
		case sender1Domain != "" && sender2Domain != "" && sender1Domain == sender2Domain:
			// 2. The domain of the redaction event’s sender matches that of the original event’s sender.
		default:
			logrus.WithFields(logrus.Fields{
				"room_id":            redactionEvent.RoomID().String(),
				"redaction_event_id": redactionEvent.EventID(),
				"redacted_event_id":  redactedEvent.EventID(),
				"redaction_sender":   redactionEvent.SenderID(),
				"redacted_sender":    redactedEvent.SenderID(),
				"redaction_domain":   sender2Domain,
				"redacted_domain":    sender1Domain,
				"sender_power_level": senderLevel,
				"required_redact_pl": powerlevels.Redact,
			}).Warn("Ignoring redaction: sender lacks redact power level and is not on the same domain as the redacted event's sender")
			ignoreRedaction = true
			return nil
		}

		// The event itself, not its *types.Event wrapper, whose JSON would
		// nest it under "PDU".
		if err = d.writeRedaction(ctx, txn, roomInfo, redactedEvent, redactionEvent.PDU); err != nil {
			return err
		}

		err = d.RedactionsTable.MarkRedactionValidated(ctx, txn, redactionEvent.EventID(), true)
		if err != nil {
			return fmt.Errorf("d.RedactionsTable.MarkRedactionValidated: %w", err)
		}

		return nil
	})
	if wErr != nil {
		return nil, nil, err
	}
	if ignoreRedaction || redactionEvent == nil || redactedEvent == nil {
		return nil, nil, nil
	}
	return redactionEvent.PDU, redactedEvent.PDU, nil
}

// writeRedaction stores the redacted form of an event, with redactionEvent as
// its redacted_because. It keeps the content for room moderators (MSC2815)
// and drops the event's annotation.
func (d *EventDatabase) writeRedaction(ctx context.Context, txn *sql.Tx, roomInfo *types.RoomInfo, redactedEvent *types.Event, redactionEvent gomatrixserverlib.PDU) error {
	var err error
	// Keep the content for room moderators (MSC2815), unless an earlier
	// redaction already removed it.
	var originalJSON []byte
	if d.RedactedContentRetention != 0 && roomInfo != nil && !redactedEvent.Redacted() &&
		!gjson.GetBytes(redactedEvent.JSON(), "unsigned.redacted_because").Exists() {
		originalJSON = slices.Clone(redactedEvent.JSON())
	}

	// mark the event as redacted
	if redactionsArePermanent {
		redactedEvent.Redact()
	}

	err = redactedEvent.SetUnsignedField("redacted_because", redactionEvent)
	if err != nil {
		return fmt.Errorf("redactedEvent.SetUnsignedField: %w", err)
	}
	// NOTSPEC: sytest relies on this unspecced field existing :(
	err = redactedEvent.SetUnsignedField("redacted_by", redactionEvent.EventID())
	if err != nil {
		return fmt.Errorf("redactedEvent.SetUnsignedField: %w", err)
	}
	// overwrite the eventJSON table
	err = d.EventJSONTable.InsertEventJSON(ctx, txn, redactedEvent.EventNID, redactedEvent.JSON())
	if err != nil {
		return fmt.Errorf("d.EventJSONTable.InsertEventJSON: %w", err)
	}

	if originalJSON != nil {
		err = d.RedactedContentTable.InsertRedactedContent(ctx, txn, redactedEvent.EventNID, roomInfo.RoomNID, originalJSON, time.Now().UnixMilli())
		if err != nil {
			return fmt.Errorf("d.RedactedContentTable.InsertRedactedContent: %w", err)
		}
	}

	// A redacted annotation no longer counts as a duplicate.
	err = d.AnnotationsTable.DeleteAnnotation(ctx, txn, redactedEvent.EventID())
	if err != nil {
		return fmt.Errorf("d.AnnotationsTable.DeleteAnnotation: %w", err)
	}

	// We remove the entry from the cache, as if we just "StoreRoomServerEvent", we can't be
	// certain that the cached entry actually is updated, since ristretto is eventual-persistent.
	d.Cache.InvalidateRoomServerEvent(redactedEvent.EventNID)
	return nil
}

// loadRedactionPair returns both the redaction event and the redacted event, else nil.
func (d *EventDatabase) loadRedactionPair(
	ctx context.Context, txn *sql.Tx, roomInfo *types.RoomInfo, eventNID types.EventNID, event gomatrixserverlib.PDU,
) (*types.Event, *types.Event, bool, error) {
	var redactionEvent, redactedEvent *types.Event
	var info *tables.RedactionInfo
	var err error
	isRedactionEvent := event.Type() == spec.MRoomRedaction && event.StateKey() == nil

	var eventBeingRedacted string
	if isRedactionEvent {
		eventBeingRedacted = event.Redacts()
		redactionEvent = &types.Event{
			EventNID: eventNID,
			PDU:      event,
		}
	} else {
		eventBeingRedacted = event.EventID() // maybe, we'll see if we have info
		redactedEvent = &types.Event{
			EventNID: eventNID,
			PDU:      event,
		}
	}

	info, err = d.RedactionsTable.SelectRedactionInfoByEventBeingRedacted(ctx, txn, eventBeingRedacted)
	if err != nil {
		return nil, nil, false, err
	}
	if info == nil {
		// this event hasn't been redacted or we don't have the redaction for it yet
		return nil, nil, false, nil
	}

	if isRedactionEvent {
		redactedEvent = d.loadEvent(ctx, roomInfo, info.RedactsEventID)
	} else {
		redactionEvent = d.loadEvent(ctx, roomInfo, info.RedactionEventID)
	}

	return redactionEvent, redactedEvent, info.Validated, nil
}

// applyRedactions will redact events that have an `unsigned.redacted_because` field.
func (d *EventDatabase) applyRedactions(events []types.Event) {
	for i := range events {
		if result := gjson.GetBytes(events[i].Unsigned(), "redacted_because"); result.Exists() {
			events[i].Redact()
		}
	}
}

// loadEvent loads a single event or returns nil on any problems/missing event.
func (d *EventDatabase) loadEvent(ctx context.Context, roomInfo *types.RoomInfo, eventID string) *types.Event {
	nids, err := d.EventNIDs(ctx, []string{eventID})
	if err != nil {
		return nil
	}
	if len(nids) == 0 {
		return nil
	}
	if roomInfo == nil {
		return nil
	}
	evs, err := d.Events(ctx, roomInfo.RoomVersion, []types.EventNID{nids[eventID].EventNID})
	if err != nil {
		return nil
	}
	if len(evs) != 1 {
		return nil
	}
	return &evs[0]
}

func (d *Database) GetHistoryVisibilityState(ctx context.Context, roomInfo *types.RoomInfo, eventID string, domain string) ([]gomatrixserverlib.PDU, error) {
	eventStates, err := d.EventsTable.BulkSelectStateAtEventByID(ctx, nil, []string{eventID})
	if err != nil {
		return nil, err
	}
	stateSnapshotNID := eventStates[0].BeforeStateSnapshotNID
	if stateSnapshotNID == 0 {
		return nil, nil
	}
	eventNIDs, err := d.StateSnapshotTable.BulkSelectStateForHistoryVisibility(ctx, nil, stateSnapshotNID, domain)
	if err != nil {
		return nil, err
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}
	verImpl, err := gomatrixserverlib.GetRoomVersion(roomInfo.RoomVersion)
	if err != nil {
		return nil, err
	}
	events := make([]gomatrixserverlib.PDU, 0, len(eventNIDs))
	for _, eventNID := range eventNIDs {
		data, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, []types.EventNID{eventNID})
		if err != nil {
			return nil, err
		}
		ev, err := verImpl.NewEventFromTrustedJSONWithEventID(eventIDs[eventNID], data[0].EventJSON, false)
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, nil
}

// GetStateEvent returns the current state event of a given type for a given room with a given state key
// If no event could be found, returns nil
// If there was an issue during the retrieval, returns an error.
func (d *Database) GetStateEvent(ctx context.Context, roomID, evType, stateKey string) (*types.HeaderedEvent, error) {
	roomInfo, err := d.roomInfo(ctx, nil, roomID)
	if err != nil {
		return nil, err
	}
	if roomInfo == nil {
		return nil, fmt.Errorf("room %s doesn't exist", roomID)
	}
	// e.g invited rooms
	if roomInfo.IsStub() {
		return nil, nil
	}
	eventTypeNID, err := d.GetOrCreateEventTypeNID(ctx, evType)
	if errors.Is(err, sql.ErrNoRows) {
		// No rooms have an event of this type, otherwise we'd have an event type NID
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stateKeyNID, err := d.GetOrCreateEventStateKeyNID(ctx, &stateKey)
	if errors.Is(err, sql.ErrNoRows) {
		// No rooms have a state event with this state key, otherwise we'd have an state key NID
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := d.loadStateAtSnapshot(ctx, roomInfo.StateSnapshotNID())
	if err != nil {
		return nil, err
	}
	var eventNIDs []types.EventNID
	for _, e := range entries {
		if e.EventTypeNID == eventTypeNID && e.EventStateKeyNID == stateKeyNID {
			eventNIDs = append(eventNIDs, e.EventNID)
		}
	}
	verImpl, err := gomatrixserverlib.GetRoomVersion(roomInfo.RoomVersion)
	if err != nil {
		return nil, err
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}
	// return the event requested
	for _, e := range entries {
		if e.EventTypeNID == eventTypeNID && e.EventStateKeyNID == stateKeyNID {
			cachedEvent, ok := d.Cache.GetRoomServerEvent(e.EventNID)
			if ok {
				return &types.HeaderedEvent{PDU: cachedEvent}, nil
			}
			data, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, []types.EventNID{e.EventNID})
			if err != nil {
				return nil, err
			}
			if len(data) == 0 {
				return nil, fmt.Errorf("GetStateEvent: no json for event nid %d", e.EventNID)
			}
			ev, err := verImpl.NewEventFromTrustedJSONWithEventID(eventIDs[e.EventNID], data[0].EventJSON, false)
			if err != nil {
				return nil, err
			}
			return &types.HeaderedEvent{PDU: ev}, nil
		}
	}

	return nil, nil
}

// Same as GetStateEvent but returns all matching state events with this event type. Returns no error
// if there are no events with this event type.
func (d *Database) GetStateEventsWithEventType(ctx context.Context, roomID, evType string) ([]*types.HeaderedEvent, error) {
	roomInfo, err := d.roomInfo(ctx, nil, roomID)
	if err != nil {
		return nil, err
	}
	if roomInfo == nil {
		return nil, fmt.Errorf("room %s doesn't exist", roomID)
	}
	// e.g invited rooms
	if roomInfo.IsStub() {
		return nil, nil
	}
	eventTypeNID, err := d.EventTypesTable.SelectEventTypeNID(ctx, nil, evType)
	if errors.Is(err, sql.ErrNoRows) {
		// No rooms have an event of this type, otherwise we'd have an event type NID
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := d.loadStateAtSnapshot(ctx, roomInfo.StateSnapshotNID())
	if err != nil {
		return nil, err
	}
	var eventNIDs []types.EventNID
	for _, e := range entries {
		if e.EventTypeNID == eventTypeNID {
			eventNIDs = append(eventNIDs, e.EventNID)
		}
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}
	// return the events requested
	eventPairs, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, eventNIDs)
	if err != nil {
		return nil, err
	}
	if len(eventPairs) == 0 {
		return nil, nil
	}
	verImpl, err := gomatrixserverlib.GetRoomVersion(roomInfo.RoomVersion)
	if err != nil {
		return nil, err
	}
	var result []*types.HeaderedEvent
	for _, pair := range eventPairs {
		ev, err := verImpl.NewEventFromTrustedJSONWithEventID(eventIDs[pair.EventNID], pair.EventJSON, false)
		if err != nil {
			return nil, err
		}
		result = append(result, &types.HeaderedEvent{PDU: ev})
	}

	return result, nil
}

// GetRoomsByMembership returns a list of room IDs matching the provided membership and user ID (as state_key).
func (d *Database) GetRoomsByMembership(ctx context.Context, userID spec.UserID, membership string) ([]string, error) {
	var membershipState tables.MembershipState
	switch membership {
	case "join":
		membershipState = tables.MembershipStateJoin
	case "invite":
		membershipState = tables.MembershipStateInvite
	case "leave":
		membershipState = tables.MembershipStateLeaveOrBan
	case "ban":
		membershipState = tables.MembershipStateLeaveOrBan
	default:
		return nil, fmt.Errorf("GetRoomsByMembership: invalid membership %s", membership)
	}

	// Convert provided user ID to NID
	userNID, err := d.EventStateKeysTable.SelectEventStateKeyNID(ctx, nil, userID.String())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		} else {
			return nil, fmt.Errorf("SelectEventStateKeyNID: cannot map user ID to state key NIDs: %w", err)
		}
	}

	// Use this NID to fetch all associated room keys (for pseudo ID rooms)
	roomKeyMap, err := d.UserRoomKeyTable.SelectAllPublicKeysForUser(ctx, nil, userNID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			roomKeyMap = map[types.RoomNID]ed25519.PublicKey{}
		} else {
			return nil, fmt.Errorf("SelectAllPublicKeysForUser: could not select user room public keys for user: %w", err)
		}
	}

	var eventStateKeyNIDs []types.EventStateKeyNID

	// If there are room keys (i.e. this user is in pseudo ID rooms), then gather the appropriate NIDs
	if len(roomKeyMap) != 0 {
		// Convert keys to string representation
		userRoomKeys := make([]string, len(roomKeyMap))
		i := 0
		for _, key := range roomKeyMap {
			userRoomKeys[i] = spec.Base64Bytes(key).Encode()
			i += 1
		}

		// Convert the string representation to its NID
		pseudoIDStateKeys, sqlErr := d.EventStateKeysTable.BulkSelectEventStateKeyNID(ctx, nil, userRoomKeys)
		if sqlErr != nil {
			if errors.Is(sqlErr, sql.ErrNoRows) {
				pseudoIDStateKeys = map[string]types.EventStateKeyNID{}
			} else {
				return nil, fmt.Errorf("BulkSelectEventStateKeyNID: could not select state keys for public room keys: %w", err)
			}
		}

		// Collect all NIDs together
		eventStateKeyNIDs = make([]types.EventStateKeyNID, len(pseudoIDStateKeys)+1)
		eventStateKeyNIDs[0] = userNID
		i = 1
		for _, nid := range pseudoIDStateKeys {
			eventStateKeyNIDs[i] = nid
			i += 1
		}
	} else {
		// If there are no room keys (so no pseudo ID rooms), we only need to care about the user ID NID.
		eventStateKeyNIDs = []types.EventStateKeyNID{userNID}
	}

	// Fetch rooms that match membership for each NID
	roomNIDs := []types.RoomNID{}
	for _, nid := range eventStateKeyNIDs {
		var roomNIDsChunk []types.RoomNID
		roomNIDsChunk, err = d.MembershipTable.SelectRoomsWithMembership(ctx, nil, nid, membershipState)
		if err != nil {
			return nil, fmt.Errorf("GetRoomsByMembership: failed to SelectRoomsWithMembership: %w", err)
		}
		roomNIDs = append(roomNIDs, roomNIDsChunk...)
	}

	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, roomNIDs)
	if err != nil {
		return nil, fmt.Errorf("GetRoomsByMembership: failed to lookup room nids: %w", err)
	}
	if len(roomIDs) != len(roomNIDs) {
		return nil, fmt.Errorf("GetRoomsByMembership: missing room IDs, got %d want %d", len(roomIDs), len(roomNIDs))
	}
	return roomIDs, nil
}

// GetBulkStateACLs is a lighter weight form of GetBulkStateContent, which only returns ACL state events.
func (d *Database) GetBulkStateACLs(ctx context.Context, roomIDs []string) ([]tables.StrippedEvent, error) {
	tuples := []gomatrixserverlib.StateKeyTuple{{EventType: "m.room.server_acl", StateKey: ""}}

	var eventNIDs []types.EventNID
	eventNIDToVer := make(map[types.EventNID]gomatrixserverlib.RoomVersion)
	// TODO: This feels like this is going to be really slow...
	for _, roomID := range roomIDs {
		roomInfo, err2 := d.roomInfo(ctx, nil, roomID)
		if err2 != nil {
			return nil, fmt.Errorf("GetBulkStateACLs: failed to load room info for room %s : %w", roomID, err2)
		}
		// for unknown rooms or rooms which we don't have the current state, skip them.
		if roomInfo == nil || roomInfo.IsStub() {
			continue
		}
		// No querier needed, as we don't actually do state resolution
		stateRes := state.NewStateResolution(d, roomInfo, nil)
		entries, err2 := stateRes.LoadStateAtSnapshotForStringTuples(ctx, roomInfo.StateSnapshotNID(), tuples)
		if err2 != nil {
			return nil, fmt.Errorf("GetBulkStateACLs: failed to load state for room %s : %w", roomID, err2)
		}
		for _, entry := range entries {
			eventNIDs = append(eventNIDs, entry.EventNID)
			eventNIDToVer[entry.EventNID] = roomInfo.RoomVersion
		}
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}
	events, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, eventNIDs)
	if err != nil {
		return nil, fmt.Errorf("GetBulkStateACLs: failed to load event JSON for event nids: %w", err)
	}
	result := make([]tables.StrippedEvent, len(events))
	for i := range events {
		roomVer := eventNIDToVer[events[i].EventNID]
		verImpl, err := gomatrixserverlib.GetRoomVersion(roomVer)
		if err != nil {
			return nil, err
		}
		ev, err := verImpl.NewEventFromTrustedJSONWithEventID(eventIDs[events[i].EventNID], events[i].EventJSON, false)
		if err != nil {
			return nil, fmt.Errorf("GetBulkStateACLs: failed to load event JSON for event NID %v : %w", events[i].EventNID, err)
		}
		result[i] = tables.StrippedEvent{
			EventType:    ev.Type(),
			RoomID:       ev.RoomID().String(),
			StateKey:     *ev.StateKey(),
			ContentValue: tables.ExtractContentValue(&types.HeaderedEvent{PDU: ev}),
		}
	}

	return result, nil
}

// GetBulkStateContent returns all state events which match a given room ID and a given state key tuple. Both must be satisfied for a match.
// If a tuple has the StateKey of '*' and allowWildcards=true then all state events with the EventType should be returned.
func (d *Database) GetBulkStateContent(ctx context.Context, roomIDs []string, tuples []gomatrixserverlib.StateKeyTuple, allowWildcards bool) ([]tables.StrippedEvent, error) {
	eventTypes := make([]string, 0, len(tuples))
	for _, tuple := range tuples {
		eventTypes = append(eventTypes, tuple.EventType)
	}
	// we don't bother failing the request if we get asked for event types we don't know about, as all that would result in is no matches which
	// isn't a failure.
	eventTypeNIDMap, err := d.eventTypeNIDs(ctx, nil, eventTypes)
	if err != nil {
		return nil, fmt.Errorf("GetBulkStateContent: failed to map event type nids: %w", err)
	}
	typeNIDSet := make(map[types.EventTypeNID]bool)
	for _, nid := range eventTypeNIDMap {
		typeNIDSet[nid] = true
	}

	allowWildcard := make(map[types.EventTypeNID]bool)
	eventStateKeys := make([]string, 0, len(tuples))
	for _, tuple := range tuples {
		if allowWildcards && tuple.StateKey == "*" {
			allowWildcard[eventTypeNIDMap[tuple.EventType]] = true
			continue
		}
		eventStateKeys = append(eventStateKeys, tuple.StateKey)
	}

	eventStateKeyNIDMap, err := d.eventStateKeyNIDs(ctx, nil, eventStateKeys)
	if err != nil {
		return nil, fmt.Errorf("GetBulkStateContent: failed to map state key nids: %w", err)
	}
	stateKeyNIDSet := make(map[types.EventStateKeyNID]bool)
	for _, nid := range eventStateKeyNIDMap {
		stateKeyNIDSet[nid] = true
	}

	var eventNIDs []types.EventNID
	eventNIDToVer := make(map[types.EventNID]gomatrixserverlib.RoomVersion)
	// TODO: This feels like this is going to be really slow...
	for _, roomID := range roomIDs {
		roomInfo, err2 := d.roomInfo(ctx, nil, roomID)
		if err2 != nil {
			return nil, fmt.Errorf("GetBulkStateContent: failed to load room info for room %s : %w", roomID, err2)
		}
		// for unknown rooms or rooms which we don't have the current state, skip them.
		if roomInfo == nil || roomInfo.IsStub() {
			continue
		}
		// TODO: This is inefficient as we're loading the _entire_ state, but only care about a subset of it.
		// This is why GetBulkStateACLs exists. LoadStateAtSnapshotForStringTuples only loads the state we care about,
		// but is unfortunately not able to load wildcard state keys.
		entries, err2 := d.loadStateAtSnapshot(ctx, roomInfo.StateSnapshotNID())
		if err2 != nil {
			return nil, fmt.Errorf("GetBulkStateContent: failed to load state for room %s : %w", roomID, err2)
		}
		for _, entry := range entries {
			if typeNIDSet[entry.EventTypeNID] {
				if allowWildcard[entry.EventTypeNID] || stateKeyNIDSet[entry.EventStateKeyNID] {
					eventNIDs = append(eventNIDs, entry.EventNID)
					eventNIDToVer[entry.EventNID] = roomInfo.RoomVersion
				}
			}
		}
	}
	eventIDs, err := d.EventsTable.BulkSelectEventID(ctx, nil, eventNIDs)
	if err != nil {
		eventIDs = map[types.EventNID]string{}
	}
	events, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, eventNIDs)
	if err != nil {
		return nil, fmt.Errorf("GetBulkStateContent: failed to load event JSON for event nids: %w", err)
	}
	result := make([]tables.StrippedEvent, len(events))
	for i := range events {
		roomVer := eventNIDToVer[events[i].EventNID]
		verImpl, err := gomatrixserverlib.GetRoomVersion(roomVer)
		if err != nil {
			return nil, err
		}
		ev, err := verImpl.NewEventFromTrustedJSONWithEventID(eventIDs[events[i].EventNID], events[i].EventJSON, false)
		if err != nil {
			return nil, fmt.Errorf("GetBulkStateContent: failed to load event JSON for event NID %v : %w", events[i].EventNID, err)
		}
		result[i] = tables.StrippedEvent{
			EventType:    ev.Type(),
			RoomID:       ev.RoomID().String(),
			StateKey:     *ev.StateKey(),
			ContentValue: tables.ExtractContentValue(&types.HeaderedEvent{PDU: ev}),
		}
	}

	return result, nil
}

// JoinedUsersSetInRooms returns a map of how many times the given users appear in the specified rooms.
func (d *Database) JoinedUsersSetInRooms(ctx context.Context, roomIDs, userIDs []string, localOnly bool) (map[string]int, error) {
	roomNIDs, err := d.RoomsTable.BulkSelectRoomNIDs(ctx, nil, roomIDs)
	if err != nil {
		return nil, err
	}
	userNIDsMap, err := d.eventStateKeyNIDs(ctx, nil, userIDs)
	if err != nil {
		return nil, err
	}
	userNIDs := make([]types.EventStateKeyNID, 0, len(userNIDsMap))
	nidToUserID := make(map[types.EventStateKeyNID]string, len(userNIDsMap))
	for id, nid := range userNIDsMap {
		userNIDs = append(userNIDs, nid)
		nidToUserID[nid] = id
	}
	userNIDToCount, err := d.MembershipTable.SelectJoinedUsersSetForRooms(ctx, nil, roomNIDs, userNIDs, localOnly)
	if err != nil {
		return nil, err
	}
	stateKeyNIDs := make([]types.EventStateKeyNID, len(userNIDToCount))
	i := 0
	for nid := range userNIDToCount {
		stateKeyNIDs[i] = nid
		i++
	}
	// If we didn't have any userIDs to look up, get the UserIDs for the returned userNIDToCount now
	if len(userIDs) == 0 {
		nidToUserID, err = d.EventStateKeys(ctx, stateKeyNIDs)
		if err != nil {
			return nil, err
		}
	}
	result := make(map[string]int, len(userNIDToCount))
	for nid, count := range userNIDToCount {
		result[nidToUserID[nid]] = count
	}
	return result, nil
}

// GetLeftUsers calculates users we (the server) don't share a room with anymore.
func (d *Database) GetLeftUsers(ctx context.Context, userIDs []string) ([]string, error) {
	// Get the userNID for all users with a stale device list
	stateKeyNIDMap, err := d.EventStateKeyNIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}

	userNIDs := make([]types.EventStateKeyNID, 0, len(stateKeyNIDMap))
	userNIDtoUserID := make(map[types.EventStateKeyNID]string, len(stateKeyNIDMap))
	// Create a map from userNID -> userID
	for userID, nid := range stateKeyNIDMap {
		userNIDs = append(userNIDs, nid)
		userNIDtoUserID[nid] = userID
	}

	// Get all users whose membership is still join, knock or invite.
	stillJoinedUsersNIDs, err := d.MembershipTable.SelectJoinedUsers(ctx, nil, userNIDs)
	if err != nil {
		return nil, err
	}

	// Remove joined users from the "user with stale devices" list, which contains left AND joined users
	for _, joinedUser := range stillJoinedUsersNIDs {
		delete(userNIDtoUserID, joinedUser)
	}

	// The users still in our userNIDtoUserID map are the users we don't share a room with anymore,
	// and the return value we are looking for.
	leftUsers := make([]string, 0, len(userNIDtoUserID))
	for _, userID := range userNIDtoUserID {
		leftUsers = append(leftUsers, userID)
	}

	return leftUsers, nil
}

// GetUsersInRooms returns which of the given users are joined, invited or
// knocking in a room this server knows the membership of.
func (d *Database) GetUsersInRooms(ctx context.Context, userIDs []string) ([]string, error) {
	stateKeyNIDMap, err := d.EventStateKeyNIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	userNIDs := make([]types.EventStateKeyNID, 0, len(stateKeyNIDMap))
	userNIDtoUserID := make(map[types.EventStateKeyNID]string, len(stateKeyNIDMap))
	for userID, nid := range stateKeyNIDMap {
		userNIDs = append(userNIDs, nid)
		userNIDtoUserID[nid] = userID
	}
	if len(userNIDs) == 0 {
		return nil, nil
	}
	inRooms, err := d.MembershipTable.SelectJoinedUsers(ctx, nil, userNIDs)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(inRooms))
	for _, nid := range inRooms {
		if userID, ok := userNIDtoUserID[nid]; ok {
			result = append(result, userID)
		}
	}
	return result, nil
}

// GetLocalServerInRoom returns true if we think we're in a given room or false otherwise.
func (d *Database) GetLocalServerInRoom(ctx context.Context, roomNID types.RoomNID) (bool, error) {
	return d.MembershipTable.SelectLocalServerInRoom(ctx, nil, roomNID)
}

// AnyLocalMemberNotForgotten reports whether the given room has at least
// one local membership row with forgotten = false. Used by auto-purge
// in the on_all_forgotten mode to keep the room around until every local
// user has explicitly forgotten it.
func (d *Database) AnyLocalMemberNotForgotten(ctx context.Context, roomNID types.RoomNID) (bool, error) {
	return d.MembershipTable.SelectAnyLocalMemberNotForgotten(ctx, nil, roomNID)
}

// GetServerInRoom returns true if we think a server is in a given room or false otherwise.
func (d *Database) GetServerInRoom(ctx context.Context, roomNID types.RoomNID, serverName spec.ServerName) (bool, error) {
	return d.MembershipTable.SelectServerInRoom(ctx, nil, roomNID, serverName)
}

// GetKnownUsers searches all users that userID knows about.
func (d *Database) GetKnownUsers(ctx context.Context, userID, searchString string, limit int) ([]string, error) {
	stateKeyNID, err := d.EventStateKeysTable.SelectEventStateKeyNID(ctx, nil, userID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// The user has never been in a room, but can still see users in public rooms.
		// No membership has the zero NID as its target, so this matches no shared rooms.
		stateKeyNID = 0
	case err != nil:
		return nil, err
	}
	return d.MembershipTable.SelectKnownUsers(ctx, nil, stateKeyNID, searchString, limit)
}

// joinedMemberEventsBatch bounds the rooms and the users looked up at once,
// so that both together stay below SQLite's limit on bound variables.
const joinedMemberEventsBatch = 400

// GetJoinedMemberEvents returns the join events of those of userIDs whose
// current membership in those of roomIDs that exist is join, in one query
// unless there are more rooms or users than fit in one.
func (d *Database) GetJoinedMemberEvents(ctx context.Context, roomIDs, userIDs []string) ([]tables.JoinedMemberEvent, error) {
	var result []tables.JoinedMemberEvent
	for r := 0; r < len(roomIDs); r += joinedMemberEventsBatch {
		rooms := roomIDs[r:min(r+joinedMemberEventsBatch, len(roomIDs))]
		for u := 0; u < len(userIDs); u += joinedMemberEventsBatch {
			users := userIDs[u:min(u+joinedMemberEventsBatch, len(userIDs))]
			events, err := d.MembershipTable.SelectJoinedMemberEvents(ctx, nil, rooms, users)
			if err != nil {
				return nil, err
			}
			result = append(result, events...)
		}
	}
	return result, nil
}

// usersSharingRoomBatch bounds the users looked up at once, below SQLite's
// limit on bound variables.
const usersSharingRoomBatch = 500

// UsersSharingRoom returns those of otherUserIDs that have a membership of
// any kind in a room that userID is joined or invited to, or in a room
// published in the room directory, and the senders of userID's invites
// (MSC4263).
//
// In rooms with pseudo IDs, memberships belong to per-room keys rather than
// user IDs, so they cannot be matched: for a user in such a room, every
// user counts as sharing one.
func (d *Database) UsersSharingRoom(ctx context.Context, userID string, otherUserIDs []string) ([]string, error) {
	userNID, err := d.EventStateKeysTable.SelectEventStateKeyNID(ctx, nil, userID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// The user has never been in a room, but still sees the members of
		// published rooms. No membership has the zero NID as its target.
		userNID = 0
	case err != nil:
		return nil, err
	}
	if userNID != 0 {
		roomKeys, keysErr := d.UserRoomKeyTable.SelectAllPublicKeysForUser(ctx, nil, userNID)
		if keysErr != nil && !errors.Is(keysErr, sql.ErrNoRows) {
			return nil, keysErr
		}
		if len(roomKeys) > 0 {
			return otherUserIDs, nil
		}
	}
	result := make([]string, 0, len(otherUserIDs))
	for start := 0; start < len(otherUserIDs); start += usersSharingRoomBatch {
		batch := otherUserIDs[start:min(start+usersSharingRoomBatch, len(otherUserIDs))]
		// Users who have never been in a room have no NID, and are not given one.
		otherNIDsMap, err := d.EventStateKeysTable.BulkSelectEventStateKeyNID(ctx, nil, batch)
		if err != nil {
			return nil, err
		}
		otherNIDs := make([]types.EventStateKeyNID, 0, len(otherNIDsMap))
		nidToUserID := make(map[types.EventStateKeyNID]string, len(otherNIDsMap))
		for id, nid := range otherNIDsMap {
			otherNIDs = append(otherNIDs, nid)
			nidToUserID[nid] = id
		}
		sharing, err := d.MembershipTable.SelectUsersSharingRoom(ctx, nil, userNID, otherNIDs)
		if err != nil {
			return nil, err
		}
		for _, nid := range sharing {
			result = append(result, nidToUserID[nid])
		}
	}
	return result, nil
}

func (d *Database) RoomsWithACLs(ctx context.Context) ([]string, error) {
	eventTypeNID, err := d.GetOrCreateEventTypeNID(ctx, "m.room.server_acl")
	if err != nil {
		return nil, err
	}

	roomNIDs, err := d.EventsTable.SelectRoomsWithEventTypeNID(ctx, nil, eventTypeNID)
	if err != nil {
		return nil, err
	}

	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, roomNIDs)
	if err != nil {
		return nil, err
	}

	return roomIDs, nil
}

// EmptyRooms returns all rooms that the local server has left.
//
// Semantics: a room is "empty" when no local user has a joined membership.
// This intentionally ignores the auto-purge mode — callers like the
// /admin/emptyRooms endpoint want to see that specific case regardless of
// what auto-purge is configured to do. For the auto-purge sweep, use
// PurgeableRooms which respects the mode.
func (d *Database) EmptyRooms(ctx context.Context) ([]string, error) {
	eventTypeNID := types.EventTypeNID(5) //nolint:mnd

	roomNIDs, err := d.EventsTable.SelectRoomsWithEventTypeNID(ctx, nil, eventTypeNID)
	if err != nil {
		return nil, err
	}

	// Figure out if we are joined to the rooms
	leftRoomsNIDs := make([]types.RoomNID, 0, len(roomNIDs))
	for i := 0; i < len(roomNIDs); i++ {
		inRoom, err := d.GetLocalServerInRoom(ctx, roomNIDs[i])
		if err != nil {
			return nil, err
		}
		if inRoom {
			continue
		}
		// Server is not in the room anymore
		leftRoomsNIDs = append(leftRoomsNIDs, roomNIDs[i])
	}

	return d.RoomsTable.BulkSelectRoomIDs(ctx, nil, leftRoomsNIDs)
}

// PurgeableRooms returns the room IDs eligible for auto-purge under the
// given mode. Returns nil (no rooms, no error) when mode is AutoPurgeNever
// so callers can call it unconditionally.
func (d *Database) PurgeableRooms(ctx context.Context, mode config.AutoPurgeMode) ([]string, error) {
	if mode == config.AutoPurgeNever {
		return nil, nil
	}
	eventTypeNID := types.EventTypeNID(5) //nolint:mnd

	roomNIDs, err := d.EventsTable.SelectRoomsWithEventTypeNID(ctx, nil, eventTypeNID)
	if err != nil {
		return nil, err
	}

	purgeable := make([]types.RoomNID, 0, len(roomNIDs))
	for i := range roomNIDs {
		// A room is only empty once a local membership has been applied
		// and later left or forgotten. Without any local membership row it
		// is still being created or joined: its membership events are
		// stored before the membership table is updated, and purging it in
		// that window would delete a room its creator is about to enter.
		applied, err := d.MembershipTable.SelectAnyLocalMembership(ctx, nil, roomNIDs[i])
		if err != nil {
			return nil, err
		}
		if !applied {
			continue
		}
		var keep bool
		switch mode {
		case config.AutoPurgeOnEmpty:
			inRoom, err := d.GetLocalServerInRoom(ctx, roomNIDs[i])
			if err != nil {
				return nil, err
			}
			keep = inRoom
		case config.AutoPurgeOnAllForgotten:
			anyMember, err := d.AnyLocalMemberNotForgotten(ctx, roomNIDs[i])
			if err != nil {
				return nil, err
			}
			keep = anyMember
		default:
			// AutoPurgeNever is handled above; an unknown value is treated
			// the same as "do nothing" rather than purging optimistically.
			return nil, nil
		}
		if keep {
			continue
		}
		purgeable = append(purgeable, roomNIDs[i])
	}

	return d.RoomsTable.BulkSelectRoomIDs(ctx, nil, purgeable)
}

// ForgetRoom sets a users room to forgotten. If the room is not known
// (e.g. it was purged by the auto-purge feature or an admin call to
// /admin/purgeRoom), ForgetRoom is a no-op: the user is, by definition,
// not still a member of a room that does not exist, so the operation is
// idempotent.
func (d *Database) ForgetRoom(ctx context.Context, senderID, roomID string, forget bool) error {
	roomNIDs, err := d.RoomsTable.BulkSelectRoomNIDs(ctx, nil, []string{roomID})
	if err != nil {
		return err
	}
	if len(roomNIDs) == 0 {
		return nil
	}
	if len(roomNIDs) > 1 {
		return fmt.Errorf("expected one room, got %d", len(roomNIDs))
	}
	stateKeyNID, err := d.EventStateKeysTable.SelectEventStateKeyNID(ctx, nil, senderID)
	if err != nil {
		return err
	}

	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.MembershipTable.UpdateForgetMembership(ctx, nil, roomNIDs[0], stateKeyNID, forget)
	})
}

// RetentionRoomIDs returns the IDs of every room the roomserver holds
// events for (MSC1763).
func (d *Database) RetentionRoomIDs(ctx context.Context) ([]string, error) {
	roomNIDs, err := d.EventsTable.SelectRoomsWithEventTypeNID(ctx, nil, types.MRoomCreateNID)
	if err != nil {
		return nil, fmt.Errorf("d.EventsTable.SelectRoomsWithEventTypeNID: %w", err)
	}
	return d.RoomsTable.BulkSelectRoomIDs(ctx, nil, roomNIDs)
}

// PurgeExpiredEvents deletes a batch of expired non-state events of a room
// (MSC1763). The candidates are read before the room is locked, since
// finding them may read many events, and the transaction that deletes them
// holds the room's lock only for the deletes.
func (d *Database) PurgeExpiredEvents(
	ctx context.Context, roomID string, beforeTS int64, afterNID types.EventNID, limit int,
) (purged []string, next types.EventNID, done bool, err error) {
	roomInfo, err := d.roomInfo(ctx, nil, roomID)
	if err != nil {
		return nil, afterNID, false, fmt.Errorf("d.roomInfo: %w", err)
	}
	if roomInfo == nil {
		return nil, afterNID, true, nil
	}
	candidates, err := d.RetentionPurge.SelectExpiredEventCandidates(ctx, nil, roomInfo.RoomNID, afterNID, beforeTS, limit)
	if err != nil {
		return nil, afterNID, false, fmt.Errorf("d.RetentionPurge.SelectExpiredEventCandidates: %w", err)
	}
	done = len(candidates) < limit
	next = afterNID
	if len(candidates) > 0 {
		next = candidates[len(candidates)-1].EventNID
	}
	var purgedNIDs []types.EventNID
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		// Locking the room serializes the purge with the processing of new
		// events, so a forward extremity is never deleted.
		roomNID, err := d.RoomsTable.SelectRoomNIDForUpdate(ctx, txn, roomID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				done = true
				return nil
			}
			return fmt.Errorf("d.RoomsTable.SelectRoomNIDForUpdate: %w", err)
		}
		partial, err := d.PartialStateTable.SelectPartialStateRoom(ctx, txn, roomNID)
		if err != nil {
			return fmt.Errorf("d.PartialStateTable.SelectPartialStateRoom: %w", err)
		}
		if partial {
			done = true
			return nil
		}
		// Forward extremities are never purged. Neither is the last event
		// sent to the output log, which the room updater looks up and which
		// need not be a forward extremity, nor any event after it: the room's
		// input worker processes the room's events one at a time and stores
		// each before it locks the room, so an event still in flight has a
		// higher NID than the last one sent, and purging it would fail its
		// processing. Candidates come in NID order, so the batch stops there.
		keep, lastSent, _, err := d.RoomsTable.SelectLatestEventsNIDsForUpdate(ctx, txn, roomNID)
		if err != nil {
			return fmt.Errorf("d.RoomsTable.SelectLatestEventsNIDsForUpdate: %w", err)
		}
		for _, c := range candidates {
			if c.EventNID >= lastSent {
				done = true
				break
			}
			if slices.Contains(keep, c.EventNID) {
				continue
			}
			ts := gjson.GetBytes(c.EventJSON, "origin_server_ts")
			if ts.Type != gjson.Number || ts.Int() >= beforeTS {
				continue
			}
			if err = d.RetentionPurge.PurgeEvent(ctx, txn, roomNID, roomID, c.EventNID, c.EventID); err != nil {
				return fmt.Errorf("d.RetentionPurge.PurgeEvent: %w", err)
			}
			purged = append(purged, c.EventID)
			purgedNIDs = append(purgedNIDs, c.EventNID)
		}
		return nil
	})
	if err != nil {
		return nil, afterNID, false, err
	}
	for _, nid := range purgedNIDs {
		d.Cache.InvalidateRoomServerEvent(nid)
	}
	return purged, next, done, nil
}

// PurgeRoom removes all information about a given room from the roomserver.
// For large rooms this operation may take a considerable amount of time.
func (d *Database) PurgeRoom(ctx context.Context, roomID string) error {
	err := d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomNID, err := d.RoomsTable.SelectRoomNIDForUpdate(ctx, txn, roomID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("room %s does not exist", roomID)
			}
			return fmt.Errorf("failed to lock the room: %w", err)
		}
		// Drop any partial-state bookkeeping for the room; the generic purge
		// below doesn't cover the roomserver_partial_state_rooms tables, so a
		// room purged mid-resync would otherwise leave orphaned rows behind.
		if _, err = d.PartialStateTable.DeletePartialStateRoom(ctx, txn, roomNID); err != nil {
			return fmt.Errorf("failed to purge partial state: %w", err)
		}
		if err = d.PartialStateEventsTable.DeletePartialStateEventsForRoom(ctx, txn, roomNID); err != nil {
			return fmt.Errorf("failed to purge partial state events: %w", err)
		}
		return d.Purge.PurgeRoom(ctx, txn, roomNID, roomID)
	})
	if err != nil {
		return err
	}
	d.Cache.InvalidateRoom(roomID)
	return nil
}

func (d *Database) UpgradeRoom(ctx context.Context, oldRoomID, newRoomID, eventSender string) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		published, err := d.PublishedTable.SelectPublishedFromRoomID(ctx, txn, oldRoomID)
		if err != nil {
			return fmt.Errorf("failed to get published room: %w", err)
		}
		if published {
			// un-publish old room
			if err = d.PublishedTable.UpsertRoomPublished(ctx, txn, oldRoomID, "", "", false); err != nil {
				return fmt.Errorf("failed to unpublish room: %w", err)
			}
			// publish new room
			if err = d.PublishedTable.UpsertRoomPublished(ctx, txn, newRoomID, "", "", true); err != nil {
				return fmt.Errorf("failed to publish room: %w", err)
			}
		}

		// Migrate any existing room aliases
		aliases, err := d.RoomAliasesTable.SelectAliasesFromRoomID(ctx, txn, oldRoomID)
		if err != nil {
			return fmt.Errorf("failed to get room aliases: %w", err)
		}

		for _, alias := range aliases {
			if err = d.RoomAliasesTable.DeleteRoomAlias(ctx, txn, alias); err != nil {
				return fmt.Errorf("failed to remove room alias: %w", err)
			}
			if err = d.RoomAliasesTable.InsertRoomAlias(ctx, txn, alias, newRoomID, eventSender); err != nil {
				return fmt.Errorf("failed to set room alias: %w", err)
			}
		}
		return nil
	})
}

// InsertUserRoomPrivatePublicKey inserts a new user room key for the given user and room.
// Returns the newly inserted private key or an existing private key. If there is
// an error talking to the database, returns that error.
func (d *Database) InsertUserRoomPrivatePublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID, key ed25519.PrivateKey) (result ed25519.PrivateKey, err error) {
	uID := userID.String()
	stateKeyNIDMap, sErr := d.eventStateKeyNIDs(ctx, nil, []string{uID})
	if sErr != nil {
		return nil, sErr
	}
	stateKeyNID := stateKeyNIDMap[uID]

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomInfo, rErr := d.roomInfo(ctx, txn, roomID.String())
		if rErr != nil {
			return rErr
		}
		if roomInfo == nil {
			return eventutil.ErrRoomNoExists{}
		}

		var iErr error
		result, iErr = d.UserRoomKeyTable.InsertUserRoomPrivatePublicKey(ctx, txn, stateKeyNID, roomInfo.RoomNID, key)
		return iErr
	})
	return result, err
}

// InsertUserRoomPublicKey inserts a new user room key for the given user and room.
// Returns the newly inserted public key or an existing public key. If there is
// an error talking to the database, returns that error.
func (d *Database) InsertUserRoomPublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID, key ed25519.PublicKey) (result ed25519.PublicKey, err error) {
	uID := userID.String()
	stateKeyNIDMap, sErr := d.eventStateKeyNIDs(ctx, nil, []string{uID})
	if sErr != nil {
		return nil, sErr
	}
	stateKeyNID := stateKeyNIDMap[uID]

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomInfo, rErr := d.roomInfo(ctx, txn, roomID.String())
		if rErr != nil {
			return rErr
		}
		if roomInfo == nil {
			return eventutil.ErrRoomNoExists{}
		}

		var iErr error
		result, iErr = d.UserRoomKeyTable.InsertUserRoomPublicKey(ctx, txn, stateKeyNID, roomInfo.RoomNID, key)
		return iErr
	})
	return result, err
}

// SelectUserRoomPrivateKey queries the users room private key.
// If no key exists, returns no key and no error. Otherwise returns
// the key and a database error, if any.
// TODO: Cache this?
func (d *Database) SelectUserRoomPrivateKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID) (key ed25519.PrivateKey, err error) {
	uID := userID.String()
	stateKeyNIDMap, sErr := d.eventStateKeyNIDs(ctx, nil, []string{uID})
	if sErr != nil {
		return nil, sErr
	}
	stateKeyNID := stateKeyNIDMap[uID]

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomInfo, rErr := d.roomInfo(ctx, txn, roomID.String())
		if rErr != nil {
			return rErr
		}
		if roomInfo == nil {
			return eventutil.ErrRoomNoExists{}
		}

		key, sErr = d.UserRoomKeyTable.SelectUserRoomPrivateKey(ctx, txn, stateKeyNID, roomInfo.RoomNID)
		if !errors.Is(sErr, sql.ErrNoRows) {
			return sErr
		}
		return nil
	})
	return
}

// SelectUserRoomPublicKey queries the users room public key.
// If no key exists, returns no key and no error. Otherwise returns
// the key and a database error, if any.
func (d *Database) SelectUserRoomPublicKey(ctx context.Context, userID spec.UserID, roomID spec.RoomID) (key ed25519.PublicKey, err error) {
	uID := userID.String()
	stateKeyNIDMap, sErr := d.eventStateKeyNIDs(ctx, nil, []string{uID})
	if sErr != nil {
		return nil, sErr
	}
	stateKeyNID := stateKeyNIDMap[uID]

	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		roomInfo, rErr := d.roomInfo(ctx, txn, roomID.String())
		if rErr != nil {
			return rErr
		}
		if roomInfo == nil {
			return nil
		}

		key, sErr = d.UserRoomKeyTable.SelectUserRoomPublicKey(ctx, txn, stateKeyNID, roomInfo.RoomNID)
		if !errors.Is(sErr, sql.ErrNoRows) {
			return sErr
		}
		return nil
	})
	return
}

// SelectUserIDsForPublicKeys returns a map from roomID -> map from senderKey -> userID.
func (d *Database) SelectUserIDsForPublicKeys(ctx context.Context, publicKeys map[spec.RoomID][]ed25519.PublicKey) (result map[spec.RoomID]map[string]string, err error) {
	result = make(map[spec.RoomID]map[string]string, len(publicKeys))

	// map all roomIDs to roomNIDs
	query := make(map[types.RoomNID][]ed25519.PublicKey)
	rooms := make(map[types.RoomNID]spec.RoomID)
	for roomID, keys := range publicKeys {
		roomNID, ok := d.Cache.GetRoomServerRoomNID(roomID.String())
		if !ok {
			roomInfo, rErr := d.roomInfo(ctx, nil, roomID.String())
			if rErr != nil {
				return nil, rErr
			}
			if roomInfo == nil {
				logrus.Warnf("missing room info for %s, there will be missing users in the response", roomID.String())
				continue
			}
			roomNID = roomInfo.RoomNID
		}

		query[roomNID] = keys
		rooms[roomNID] = roomID
	}

	// get the user room key pars
	userRoomKeyPairMap, sErr := d.UserRoomKeyTable.BulkSelectUserNIDs(ctx, nil, query)
	if sErr != nil {
		return nil, sErr
	}
	nids := make([]types.EventStateKeyNID, 0, len(userRoomKeyPairMap))
	for _, nid := range userRoomKeyPairMap {
		nids = append(nids, nid.EventStateKeyNID)
	}
	// get the userIDs
	nidMap, seErr := d.EventStateKeys(ctx, nids)
	if seErr != nil {
		return nil, seErr
	}

	// build the result map (roomID -> map publicKey -> userID)
	for publicKey, userRoomKeyPair := range userRoomKeyPairMap {
		userID := nidMap[userRoomKeyPair.EventStateKeyNID]
		roomID := rooms[userRoomKeyPair.RoomNID]
		resMap, exists := result[roomID]
		if !exists {
			resMap = map[string]string{}
		}
		resMap[publicKey] = userID
		result[roomID] = resMap
	}
	return result, err
}

// InsertReportedEvent stores a reported event.
func (d *Database) InsertReportedEvent(
	ctx context.Context,
	roomID, eventID, reportingUserID, reason string,
	score int64,
) (int64, error) {
	roomInfo, err := d.roomInfo(ctx, nil, roomID)
	if err != nil {
		return 0, err
	}
	if roomInfo == nil {
		return 0, fmt.Errorf("room does not exist")
	}

	events, err := d.eventsFromIDs(ctx, nil, roomInfo, []string{eventID}, NoFilter)
	if err != nil {
		return 0, err
	}
	if len(events) == 0 {
		return 0, fmt.Errorf("unable to find requested event")
	}

	stateKeyNIDs, err := d.EventStateKeyNIDs(ctx, []string{reportingUserID, events[0].SenderID().ToUserID().String()})
	if err != nil {
		return 0, fmt.Errorf("failed to query eventStateKeyNIDs: %w", err)
	}

	// We expect exactly 2 stateKeyNIDs
	if len(stateKeyNIDs) != 2 { //nolint:mnd
		return 0, fmt.Errorf("expected 2 stateKeyNIDs, received %d", len(stateKeyNIDs))
	}

	var reportID int64
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		reportID, err = d.ReportedEventsTable.InsertReportedEvent(
			ctx,
			txn,
			roomInfo.RoomNID,
			events[0].EventNID,
			stateKeyNIDs[reportingUserID],
			stateKeyNIDs[events[0].SenderID().ToUserID().String()],
			reason,
			score,
		)
		if err != nil {
			return err
		}
		return nil
	})

	return reportID, err
}

// QueryAdminEventReports returns event reports given a filter.
func (d *Database) QueryAdminEventReports(ctx context.Context, from uint64, limit uint64, backwards bool, userID string, roomID string) ([]api.QueryAdminEventReportsResponse, int64, error) {
	// Filter on roomID, if requested
	var roomNID types.RoomNID
	if roomID != "" {
		roomInfo, err := d.RoomInfo(ctx, roomID)
		if err != nil {
			return nil, 0, err
		}
		roomNID = roomInfo.RoomNID
	}

	// Same as above, but for userID
	var userNID types.EventStateKeyNID
	if userID != "" {
		stateKeysMap, err := d.EventStateKeyNIDs(ctx, []string{userID})
		if err != nil {
			return nil, 0, err
		}
		if len(stateKeysMap) != 1 {
			return nil, 0, fmt.Errorf("failed to get eventStateKeyNID for %s", userID)
		}
		userNID = stateKeysMap[userID]
	}

	// Query all reported events matching the filters
	reports, count, err := d.ReportedEventsTable.SelectReportedEvents(ctx, nil, from, limit, backwards, userNID, roomNID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to SelectReportedEvents: %w", err)
	}

	// TODO: The below code may be inefficient due to many DB round trips and needs to be revisited.
	// 	For the time being, this is "good enough".
	qryRoomNIDs := make([]types.RoomNID, 0, len(reports))
	qryEventNIDs := make([]types.EventNID, 0, len(reports))
	qryStateKeyNIDs := make([]types.EventStateKeyNID, 0, len(reports))
	for _, report := range reports {
		qryRoomNIDs = append(qryRoomNIDs, report.RoomNID)
		qryEventNIDs = append(qryEventNIDs, report.EventNID)
		qryStateKeyNIDs = append(qryStateKeyNIDs, report.ReportingUserNID, report.SenderNID)
	}

	// This also de-dupes the roomIDs, otherwise we would query the same
	// roomIDs in GetBulkStateContent multiple times
	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, qryRoomNIDs)
	if err != nil {
		return nil, 0, err
	}

	// TODO: replace this with something more efficient, as it loads the entire state snapshot.
	stateContent, err := d.GetBulkStateContent(ctx, roomIDs, []gomatrixserverlib.StateKeyTuple{
		{EventType: spec.MRoomName, StateKey: ""},
		{EventType: spec.MRoomCanonicalAlias, StateKey: ""},
	}, false)
	if err != nil {
		return nil, 0, err
	}

	eventIDMap, err := d.EventIDs(ctx, qryEventNIDs)
	if err != nil {
		logrus.WithError(err).Error("unable to map eventNIDs to eventIDs")
		return nil, 0, err
	}
	if len(eventIDMap) != len(qryEventNIDs) {
		return nil, 0, fmt.Errorf("expected %d eventIDs, got %d", len(qryEventNIDs), len(eventIDMap))
	}

	// Get a map from EventStateKeyNID to userID
	userNIDMap, err := d.EventStateKeys(ctx, qryStateKeyNIDs)
	if err != nil {
		logrus.WithError(err).Error("unable to map userNIDs to userIDs")
		return nil, 0, err
	}

	// Create a cache from roomNID to roomID to avoid hitting the DB again
	roomNIDIDCache := make(map[types.RoomNID]string, len(roomIDs))
	for i := 0; i < len(reports); i++ {
		cachedRoomID := roomNIDIDCache[reports[i].RoomNID]
		if cachedRoomID == "" {
			// We need to query this again, as we otherwise don't have a way to match roomNID -> roomID
			roomIDs, err = d.RoomsTable.BulkSelectRoomIDs(ctx, nil, []types.RoomNID{reports[i].RoomNID})
			if err != nil {
				return nil, 0, err
			}
			if len(roomIDs) == 0 || len(roomIDs) > 1 {
				logrus.Warnf("unable to map roomNID %d to a roomID, was this room deleted?", roomNID)
				continue
			}
			roomNIDIDCache[reports[i].RoomNID] = roomIDs[0]
			cachedRoomID = roomIDs[0]
		}

		reports[i].EventID = eventIDMap[reports[i].EventNID]
		reports[i].RoomID = cachedRoomID
		roomName, canonicalAlias := findRoomNameAndCanonicalAlias(stateContent, cachedRoomID)
		reports[i].RoomName = roomName
		reports[i].CanonicalAlias = canonicalAlias
		reports[i].Sender = userNIDMap[reports[i].SenderNID]
		reports[i].UserID = userNIDMap[reports[i].ReportingUserNID]
	}

	return reports, count, nil
}

func (d *Database) QueryAdminEventReport(ctx context.Context, reportID uint64) (api.QueryAdminEventReportResponse, error) {
	report, err := d.ReportedEventsTable.SelectReportedEvent(ctx, nil, reportID)
	if err != nil {
		return api.QueryAdminEventReportResponse{}, err
	}

	// Get a map from EventStateKeyNID to userID
	userNIDMap, err := d.EventStateKeys(ctx, []types.EventStateKeyNID{report.ReportingUserNID, report.SenderNID})
	if err != nil {
		logrus.WithError(err).Error("unable to map userNIDs to userIDs")
		return report, err
	}

	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, []types.RoomNID{report.RoomNID})
	if err != nil {
		return report, err
	}

	if len(roomIDs) != 1 {
		return report, fmt.Errorf("expected one roomID, got %d", len(roomIDs))
	}

	// TODO: replace this with something more efficient, as it loads the entire state snapshot.
	stateContent, err := d.GetBulkStateContent(ctx, roomIDs, []gomatrixserverlib.StateKeyTuple{
		{EventType: spec.MRoomName, StateKey: ""},
		{EventType: spec.MRoomCanonicalAlias, StateKey: ""},
	}, false)
	if err != nil {
		return report, err
	}

	eventIDMap, err := d.EventIDs(ctx, []types.EventNID{report.EventNID})
	if err != nil {
		logrus.WithError(err).Error("unable to map eventNIDs to eventIDs")
		return report, err
	}
	if len(eventIDMap) != 1 {
		return report, fmt.Errorf("expected %d eventIDs, got %d", 1, len(eventIDMap))
	}

	eventJSONs, err := d.EventJSONTable.BulkSelectEventJSON(ctx, nil, []types.EventNID{report.EventNID})
	if err != nil {
		return report, err
	}
	if len(eventJSONs) != 1 {
		return report, fmt.Errorf("expected %d eventJSONs, got %d", 1, len(eventJSONs))
	}

	roomName, canonicalAlias := findRoomNameAndCanonicalAlias(stateContent, roomIDs[0])

	report.Sender = userNIDMap[report.SenderNID]
	report.UserID = userNIDMap[report.ReportingUserNID]
	report.RoomID = roomIDs[0]
	report.RoomName = roomName
	report.CanonicalAlias = canonicalAlias
	report.EventID = eventIDMap[report.EventNID]
	report.EventJSON = eventJSONs[0].EventJSON

	return report, nil
}

// InsertReportedRoom stores a room report (MSC4151).
func (d *Database) InsertReportedRoom(ctx context.Context, roomID, userID, reason string) (reportID int64, err error) {
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		reportID, err = d.ReportedRoomsTable.InsertReportedRoom(ctx, txn, roomID, userID, reason)
		return err
	})
	return
}

// QueryAdminRoomReports lists room reports, newest first when backwards, with
// the current name and canonical alias of each room that is still known.
func (d *Database) QueryAdminRoomReports(
	ctx context.Context, from, limit uint64, backwards bool, userID, roomID string,
) ([]api.QueryAdminRoomReportsResponse, int64, error) {
	reports, count, err := d.ReportedRoomsTable.SelectReportedRooms(ctx, nil, from, limit, backwards, userID, roomID)
	if err != nil || len(reports) == 0 {
		return reports, count, err
	}
	roomIDs := make([]string, 0, len(reports))
	seen := make(map[string]struct{}, len(reports))
	for _, report := range reports {
		if _, ok := seen[report.RoomID]; !ok {
			seen[report.RoomID] = struct{}{}
			roomIDs = append(roomIDs, report.RoomID)
		}
	}
	stateContent, err := d.GetBulkStateContent(ctx, roomIDs, []gomatrixserverlib.StateKeyTuple{
		{EventType: spec.MRoomName, StateKey: ""},
		{EventType: spec.MRoomCanonicalAlias, StateKey: ""},
	}, false)
	if err != nil {
		return nil, 0, err
	}
	for i := range reports {
		reports[i].RoomName, reports[i].CanonicalAlias = findRoomNameAndCanonicalAlias(stateContent, reports[i].RoomID)
	}
	return reports, count, nil
}

// InsertReportedUser stores a user report (MSC4260).
func (d *Database) InsertReportedUser(ctx context.Context, targetUserID, userID, reason string) (reportID int64, err error) {
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		reportID, err = d.ReportedUsersTable.InsertReportedUser(ctx, txn, targetUserID, userID, reason)
		return err
	})
	return
}

// QueryAdminUserReports lists user reports, newest first when backwards.
func (d *Database) QueryAdminUserReports(
	ctx context.Context, from, limit uint64, backwards bool, userID, targetUserID string,
) ([]api.QueryAdminUserReportsResponse, int64, error) {
	return d.ReportedUsersTable.SelectReportedUsers(ctx, nil, from, limit, backwards, userID, targetUserID)
}

func (d *Database) AdminDeleteEventReport(ctx context.Context, reportID uint64) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.ReportedEventsTable.DeleteReportedEvent(ctx, txn, reportID)
	})
}

// IsRoomPartialState returns true if the room has partial state from a faster join (MSC3706).
func (d *Database) IsRoomPartialState(ctx context.Context, roomNID types.RoomNID) (bool, error) {
	return d.PartialStateTable.SelectPartialStateRoom(ctx, nil, roomNID)
}

// GetPartialStateServers returns the list of servers known to be in a partial state room.
func (d *Database) GetPartialStateServers(ctx context.Context, roomNID types.RoomNID) ([]string, error) {
	return d.PartialStateTable.SelectPartialStateServers(ctx, nil, roomNID)
}

// GetPartialStateJoinServer returns the server we joined through for a partial state room.
func (d *Database) GetPartialStateJoinServer(ctx context.Context, roomNID types.RoomNID) (string, error) {
	return d.PartialStateTable.SelectPartialStateJoinedVia(ctx, nil, roomNID)
}

// SetRoomPartialState marks a room as having partial state after a faster join.
func (d *Database) SetRoomPartialState(ctx context.Context, roomNID types.RoomNID, joinEventNID types.EventNID, joinedVia string, serversInRoom []string, deviceListStreamID int64) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.PartialStateTable.InsertPartialStateRoom(ctx, txn, roomNID, joinEventNID, joinedVia, serversInRoom, deviceListStreamID)
	})
}

// ClearRoomPartialState removes the partial state flag from a room after state has been fully synced
// Returns the device list stream ID that was stored at join time for device list replay.
func (d *Database) ClearRoomPartialState(ctx context.Context, roomNID types.RoomNID) (int64, error) {
	var deviceListStreamID int64
	err := d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		var err error
		deviceListStreamID, err = d.PartialStateTable.DeletePartialStateRoom(ctx, txn, roomNID)
		return err
	})
	return deviceListStreamID, err
}

// MarkPartialStateEvent records that the state of an event was calculated
// from partial state (MSC3902). A join event is also recorded as the room's
// join event, unless the room has one already.
func (d *Database) MarkPartialStateEvent(ctx context.Context, roomNID types.RoomNID, eventNID types.EventNID, isJoin bool) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		if err := d.PartialStateEventsTable.InsertPartialStateEvent(ctx, txn, roomNID, eventNID); err != nil {
			return fmt.Errorf("InsertPartialStateEvent: %w", err)
		}
		if isJoin {
			if err := d.PartialStateTable.UpdatePartialStateJoinEventNID(ctx, txn, roomNID, eventNID); err != nil {
				return fmt.Errorf("UpdatePartialStateJoinEventNID: %w", err)
			}
		}
		return nil
	})
}

// PartialStateEventNIDs returns up to limit partial-state events of the
// room, oldest first.
func (d *Database) PartialStateEventNIDs(ctx context.Context, roomNID types.RoomNID, limit int) ([]types.EventNID, error) {
	return d.PartialStateEventsTable.SelectPartialStateEventsForRoom(ctx, nil, roomNID, limit)
}

// PartialStateEvents returns which of the given events have partial state.
func (d *Database) PartialStateEvents(ctx context.Context, eventNIDs []types.EventNID) ([]types.EventNID, error) {
	return d.PartialStateEventsTable.SelectPartialStateEvents(ctx, nil, eventNIDs)
}

// GetPartialStateJoinEventNID returns the join event of a partial state room.
func (d *Database) GetPartialStateJoinEventNID(ctx context.Context, roomNID types.RoomNID) (types.EventNID, error) {
	return d.PartialStateTable.SelectPartialStateJoinEventNID(ctx, nil, roomNID)
}

// GetPartialStateDeviceListStreamID returns the device list stream ID for a partial state room.
func (d *Database) GetPartialStateDeviceListStreamID(ctx context.Context, roomNID types.RoomNID) (int64, error) {
	return d.PartialStateTable.SelectDeviceListStreamID(ctx, nil, roomNID)
}

// ResyncRepairPendingRooms returns the rooms whose forward extremities still
// need repairing after a partial state resync.
func (d *Database) ResyncRepairPendingRooms(ctx context.Context) ([]types.RoomNID, error) {
	return d.RoomsTable.SelectResyncRepairPending(ctx, nil)
}

// GetAllPartialStateRooms returns all rooms that currently have partial state.
func (d *Database) GetAllPartialStateRooms(ctx context.Context) ([]types.RoomNID, error) {
	return d.PartialStateTable.SelectAllPartialStateRooms(ctx, nil)
}

// RoomIDFromNID returns the room ID for a given room NID.
func (d *Database) RoomIDFromNID(ctx context.Context, roomNID types.RoomNID) (string, error) {
	roomIDs, err := d.RoomsTable.BulkSelectRoomIDs(ctx, nil, []types.RoomNID{roomNID})
	if err != nil {
		return "", err
	}
	if len(roomIDs) == 0 {
		return "", fmt.Errorf("room NID %d not found", roomNID)
	}
	return roomIDs[0], nil
}

// findRoomNameAndCanonicalAlias loops over events to find the corresponding room name and canonicalAlias
// for a given roomID.
func findRoomNameAndCanonicalAlias(events []tables.StrippedEvent, roomID string) (name, canonicalAlias string) {
	for _, ev := range events {
		if ev.RoomID != roomID {
			continue
		}
		if ev.EventType == spec.MRoomName {
			name = ev.ContentValue
		}
		if ev.EventType == spec.MRoomCanonicalAlias {
			canonicalAlias = ev.ContentValue
		}
		// We found both wanted values, break the loop
		if name != "" && canonicalAlias != "" {
			break
		}
	}
	return name, canonicalAlias
}

// FIXME TODO: Remove all this - horrible dupe with roomserver/state. Can't use the original impl because of circular loops
// it should live in this package!

func (d *Database) loadStateAtSnapshot(
	ctx context.Context, stateNID types.StateSnapshotNID,
) ([]types.StateEntry, error) {
	stateBlockNIDLists, err := d.StateBlockNIDs(ctx, []types.StateSnapshotNID{stateNID})
	if err != nil {
		return nil, err
	}
	// We've asked for exactly one snapshot from the db so we should have exactly one entry in the result.
	stateBlockNIDList := stateBlockNIDLists[0]

	stateEntryLists, err := d.StateEntries(ctx, stateBlockNIDList.StateBlockNIDs)
	if err != nil {
		return nil, err
	}
	stateEntriesMap := stateEntryListMap(stateEntryLists)

	// Combine all the state entries for this snapshot.
	// The order of state block NIDs in the list tells us the order to combine them in.
	var fullState []types.StateEntry
	for _, stateBlockNID := range stateBlockNIDList.StateBlockNIDs {
		entries, ok := stateEntriesMap.lookup(stateBlockNID)
		if !ok {
			// This should only get hit if the database is corrupt.
			// It should be impossible for an event to reference a NID that doesn't exist
			panic(fmt.Errorf("corrupt DB: Missing state block numeric ID %d", stateBlockNID))
		}
		fullState = append(fullState, entries...)
	}

	// Stable sort so that the most recent entry for each state key stays
	// remains later in the list than the older entries for the same state key.
	sort.Stable(stateEntryByStateKeySorter(fullState))
	// Unique returns the last entry and hence the most recent entry for each state key.
	fullState = fullState[:util.Unique(stateEntryByStateKeySorter(fullState))]
	return fullState, nil
}

type stateEntryListMap []types.StateEntryList

func (m stateEntryListMap) lookup(stateBlockNID types.StateBlockNID) (stateEntries []types.StateEntry, ok bool) {
	list := []types.StateEntryList(m)
	i := sort.Search(len(list), func(i int) bool {
		return list[i].StateBlockNID >= stateBlockNID
	})
	if i < len(list) && list[i].StateBlockNID == stateBlockNID {
		ok = true
		stateEntries = list[i].StateEntries
	}
	return
}

type stateEntryByStateKeySorter []types.StateEntry

func (s stateEntryByStateKeySorter) Len() int { return len(s) }
func (s stateEntryByStateKeySorter) Less(i, j int) bool {
	return s[i].StateKeyTuple.LessThan(s[j].StateKeyTuple)
}
func (s stateEntryByStateKeySorter) Swap(i, j int) { s[i], s[j] = s[j], s[i] }

// ClientTransactionEventID implements storage.RoomDatabase.
func (d *Database) ClientTransactionEventID(
	ctx context.Context, roomID, senderID string, sessionID int64, transactionID string,
) (string, error) {
	eventID, err := d.ClientTransactionsTable.SelectClientTransactionEventID(ctx, nil, roomID, senderID, sessionID, transactionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return eventID, err
}

// StoreClientTransaction implements storage.RoomDatabase. Recording the same
// transaction again keeps the event first recorded for it.
func (d *Database) StoreClientTransaction(
	ctx context.Context, roomID, senderID string, sessionID int64, transactionID, eventID string,
) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.ClientTransactionsTable.InsertClientTransaction(
			ctx, txn, roomID, senderID, sessionID, transactionID, eventID, time.Now().UnixMilli(),
		)
	})
}

// EventSentToOutput implements storage.RoomDatabase.
func (d *Database) EventSentToOutput(ctx context.Context, eventNID types.EventNID) (bool, error) {
	return d.EventsTable.SelectEventSentToOutput(ctx, nil, eventNID)
}

// UnvalidateRedaction implements storage.RoomDatabase.
func (d *Database) UnvalidateRedaction(ctx context.Context, redactionEventID string) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.RedactionsTable.MarkRedactionValidated(ctx, txn, redactionEventID, false)
	})
}

// MarkRedactionPublished implements storage.RoomDatabase.
func (d *Database) MarkRedactionPublished(ctx context.Context, redactionEventID string) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.RedactionsTable.MarkRedactionPublished(ctx, txn, redactionEventID)
	})
}

// ExpireClientTransactions implements storage.RoomDatabase.
func (d *Database) ExpireClientTransactions(ctx context.Context, before time.Time) (removed int64, err error) {
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		removed, err = d.ClientTransactionsTable.DeleteClientTransactionsBefore(ctx, txn, before.UnixMilli())
		return err
	})
	return removed, err
}

// SetRedactedContentRetention implements storage.Database.
func (d *Database) SetRedactedContentRetention(retention time.Duration) {
	d.RedactedContentRetention = retention
}

// redactedContentCutoff returns the earliest redaction time, in
// milliseconds, whose content is still kept.
func (d *EventDatabase) redactedContentCutoff(now time.Time) int64 {
	if d.RedactedContentRetention < 0 {
		return math.MinInt64
	}
	return now.Add(-d.RedactedContentRetention).UnixMilli()
}

// RedactedEventContent implements storage.Database.
func (d *Database) RedactedEventContent(ctx context.Context, roomNID types.RoomNID, eventID string) ([]byte, error) {
	if d.RedactedContentRetention == 0 {
		return nil, nil
	}
	nids, err := d.EventNIDs(ctx, []string{eventID})
	if err != nil {
		return nil, err
	}
	nid, ok := nids[eventID]
	if !ok || nid.RoomNID != roomNID {
		return nil, nil
	}
	return d.RedactedContentTable.SelectRedactedContent(ctx, nil, nid.EventNID, d.redactedContentCutoff(time.Now()))
}

// senderEventCandidatesBatch is how many candidate events
// UnredactedEventsBySender reads at a time.
const senderEventCandidatesBatch = 500

// UnredactedEventsBySender implements storage.Database.
func (d *Database) UnredactedEventsBySender(ctx context.Context, roomNID types.RoomNID, senderID spec.SenderID, limit int) ([]types.SenderEvent, error) {
	sender := string(senderID)
	// The database finds events whose JSON contains the sender's ID as it
	// is encoded there. An ID that JSON may escape is not searched for, so
	// every event is checked.
	needle := sender
	if encoded, err := json.Marshal(sender); err != nil || string(encoded) != `"`+sender+`"` {
		needle = ""
	}
	var result []types.SenderEvent
	before := types.EventNID(math.MaxInt64)
	for len(result) < limit {
		candidates, err := d.SenderEvents.SelectSenderEventCandidates(ctx, nil, roomNID, needle, before, senderEventCandidatesBatch)
		if err != nil {
			return nil, err
		}
		for _, c := range candidates {
			before = c.EventNID
			if gjson.GetBytes(c.EventJSON, "sender").Str != sender {
				continue
			}
			result = append(result, types.SenderEvent{EventID: c.EventID, Undelivered: c.Undelivered})
			if len(result) == limit {
				break
			}
		}
		if len(candidates) < senderEventCandidatesBatch {
			break
		}
	}
	return result, nil
}

// RedactSenderEventsBetween implements storage.Database.
func (d *Database) RedactSenderEventsBetween(
	ctx context.Context, roomInfo *types.RoomInfo, senderID spec.SenderID, afterNID, beforeNID types.EventNID,
	because gomatrixserverlib.PDU, batch int, onBatch func(eventIDs []string) error,
) error {
	sender := string(senderID)
	needle := sender
	if encoded, err := json.Marshal(sender); err != nil || string(encoded) != `"`+sender+`"` {
		needle = ""
	}
	var nids []types.EventNID
	before := beforeNID
	for {
		candidates, err := d.SenderEvents.SelectSenderEventCandidates(ctx, nil, roomInfo.RoomNID, needle, before, senderEventCandidatesBatch)
		if err != nil {
			return err
		}
		done := len(candidates) < senderEventCandidatesBatch
		for _, c := range candidates {
			before = c.EventNID
			if c.EventNID <= afterNID {
				done = true
				break
			}
			if gjson.GetBytes(c.EventJSON, "sender").Str != sender || gjson.GetBytes(c.EventJSON, "unsigned.redacted_because").Exists() {
				continue
			}
			nids = append(nids, c.EventNID)
		}
		if done {
			break
		}
	}
	for start := 0; start < len(nids); start += batch {
		chunk := nids[start:min(start+batch, len(nids))]
		var redacted []string
		err := d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
			redacted = redacted[:0]
			events, err := d.events(ctx, txn, roomInfo.RoomVersion, chunk)
			if err != nil {
				return err
			}
			for i := range events {
				if err = d.writeRedaction(ctx, txn, roomInfo, &events[i], because); err != nil {
					return err
				}
				redacted = append(redacted, events[i].EventID())
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err = onBatch(redacted); err != nil {
			return err
		}
	}
	return nil
}

// RedactEventBecause implements storage.Database.
func (d *Database) RedactEventBecause(ctx context.Context, roomInfo *types.RoomInfo, eventNID types.EventNID, because gomatrixserverlib.PDU) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		events, err := d.events(ctx, txn, roomInfo.RoomVersion, []types.EventNID{eventNID})
		if err != nil || len(events) != 1 || gjson.GetBytes(events[0].JSON(), "unsigned.redacted_because").Exists() {
			return err
		}
		return d.writeRedaction(ctx, txn, roomInfo, &events[0], because)
	})
}

// ExpireRedactedContent implements storage.Database.
func (d *Database) ExpireRedactedContent(ctx context.Context) (removed int64, err error) {
	if d.RedactedContentRetention < 0 {
		return 0, nil
	}
	cutoff := d.redactedContentCutoff(time.Now())
	err = d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		removed, err = d.RedactedContentTable.DeleteRedactedContentBefore(ctx, txn, cutoff)
		return err
	})
	return removed, err
}

// annotationOf returns the target event ID and key of an m.annotation
// relation (MSC2677) in the given event content.
func annotationOf(content []byte) (targetEventID, key string, ok bool) {
	relation := gjson.GetBytes(content, `m\.relates_to`)
	target, annotationKey := relation.Get("event_id"), relation.Get("key")
	if relation.Get("rel_type").Str != "m.annotation" || target.Type != gjson.String || annotationKey.Type != gjson.String {
		return "", "", false
	}
	// PostgreSQL cannot store a NUL character in text, so such annotations
	// are not indexed on either database.
	if strings.ContainsRune(target.Str, 0) || strings.ContainsRune(annotationKey.Str, 0) {
		return "", "", false
	}
	return target.Str, annotationKey.Str, true
}

// StoreAnnotation implements storage.RoomDatabase. It records the event if
// it is an annotation, unless the event has already been redacted.
func (d *Database) StoreAnnotation(ctx context.Context, roomInfo *types.RoomInfo, event gomatrixserverlib.PDU) error {
	targetEventID, key, ok := annotationOf(event.Content())
	if !ok {
		return nil
	}
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		return d.AnnotationsTable.InsertAnnotation(
			ctx, txn, roomInfo.RoomNID, event.EventID(), targetEventID, string(event.SenderID()), event.Type(), key,
		)
	})
}

// AnnotationExists implements storage.Database.
func (d *Database) AnnotationExists(
	ctx context.Context, roomID, targetEventID string, senderID spec.SenderID, eventType, key, excludeEventID string,
) (bool, error) {
	if strings.ContainsRune(targetEventID, 0) || strings.ContainsRune(key, 0) {
		return false, nil // never indexed, see annotationOf
	}
	roomInfo, err := d.RoomInfo(ctx, roomID)
	if err != nil || roomInfo == nil {
		return false, err
	}
	return d.AnnotationsTable.SelectAnnotationExists(
		ctx, nil, roomInfo.RoomNID, targetEventID, string(senderID), eventType, key, excludeEventID,
	)
}

// SetUserErased implements storage.Database.
func (d *Database) SetUserErased(ctx context.Context, userID string, erased bool) error {
	return d.Writer.Do(d.DB, nil, func(txn *sql.Tx) error {
		if erased {
			return d.ErasedUsersTable.InsertErasedUser(ctx, txn, userID, time.Now().UnixMilli())
		}
		return d.ErasedUsersTable.DeleteErasedUser(ctx, txn, userID)
	})
}

// ErasedUsers implements storage.Database.
func (d *Database) ErasedUsers(ctx context.Context, userIDs []string) (map[string]struct{}, error) {
	if len(userIDs) == 0 {
		return map[string]struct{}{}, nil
	}
	return d.ErasedUsersTable.SelectErasedUsers(ctx, nil, userIDs)
}
