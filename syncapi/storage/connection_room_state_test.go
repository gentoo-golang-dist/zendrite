// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package storage_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/syncapi/types"
	"codefloe.com/pat-s/zendrite/test"
)

// UpdateConnectionRoomState writes the per-room rows of a sliding sync
// response in one transaction, storing each required_state once, and writes
// nothing for a request that was canceled.
func TestUpdateConnectionRoomState(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		ctx := context.Background()
		db, closeDB := MustCreateDatabase(t, dbType)
		defer closeDB()

		connectionKey, err := db.GetOrCreateConnection(ctx, "@alice:test", "device", "conn")
		require.NoError(t, err)
		position, err := db.CreateConnectionPosition(ctx, connectionKey)
		require.NoError(t, err)
		existingID, err := db.GetOrCreateRequiredStateID(ctx, connectionKey, `["existing"]`)
		require.NoError(t, err)

		update := types.SlidingSyncRoomStateUpdate{
			Streams: []types.SlidingSyncStreamUpdate{
				{RoomID: "!a:test", Stream: "events", RoomStatus: "live", LastToken: "s1"},
				{RoomID: "!a:test", Stream: "account_data", RoomStatus: "live", LastToken: "s2"},
				{RoomID: "!b:test", Stream: "events", RoomStatus: "live", LastToken: "s3"},
				// A later row for the same room and stream wins.
				{RoomID: "!b:test", Stream: "events", RoomStatus: "previously", LastToken: "s4"},
			},
			RoomConfigs: []types.SlidingSyncRoomConfigUpdate{
				{RoomID: "!a:test", TimelineLimit: 1, RequiredState: "[]"},
				{RoomID: "!b:test", TimelineLimit: 2, RequiredState: "[]"},
				{RoomID: "!c:test", TimelineLimit: 3, RequiredState: `["existing"]`},
				{RoomID: "!d:test", TimelineLimit: 4, RequiredStateID: existingID},
			},
		}

		canceled, cancel := context.WithCancelCause(ctx)
		cancel(nil)
		require.Error(t, db.UpdateConnectionRoomState(canceled, connectionKey, position, update))
		streams, err := db.GetConnectionStreamsByPosition(ctx, position)
		require.NoError(t, err)
		require.Empty(t, streams, "a canceled request writes nothing")

		require.NoError(t, db.UpdateConnectionRoomState(ctx, connectionKey, position, update))

		streams, err = db.GetConnectionStreamsByPosition(ctx, position)
		require.NoError(t, err)
		require.Len(t, streams, 2)
		assert.Equal(t, "s1", streams["!a:test"]["events"].LastToken)
		assert.Equal(t, "s2", streams["!a:test"]["account_data"].LastToken)
		assert.Equal(t, "previously", streams["!b:test"]["events"].RoomStatus)
		assert.Equal(t, "s4", streams["!b:test"]["events"].LastToken)

		configs, err := db.GetRoomConfigsByPosition(ctx, position)
		require.NoError(t, err)
		require.Len(t, configs, 4)
		emptyID, err := db.GetOrCreateRequiredStateID(ctx, connectionKey, "[]")
		require.NoError(t, err)
		assert.Equal(t, emptyID, configs["!a:test"].RequiredStateID)
		assert.Equal(t, emptyID, configs["!b:test"].RequiredStateID, "a required_state is stored once")
		assert.Equal(t, existingID, configs["!c:test"].RequiredStateID, "a stored required_state is reused")
		assert.Equal(t, existingID, configs["!d:test"].RequiredStateID)
		assert.Equal(t, 3, configs["!c:test"].TimelineLimit)
	})
}
