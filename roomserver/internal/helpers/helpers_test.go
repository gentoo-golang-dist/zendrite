package helpers

import (
	"context"
	"math"
	"testing"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/internal/caching"
	"codefloe.com/pat-s/zendrite/internal/sqlutil"
	"codefloe.com/pat-s/zendrite/roomserver/storage"
	"codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
	"codefloe.com/pat-s/zendrite/test"
)

func mustCreateDatabase(t *testing.T, dbType test.DBType) (storage.Database, func()) {
	conStr, close := test.PrepareDBConnectionString(t, dbType)
	caches := caching.NewRistrettoCache(8*1024*1024, time.Hour, caching.DisableMetrics)
	cm := sqlutil.NewConnectionManager(nil, config.DatabaseOptions{})
	t.Cleanup(cm.Close)
	db, err := storage.Open(context.Background(), cm, &config.DatabaseOptions{ConnectionString: config.DataSource(conStr)}, caches)
	if err != nil {
		t.Fatalf("failed to create Database: %v", err)
	}
	return db, close
}

func TestIsInvitePendingWithoutNID(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		// Create users and room inside each parallel subtest to avoid
		// data races on shared event objects (eventV2.EventID() lazily
		// caches the ID, which races when called concurrently).
		alice := test.NewUser(t)
		bob := test.NewUser(t)
		room := test.NewRoom(t, alice, test.RoomPreset(test.PresetPublicChat))

		db, close := mustCreateDatabase(t, dbType)
		defer close()

		// store all events
		var authNIDs []types.EventNID
		for _, x := range room.Events() {
			roomInfo, err := db.GetOrCreateRoomInfo(context.Background(), x.PDU)
			assert.NoError(t, err)
			assert.NotNil(t, roomInfo)

			eventTypeNID, err := db.GetOrCreateEventTypeNID(context.Background(), x.Type())
			assert.NoError(t, err)
			assert.Greater(t, eventTypeNID, types.EventTypeNID(0))

			eventStateKeyNID, err := db.GetOrCreateEventStateKeyNID(context.Background(), x.StateKey())
			assert.NoError(t, err)

			evNID, _, err := db.StoreEvent(context.Background(), x.PDU, roomInfo, eventTypeNID, eventStateKeyNID, authNIDs, false, false)
			assert.NoError(t, err)
			authNIDs = append(authNIDs, evNID)
		}

		// Alice should have no pending invites and should have a NID
		pendingInvite, _, _, _, err := IsInvitePending(context.Background(), db, room.ID, spec.SenderID(alice.ID))
		assert.NoError(t, err, "failed to get pending invites")
		assert.False(t, pendingInvite, "unexpected pending invite")

		// Bob should have no pending invites and receive a new NID
		pendingInvite, _, _, _, err = IsInvitePending(context.Background(), db, room.ID, spec.SenderID(bob.ID))
		assert.NoError(t, err, "failed to get pending invites")
		assert.False(t, pendingInvite, "unexpected pending invite")
	})
}

// ScanEventTree takes its limit from requests of other servers, so no limit
// may panic or reserve memory for events that do not exist.
func TestScanEventTreeLimit(t *testing.T) {
	ctx := context.Background()
	db, close := mustCreateDatabase(t, test.DBTypeSQLite)
	defer close()
	for _, limit := range []int{math.MinInt, -1, 0, 1, math.MaxInt} {
		require.NotPanics(t, func() {
			nids, _, err := ScanEventTree(ctx, db, &types.RoomInfo{}, nil, map[string]bool{}, limit, "remote.test", nil)
			assert.NoError(t, err)
			assert.Empty(t, nids)
		}, "limit %d", limit)
	}
}

// A negative limit returns no events, like a limit of zero.
func TestScanEventTreeNegativeLimitReturnsNothing(t *testing.T) {
	ctx := context.Background()
	alice := test.NewUser(t)
	room := test.NewRoom(t, alice, test.RoomPreset(test.PresetPublicChat))
	db, close := mustCreateDatabase(t, test.DBTypeSQLite)
	defer close()

	create := room.Events()[0]
	info, err := db.GetOrCreateRoomInfo(ctx, create.PDU)
	require.NoError(t, err)
	typeNID, err := db.GetOrCreateEventTypeNID(ctx, create.Type())
	require.NoError(t, err)
	stateKeyNID, err := db.GetOrCreateEventStateKeyNID(ctx, create.StateKey())
	require.NoError(t, err)
	_, _, err = db.StoreEvent(ctx, create.PDU, info, typeNID, stateKeyNID, nil, false, false)
	require.NoError(t, err)

	for limit, want := range map[int]int{-1: 0, 0: 0, 1: 1, 200: 1} {
		require.NotPanics(t, func() {
			nids, _, err := ScanEventTree(ctx, db, info, []string{create.EventID()}, map[string]bool{}, limit, "remote.test", nil)
			assert.NoError(t, err)
			assert.Len(t, nids, want, "limit %d", limit)
		}, "limit %d", limit)
	}
}
