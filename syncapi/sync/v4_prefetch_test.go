// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package sync

import (
	"cmp"
	"encoding/json"
	"slices"
	"testing"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/internal/sqlutil"
	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
	"codefloe.com/pat-s/zendrite/syncapi/storage"
	"codefloe.com/pat-s/zendrite/syncapi/synctypes"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	"codefloe.com/pat-s/zendrite/test"
	"codefloe.com/pat-s/zendrite/test/testrig"
)

// The rooms of a sliding sync response are built from lookups made once for
// all of them. Each room must come out exactly as it does when it makes its
// own lookups.
func TestPrefetchedRoomDataMatchesPerRoomLookups(t *testing.T) {
	test.WithAllDatabases(t, testPrefetchedRoomDataMatchesPerRoomLookups)
}

func testPrefetchedRoomDataMatchesPerRoomLookups(t *testing.T, dbType test.DBType) {
	cfg, processCtx, closeDB := testrig.CreateConfig(t, dbType)
	defer closeDB()
	cm := sqlutil.NewConnectionManager(processCtx, cfg.Global.DatabaseOptions)
	db, err := storage.NewSyncServerDatasource(processCtx.Context(), cm, &cfg.SyncAPI.Database)
	require.NoError(t, err)
	ctx := t.Context()

	alice, bob, carol := test.NewUser(t), test.NewUser(t), test.NewUser(t)
	var pos types.StreamPosition
	write := func(events ...*rstypes.HeaderedEvent) {
		for _, ev := range events {
			var state []*rstypes.HeaderedEvent
			var stateIDs []string
			if ev.StateKey() != nil {
				state, stateIDs = []*rstypes.HeaderedEvent{ev}, []string{ev.EventID()}
			}
			pos, err = db.WriteEvent(ctx, ev, state, stateIDs, nil, nil, false, gomatrixserverlib.HistoryVisibilityShared)
			require.NoError(t, err)
		}
	}
	join := func(r *test.Room, u *test.User) {
		r.CreateAndInsert(t, u, spec.MRoomMember, map[string]any{"membership": spec.Join, "displayname": "name of " + u.ID}, test.WithStateKey(u.ID))
	}
	message := func(r *test.Room, u *test.User) {
		r.CreateAndInsert(t, u, "m.room.message", map[string]any{"body": "hi", "msgtype": "m.text"})
	}

	// A named room with a topic and an avatar.
	named := test.NewRoom(t, alice)
	named.CreateAndInsert(t, alice, "m.room.name", map[string]any{"name": "named"}, test.WithStateKey(""))
	named.CreateAndInsert(t, alice, "m.room.topic", map[string]any{"topic": "topic"}, test.WithStateKey(""))
	named.CreateAndInsert(t, alice, "m.room.avatar", map[string]any{"url": "mxc://x/y"}, test.WithStateKey(""))
	join(named, bob)
	message(named, bob)
	write(named.Events()...)
	// An unnamed room, whose heroes name it.
	unnamed := test.NewRoom(t, alice)
	join(unnamed, bob)
	join(unnamed, carol)
	message(unnamed, carol)
	write(unnamed.Events()...)
	// A room everyone else left, whose heroes are former members.
	deserted := test.NewRoom(t, alice)
	join(deserted, bob)
	deserted.CreateAndInsert(t, bob, spec.MRoomMember, map[string]any{"membership": spec.Leave}, test.WithStateKey(bob.ID))
	write(deserted.Events()...)
	// A room alice left and joined again after it was last sent.
	rejoined := test.NewRoom(t, bob)
	join(rejoined, alice)
	message(rejoined, bob)
	write(rejoined.Events()...)
	sentAt := pos
	write(rejoined.CreateAndInsert(t, alice, spec.MRoomMember, map[string]any{"membership": spec.Leave}, test.WithStateKey(alice.ID)))
	join(rejoined, alice)
	write(rejoined.Events()[len(rejoined.Events())-1])
	// A room alice is invited to.
	invited := test.NewRoom(t, bob)
	invited.CreateAndInsert(t, bob, spec.MRoomMember, map[string]any{"membership": spec.Invite}, test.WithStateKey(alice.ID))
	write(invited.Events()...)
	// A room alice has never been in.
	stranger := test.NewRoom(t, bob)
	message(stranger, bob)
	write(stranger.Events()...)

	direct, err := json.Marshal(map[string][]string{bob.ID: {unnamed.ID}})
	require.NoError(t, err)
	rp := &RequestPool{
		db:      db,
		cfg:     &config.SyncAPI{Matrix: &cfg.Global},
		rsAPI:   &mockRoomserverAPI{},
		userAPI: &mockUserAPI{globalAccountData: map[string]json.RawMessage{"m.direct": direct}},
	}

	targeted := types.RoomSubscriptionConfig{TimelineLimit: 1, RequiredState: types.RequiredStateConfig{Include: [][]string{
		{"m.room.name", ""},
		{"m.room.topic", ""},
		{"m.room.create", ""},
		{"m.room.power_levels", ""},
		{spec.MRoomMember, "$ME"},
		{spec.MRoomMember, "$LAZY"},
		{spec.MRoomMember, carol.ID},
	}}}
	allMembers := types.RoomSubscriptionConfig{TimelineLimit: 3, RequiredState: types.RequiredStateConfig{Include: [][]string{
		{"m.room.join_rules", ""}, {spec.MRoomMember, "*"},
	}}}
	wildcard := types.RoomSubscriptionConfig{TimelineLimit: 2, RequiredState: types.RequiredStateConfig{Include: [][]string{{"*", "*"}}}}
	rooms := map[string]types.RoomSubscriptionConfig{
		named.ID:    targeted,
		unnamed.ID:  allMembers,
		deserted.ID: targeted,
		rejoined.ID: targeted,
		invited.ID:  wildcard,
		stranger.ID: targeted,
	}
	currentPos := types.StreamingToken{PDUPosition: pos}
	sentToken := types.StreamingToken{PDUPosition: sentAt}

	for _, tc := range []struct {
		name      string
		connState *V4ConnectionState
		since     *types.StreamingToken
	}{
		{name: "initial", connState: &V4ConnectionState{}},
		{name: "incremental", since: &sentToken, connState: &V4ConnectionState{
			PreviousStreamStates: map[string]map[string]*types.SlidingSyncStreamState{
				named.ID:    {"events": {RoomStatus: types.HaveSentRoomLive.String(), LastToken: sentToken.String()}},
				unnamed.ID:  {"events": {RoomStatus: types.HaveSentRoomPreviously.String(), LastToken: sentToken.String()}},
				rejoined.ID: {"events": {RoomStatus: types.HaveSentRoomLive.String(), LastToken: sentToken.String()}},
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := db.NewDatabaseSnapshot(ctx)
			require.NoError(t, err)
			defer func() { _ = snapshot.Rollback() }()
			prefetched := rp.prefetchRoomData(ctx, snapshot, rooms, tc.connState, alice.ID, currentPos, tc.since == nil)
			require.IsType(t, &roomDataSnapshot{}, prefetched)

			built := map[string]*types.SlidingRoomData{}
			states := map[string]types.RoomStreamState{}
			for roomID, roomConfig := range rooms {
				build := func(snapshot storage.DatabaseTransaction) (types.RoomStreamState, *types.SlidingRoomData) {
					roomState := determineRoomStreamState(ctx, snapshot, tc.connState, roomID, alice.ID)
					roomData, buildErr := rp.BuildRoomData(ctx, snapshot, roomID, alice.ID, roomConfig.TimelineLimit, roomState, currentPos, tc.since, &roomConfig.RequiredState, false)
					require.NoError(t, buildErr)
					// Neither lookup orders state events.
					for _, events := range [][]synctypes.ClientEvent{roomData.RequiredState, roomData.InviteState, roomData.StrippedState} {
						slices.SortFunc(events, func(a, b synctypes.ClientEvent) int {
							return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(*a.StateKey, *b.StateKey))
						})
					}
					return roomState, roomData
				}
				wantState, want := build(snapshot)
				gotState, got := build(prefetched)
				assert.Equal(t, wantState, gotState, roomID)
				assert.Equal(t, want, got, roomID)
				built[roomID] = got
				states[roomID] = gotState
			}

			// The rooms cover what the lookups serve.
			assert.Equal(t, "named", built[named.ID].Name)
			assert.Equal(t, 2, built[named.ID].JoinedCount)
			assert.Len(t, built[unnamed.ID].Heroes, 2)
			assert.True(t, built[unnamed.ID].IsDM)
			require.Len(t, built[deserted.ID].Heroes, 1)
			assert.Equal(t, bob.ID, built[deserted.ID].Heroes[0].UserID)
			assert.NotEmpty(t, built[invited.ID].InviteState)
			if tc.since == nil {
				assert.NotEmpty(t, built[named.ID].RequiredState)
			} else {
				assert.Equal(t, types.HaveSentRoomLive, states[named.ID].Status)
			}
		})
	}
}
