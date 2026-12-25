// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package roomserver_test

import (
	"context"
	"testing"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/internal/caching"
	"codefloe.com/pat-s/zendrite/internal/sqlutil"
	"codefloe.com/pat-s/zendrite/roomserver/storage"
	"codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/test"
	"codefloe.com/pat-s/zendrite/test/testrig"
)

// The version of a room this server knows never changes. A caller that names
// another version, as a request of another server may, must be refused, and
// its version must not reach the cache, where it would conflict with the
// stored one. This holds whether or not the room is cached.
func TestMismatchingRoomVersionIsRejected(t *testing.T) {
	alice := test.NewUser(t)
	ctx := context.Background()

	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		cfg, processCtx, closeRig := testrig.CreateConfig(t, dbType)
		defer closeRig()
		cm := sqlutil.NewConnectionManager(processCtx, cfg.Global.DatabaseOptions)
		// Each call returns the same database with an empty cache, as after
		// a restart.
		open := func() (storage.Database, *caching.Caches) { //nolint:contextcheck
			caches := caching.NewRistrettoCache(8*1024*1024, time.Hour, caching.DisableMetrics)
			db, err := storage.Open(processCtx.Context(), cm, &cfg.RoomServer.Database, caches)
			require.NoError(t, err)
			return db, caches
		}

		room := test.NewRoom(t, alice, test.RoomVersion(gomatrixserverlib.RoomVersionV10))
		roomID, err := spec.NewRoomID(room.ID)
		require.NoError(t, err)
		db, _ := open()
		created, err := db.GetOrCreateRoomInfo(ctx, room.Events()[0].PDU)
		require.NoError(t, err)

		// A create event that claims another version for the same room.
		conflicting := test.NewRoom(t, alice, test.RoomVersion(gomatrixserverlib.RoomVersionV11))
		conflictingCreate := &roomIDEvent{PDU: conflicting.Events()[0].PDU, roomID: *roomID}

		for name, assign := range map[string]func(storage.Database, gomatrixserverlib.RoomVersion) error{
			"AssignRoomNID": func(db storage.Database, version gomatrixserverlib.RoomVersion) error {
				nid, aerr := db.AssignRoomNID(ctx, *roomID, version)
				if aerr == nil {
					require.Equal(t, created.RoomNID, nid)
				}
				return aerr
			},
			"MembershipUpdater": func(db storage.Database, version gomatrixserverlib.RoomVersion) error {
				updater, uerr := db.MembershipUpdater(ctx, room.ID, alice.ID, true, version)
				if uerr == nil {
					require.NoError(t, updater.Rollback())
				}
				return uerr
			},
			"GetOrCreateRoomInfo": func(db storage.Database, version gomatrixserverlib.RoomVersion) error {
				create := room.Events()[0].PDU
				if version != room.Version {
					create = conflictingCreate
				}
				_, gerr := db.GetOrCreateRoomInfo(ctx, create)
				return gerr
			},
		} {
			t.Run(name, func(t *testing.T) {
				for _, cached := range []bool{false, true} {
					db, caches := open()
					if cached {
						_, err := db.RoomInfo(ctx, room.ID)
						require.NoError(t, err)
						// The cache stores its entries asynchronously.
						require.Eventually(t, func() bool {
							_, nidOK := caches.GetRoomServerRoomNID(room.ID)
							_, versionOK := caches.GetRoomVersion(room.ID)
							return nidOK && versionOK
						}, 5*time.Second, time.Millisecond)
					}

					assert.ErrorIs(t, assign(db, gomatrixserverlib.RoomVersionV11), types.ErrRoomVersionMismatch, "cached: %v", cached)
					// Let a wrongly stored version reach the cache.
					time.Sleep(50 * time.Millisecond)
					if version, ok := caches.GetRoomVersion(room.ID); ok {
						assert.Equal(t, room.Version, version)
					}
					require.NotPanics(t, func() {
						info, err := db.RoomInfo(ctx, room.ID)
						require.NoError(t, err)
						require.Equal(t, room.Version, info.RoomVersion)
					}, "cached: %v", cached)
					require.NoError(t, assign(db, room.Version), "cached: %v", cached)
				}
			})
		}
	})
}

// roomIDEvent is an event moved to another room.
type roomIDEvent struct {
	gomatrixserverlib.PDU
	roomID spec.RoomID
}

func (e *roomIDEvent) RoomID() spec.RoomID { return e.roomID }
