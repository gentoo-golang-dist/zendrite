package storage_test

import (
	"testing"

	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/syncapi/storage"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	"codefloe.com/pat-s/zendrite/test"
)

// The bump stamp is the latest bump event per room; later non-bump events and
// unknown rooms must not show up.
func TestMaxStreamPositionsForRoomsUsesLatestBumpEvent(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		alice := test.NewUser(t)
		chatty := test.NewRoom(t, alice)
		quiet := test.NewRoom(t, alice)
		db, close := MustCreateDatabase(t, dbType)
		defer close()

		quietPositions := MustWriteEvents(t, db, quiet.Events())
		MustWriteEvents(t, db, chatty.Events())
		msg := chatty.CreateAndInsert(t, alice, "m.room.message", map[string]any{"body": "hi"})
		topic := chatty.CreateAndInsert(t, alice, "m.room.topic", map[string]any{"topic": "later"}, test.WithStateKey(""))
		positions := MustWriteEvents(t, db, []*rstypes.HeaderedEvent{msg, topic})

		want := map[string]types.StreamPosition{
			chatty.ID: positions[0],
			quiet.ID:  quietPositions[0],
		}
		WithSnapshot(t, db, func(snapshot storage.DatabaseTransaction) {
			got, err := snapshot.MaxStreamPositionsForRooms(ctx, []string{chatty.ID, quiet.ID, "!unknown:test"})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for roomID, pos := range want {
				if got[roomID] != pos {
					t.Errorf("%s: got %d, want %d", roomID, got[roomID], pos)
				}
			}
		})
	})
}
