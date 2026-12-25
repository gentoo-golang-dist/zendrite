// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package routing_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"codefloe.com/pat-s/gomatrixserverlib/fclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/federationapi/routing"
	rsapi "codefloe.com/pat-s/zendrite/roomserver/api"
	"codefloe.com/pat-s/zendrite/setup/config"
)

// missingEventsRoomserver records the limit GetMissingEvents asks for.
type missingEventsRoomserver struct {
	rsapi.FederationRoomserverAPI
	limit int
}

func (r *missingEventsRoomserver) QueryServerJoinedToRoom(_ context.Context, _ *rsapi.QueryServerJoinedToRoomRequest, res *rsapi.QueryServerJoinedToRoomResponse) error {
	res.RoomExists = true
	res.IsInRoom = true
	return nil
}

func (r *missingEventsRoomserver) QueryMissingEvents(_ context.Context, req *rsapi.QueryMissingEventsRequest, _ *rsapi.QueryMissingEventsResponse) error {
	r.limit = req.Limit
	return nil
}

func TestGetMissingEventsLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		content map[string]any
		want    int
	}{
		"absent":           {map[string]any{}, 10},
		"within the limit": {map[string]any{"limit": 50}, 50},
		"above the limit":  {map[string]any{"limit": 101}, 100},
		"largest integer":  {map[string]any{"limit": math.MaxInt}, 100},
		"zero":             {map[string]any{"limit": 0}, 0},
		"negative":         {map[string]any{"limit": -1}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			req := fclient.NewFederationRequest(http.MethodPost, "remote.test", "test", "/_matrix/federation/v1/get_missing_events/!room:test")
			require.NoError(t, req.SetContent(tc.content))
			httpReq, err := req.HTTPRequest()
			require.NoError(t, err)

			rsAPI := &missingEventsRoomserver{limit: math.MinInt}
			res := routing.GetMissingEvents(httpReq, &req, rsAPI, "!room:test", &config.Retention{})
			body, err := json.Marshal(res.JSON)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.Code, string(body))
			assert.Equal(t, tc.want, rsAPI.limit)
		})
	}
}
