// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package streams

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/roomserver/api"
	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/syncapi/storage"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	"codefloe.com/pat-s/zendrite/test"
)

// gapSnapshot reports the given events as backward extremities of the room.
type gapSnapshot struct {
	storage.DatabaseTransaction
	extremities map[string][]string
	stored      []*rstypes.HeaderedEvent
}

func (s gapSnapshot) BackwardExtremitiesForRoom(context.Context, string) (map[string][]string, error) {
	return s.extremities, nil
}

func (s gapSnapshot) Events(_ context.Context, eventIDs []string) ([]*rstypes.HeaderedEvent, error) {
	return selectEvents(s.stored, eventIDs), nil
}

// gapRoomserver stores the given events, some of them as rejected.
type gapRoomserver struct {
	api.SyncRoomserverAPI
	accepted, rejected []*rstypes.HeaderedEvent
}

func (r gapRoomserver) QueryEventsByID(_ context.Context, req *api.QueryEventsByIDRequest, res *api.QueryEventsByIDResponse) error {
	res.Events = selectEvents(r.accepted, req.EventIDs)
	if !req.ExcludeRejected {
		res.Events = append(res.Events, selectEvents(r.rejected, req.EventIDs)...)
	}
	return nil
}

func selectEvents(events []*rstypes.HeaderedEvent, eventIDs []string) []*rstypes.HeaderedEvent {
	var selected []*rstypes.HeaderedEvent
	for _, ev := range events {
		if slices.Contains(eventIDs, ev.EventID()) {
			selected = append(selected, ev)
		}
	}
	return selected
}

func TestAfterGap(t *testing.T) {
	before := eventAtDepth(t, "before", 1)
	gap := eventAtDepth(t, "gap", 10)
	after := eventAtDepth(t, "after", 11)
	recent := types.RecentEvents{Events: []types.StreamEvent{before, gap, after}}
	ids := func(recent types.RecentEvents) []string {
		var ids []string
		for _, ev := range recent.Events {
			ids = append(ids, ev.EventID())
		}
		return ids
	}

	t.Run("no gap", func(t *testing.T) {
		got, err := afterGap(t.Context(), gapSnapshot{}, gapRoomserver{}, "!a:test", recent)
		require.NoError(t, err)
		require.Equal(t, []string{"$before", "$gap", "$after"}, ids(got))
		require.False(t, got.Limited)
	})

	t.Run("the timeline starts at the gap", func(t *testing.T) {
		snapshot := gapSnapshot{extremities: map[string][]string{"$gap": {"$missing"}}}
		got, err := afterGap(t.Context(), snapshot, gapRoomserver{}, "!a:test", recent)
		require.NoError(t, err)
		require.Equal(t, []string{"$gap", "$after"}, ids(got))
		require.True(t, got.Limited)
	})

	// The events before the gap came in an earlier sync. The gap is still
	// between them and the timeline.
	t.Run("a gap at the start", func(t *testing.T) {
		snapshot := gapSnapshot{extremities: map[string][]string{"$before": {"$missing"}}}
		got, err := afterGap(t.Context(), snapshot, gapRoomserver{}, "!a:test", recent)
		require.NoError(t, err)
		require.Equal(t, []string{"$before", "$gap", "$after"}, ids(got))
		require.True(t, got.Limited)
	})

	t.Run("an extremity outside the timeline", func(t *testing.T) {
		snapshot := gapSnapshot{extremities: map[string][]string{"$older": {"$missing"}}}
		got, err := afterGap(t.Context(), snapshot, gapRoomserver{}, "!a:test", recent)
		require.NoError(t, err)
		require.Equal(t, []string{"$before", "$gap", "$after"}, ids(got))
		require.False(t, got.Limited)
	})
}

// The sync API never receives rejected events. An event that follows one is
// only behind a gap if the events before the rejected one are missing too.
func TestAfterGapOfRejectedEvent(t *testing.T) {
	alice := test.NewUser(t)
	room := test.NewRoom(t, alice)
	var evs []*rstypes.HeaderedEvent
	for range 4 {
		evs = append(evs, room.CreateAndInsert(t, alice, "m.room.message", map[string]any{"body": "hi"}))
	}
	kick, first, second, message := evs[0], evs[1], evs[2], evs[3]
	recent := types.RecentEvents{Events: []types.StreamEvent{{HeaderedEvent: kick}, {HeaderedEvent: message}}}

	for name, tc := range map[string]struct {
		stored             []*rstypes.HeaderedEvent
		accepted, rejected []*rstypes.HeaderedEvent
		wantGap            bool
	}{
		"rejected events with known history": {
			stored: []*rstypes.HeaderedEvent{kick}, rejected: []*rstypes.HeaderedEvent{first, second},
		},
		"rejected events after missing history": {
			rejected: []*rstypes.HeaderedEvent{first, second}, wantGap: true,
		},
		"a missing event before a rejected one": {
			stored: []*rstypes.HeaderedEvent{kick}, rejected: []*rstypes.HeaderedEvent{second}, wantGap: true,
		},
		"an event only the roomserver has": {
			stored: []*rstypes.HeaderedEvent{kick}, accepted: []*rstypes.HeaderedEvent{first, second}, wantGap: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := gapSnapshot{
				extremities: map[string][]string{message.EventID(): {second.EventID()}},
				stored:      tc.stored,
			}
			rsAPI := gapRoomserver{accepted: tc.accepted, rejected: tc.rejected}
			got, err := afterGap(t.Context(), snapshot, rsAPI, room.ID, recent)
			require.NoError(t, err)
			require.Equal(t, tc.wantGap, got.Limited)
			if tc.wantGap {
				require.Len(t, got.Events, 1)
			} else {
				require.Len(t, got.Events, 2)
			}
		})
	}
}
