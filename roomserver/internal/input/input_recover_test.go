// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package input

import (
	"context"
	"testing"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/nats-io/nats.go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	fedapi "codefloe.com/pat-s/zendrite/federationapi/api"
	"codefloe.com/pat-s/zendrite/roomserver/api"
	"codefloe.com/pat-s/zendrite/setup/process"
	"codefloe.com/pat-s/zendrite/test"
)

// A panic while an event is processed fails that event alone. The worker must
// return an error, so that the message is acknowledged rather than delivered
// again, must not retry it, and must release the room for the next event.
func TestProcessInputRecoversFromPanic(t *testing.T) {
	shortInputRetries(t, time.Minute)
	alice := test.NewUser(t)
	room := test.NewRoom(t, alice)
	p := process.NewProcessContextWithParent(t.Context())
	t.Cleanup(p.ShutdownZendrite)
	// The roomserver has no database, so processing any event panics.
	w := &worker{r: &Inputer{ProcessContext: p}, roomID: room.ID}

	for name, header := range map[string]nats.Header{
		"asynchronous": {},
		"synchronous":  {"sync": []string{"reply"}},
	} {
		t.Run(name, func(t *testing.T) {
			input := &api.InputRoomEvent{Kind: api.KindNew, Event: room.Events()[0]}
			require.NotPanics(t, func() {
				require.ErrorIs(t, w.processInput(&nats.Msg{Header: header}, input), errInputPanicked)
			})
			unlocked := make(chan struct{})
			go func() {
				lockRoomInput(room.ID)()
				close(unlocked)
			}()
			select {
			case <-unlocked:
			case <-time.After(5 * time.Second):
				t.Fatal("the room is still locked")
			}
		})
	}
}

type panickingFederation struct {
	fedapi.RoomserverFederationAPI
}

func (panickingFederation) GetEvent(context.Context, spec.ServerName, spec.ServerName, string) (gomatrixserverlib.Transaction, error) {
	panic("malformed event")
}

// Missing events are fetched on goroutines of their own, which the recovery of
// the room's worker does not cover.
func TestLookupEventRecoversFromPanic(t *testing.T) {
	req := &missingStateReq{
		log:              logrus.NewEntry(logrus.StandardLogger()),
		federation:       panickingFederation{},
		servers:          []spec.ServerName{"remote.test"},
		haveEvents:       map[string]gomatrixserverlib.PDU{},
		unfindableEvents: map[string]bool{},
	}
	require.NotPanics(t, func() {
		event, err := req.lookupEvent(t.Context(), gomatrixserverlib.RoomVersionV10, "!room:test", "$event", false)
		require.ErrorIs(t, err, errInputPanicked)
		require.Nil(t, event)
	})
}
