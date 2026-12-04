// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package sync

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"

	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/sirupsen/logrus"

	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/syncapi/storage"
	"codefloe.com/pat-s/zendrite/syncapi/synctypes"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	userapi "codefloe.com/pat-s/zendrite/userapi/api"
)

// roomDataSnapshot is the snapshot a sliding sync response builds its rooms
// from, with the lookups BuildRoomData and determineRoomStreamState make for
// every room answered from queries made once for all of them.
//
// Built room by room, a response with twenty rooms made some fifteen queries
// per room, each a round trip to a database that may be milliseconds away.
// Every answer here is what the per-room query returns on the same snapshot;
// a lookup it does not hold, for a room, slot or position it did not fetch,
// goes to the snapshot as before.
type roomDataSnapshot struct {
	storage.DatabaseTransaction

	userID  string
	roomIDs []string
	rooms   map[string]bool

	// state holds current state slots; a nil event is a slot known to be empty.
	state map[types.RoomStateKey]*rstypes.HeaderedEvent
	// stateByTypes holds current state by room, for the type filters keyed
	// by stateFilterKey.
	stateByTypes map[string]map[string][]*rstypes.HeaderedEvent
	// memberCounts holds MembershipCount at memberCountsPos, for join and invite.
	memberCounts    map[string]map[string]int
	memberCountsPos types.StreamPosition
	summaries       map[string]*types.Summary
	// memberships holds the user's membership at the given positions; a
	// known position without an entry means no membership.
	memberships map[membershipAt]types.MembershipAt
	known       map[membershipAt]bool
	bumpStamps  map[string]types.StreamPosition
	// directRooms holds the rooms m.direct names, nil if it was not fetched.
	directRooms map[string]bool

	invites map[inviteQuery]inviteResult
	ignores *types.IgnoredUsers
}

type membershipAt struct {
	roomID string
	pos    int64
}

type inviteQuery struct {
	userID string
	r      types.Range
}

type inviteResult struct {
	invites, retired map[string]*rstypes.HeaderedEvent
	maxID            types.StreamPosition
	err              error
}

// prefetchedMembershipCounts are the memberships populateMemberCounts counts.
var prefetchedMembershipCounts = []string{spec.Join, spec.Invite}

// prefetchRoomData makes, for every room the response carries, the lookups
// building the room makes, and returns the snapshot to build the rooms from.
// A lookup that fails is left to the rooms, which make it one by one as they
// did before, so a failure here costs time but changes nothing.
func (rp *RequestPool) prefetchRoomData(
	ctx context.Context,
	snapshot storage.DatabaseTransaction,
	roomsToPopulate map[string]types.RoomSubscriptionConfig,
	connState *V4ConnectionState,
	userID string,
	currentPos types.StreamingToken,
	initialSync bool,
) storage.DatabaseTransaction {
	if len(roomsToPopulate) == 0 {
		return snapshot
	}
	roomIDs := make([]string, 0, len(roomsToPopulate))
	for roomID := range roomsToPopulate {
		roomIDs = append(roomIDs, roomID)
	}
	p := prefetchStreamStateMemberships(ctx, snapshot, roomIDs, connState, userID)
	roomIDs = p.roomIDs
	failed := p.failed(ctx)

	// getHeroes and populateMemberCounts.
	if summaries, err := p.GetRoomSummaries(ctx, roomIDs, userID); err != nil {
		failed("summaries", err)
	} else {
		p.summaries = summaries
	}
	countPos := max(currentPos.PDUPosition, currentPos.InvitePosition)
	if counts, err := p.MembershipCounts(ctx, roomIDs, prefetchedMembershipCounts, countPos); err != nil {
		failed("member counts", err)
	} else {
		p.memberCounts, p.memberCountsPos = counts, countPos
	}
	// calculateBumpStamp, for timelines without a bump event.
	if bumpStamps, err := p.DatabaseTransaction.MaxStreamPositionsForRooms(ctx, roomIDs); err != nil {
		failed("bump stamps", err)
	} else {
		p.bumpStamps = bumpStamps
	}

	// The state slots: name, avatar and topic, the heroes' member events and
	// the members required_state names. Required state of other types is
	// fetched by type for the rooms whose current state is fetched, those
	// sent for the first time and those whose timeline can name lazy members.
	var slots []types.RoomStateKey
	typeQueries := map[string][]string{}
	typeQueryRooms := map[string][]string{}
	for _, roomID := range roomIDs {
		for _, evType := range []string{"m.room.name", "m.room.avatar", "m.room.topic"} {
			slots = append(slots, types.RoomStateKey{RoomID: roomID, EventType: evType})
		}
		if summary := p.summaries[roomID]; summary != nil {
			for _, hero := range summary.Heroes {
				slots = append(slots, types.RoomStateKey{RoomID: roomID, EventType: spec.MRoomMember, StateKey: hero})
			}
		}
		config := roomsToPopulate[roomID].RequiredState
		if len(config.Include) == 0 || !rp.canUseTargetedStateQueries(&config) {
			continue
		}
		nonMemberTypes, needAllMembers, memberKeys := targetedStateQueries(&config, userID, nil)
		for stateKey := range memberKeys {
			slots = append(slots, types.RoomStateKey{RoomID: roomID, EventType: spec.MRoomMember, StateKey: stateKey})
		}
		initial := initialSync || previousEventsToken(connState, roomID) == nil
		if !initial && !requestsLazyMembers(&config) {
			continue
		}
		if len(nonMemberTypes) > 0 {
			key := stateFilterKey(nonMemberTypes)
			typeQueries[key] = nonMemberTypes
			typeQueryRooms[key] = append(typeQueryRooms[key], roomID)
		}
		if needAllMembers && initial {
			memberType := []string{spec.MRoomMember}
			key := stateFilterKey(memberType)
			typeQueries[key] = memberType
			typeQueryRooms[key] = append(typeQueryRooms[key], roomID)
		}
	}
	slots = sortedUniqueSlots(slots)
	if events, err := p.GetStateEventsForRooms(ctx, slots); err != nil {
		failed("state", err)
	} else {
		for _, slot := range slots {
			p.state[slot] = events[slot]
		}
	}
	for key, eventTypes := range typeQueries {
		filter := synctypes.StateFilter{Types: &eventTypes}
		byRoom, err := p.GetCurrentStateForRooms(ctx, typeQueryRooms[key], &filter)
		if err != nil {
			failed("required state", err)
			continue
		}
		p.stateByTypes[key] = make(map[string][]*rstypes.HeaderedEvent, len(typeQueryRooms[key]))
		for _, roomID := range typeQueryRooms[key] {
			p.stateByTypes[key][roomID] = byRoom[roomID]
		}
	}

	// isDirectMessage.
	p.directRooms = rp.directRooms(ctx, userID)
	return p
}

// prefetchStreamStateMemberships returns the snapshot with the memberships
// determineRoomStreamState looks up for the rooms answered from two queries:
// the user's current membership in each room, and in each room sent before,
// the one at the position it was sent at.
func prefetchStreamStateMemberships(
	ctx context.Context,
	snapshot storage.DatabaseTransaction,
	roomIDs []string,
	connState *V4ConnectionState,
	userID string,
) *roomDataSnapshot {
	p := &roomDataSnapshot{
		DatabaseTransaction: snapshot,
		userID:              userID,
		roomIDs:             slices.Sorted(slices.Values(roomIDs)),
		rooms:               make(map[string]bool, len(roomIDs)),
		state:               make(map[types.RoomStateKey]*rstypes.HeaderedEvent),
		stateByTypes:        make(map[string]map[string][]*rstypes.HeaderedEvent),
		memberships:         make(map[membershipAt]types.MembershipAt),
		known:               make(map[membershipAt]bool),
		invites:             make(map[inviteQuery]inviteResult),
	}
	for _, roomID := range roomIDs {
		p.rooms[roomID] = true
	}
	failed := p.failed(ctx)
	p.prefetchMemberships(ctx, p.roomIDs, slices.Repeat([]int64{math.MaxInt64}, len(p.roomIDs)), failed)
	var sentRoomIDs []string
	var sentPositions []int64
	for _, roomID := range p.roomIDs {
		if lastToken := previousEventsToken(connState, roomID); lastToken != nil {
			sentRoomIDs = append(sentRoomIDs, roomID)
			sentPositions = append(sentPositions, int64(lastToken.PDUPosition))
		}
	}
	p.prefetchMemberships(ctx, sentRoomIDs, sentPositions, failed)
	return p
}

// failed returns the function that reports a failed prefetch.
func (p *roomDataSnapshot) failed(ctx context.Context) func(what string, err error) {
	return func(what string, err error) {
		if ctx.Err() == nil {
			logrus.WithError(err).WithField("lookup", what).Debug("[V4_SYNC] Prefetch failed, rooms look it up one by one")
		}
	}
}

func (p *roomDataSnapshot) prefetchMemberships(ctx context.Context, roomIDs []string, positions []int64, failed func(string, error)) {
	if len(roomIDs) == 0 {
		return
	}
	memberships, err := p.MembershipsForUser(ctx, p.userID, roomIDs, positions)
	if err != nil {
		failed("memberships", err)
		return
	}
	for i, roomID := range roomIDs {
		key := membershipAt{roomID: roomID, pos: positions[i]}
		p.known[key] = true
		if at, ok := memberships[roomID]; ok {
			p.memberships[key] = at
		}
	}
}

// previousEventsToken returns the token a room's events were last sent at on
// the connection, as determineRoomStreamState reads it, or nil if there is
// none.
func previousEventsToken(connState *V4ConnectionState, roomID string) *types.StreamingToken {
	if connState == nil || connState.PreviousStreamStates == nil {
		return nil
	}
	previousState := connState.PreviousStreamStates[roomID]["events"]
	if previousState == nil || previousState.LastToken == "" {
		return nil
	}
	token, err := types.NewStreamTokenFromString(previousState.LastToken)
	if err != nil {
		return nil
	}
	return &token
}

// requestsLazyMembers reports whether config asks for the members of the
// timeline's senders.
func requestsLazyMembers(config *types.RequiredStateConfig) bool {
	for _, pattern := range config.Include {
		if len(pattern) == 2 && pattern[0] == spec.MRoomMember && pattern[1] == "$LAZY" {
			return true
		}
	}
	return false
}

// stateFilterKey identifies a query for the current state of the given types.
func stateFilterKey(sortedTypes []string) string {
	return strings.Join(sortedTypes, "\x00")
}

func sortedUniqueSlots(slots []types.RoomStateKey) []types.RoomStateKey {
	slices.SortFunc(slots, func(a, b types.RoomStateKey) int {
		return strings.Compare(a.RoomID+"\x00"+a.EventType+"\x00"+a.StateKey, b.RoomID+"\x00"+b.EventType+"\x00"+b.StateKey)
	})
	return slices.Compact(slots)
}

// directRooms returns the rooms the user's m.direct account data names, read
// as isDirectMessage reads it, or nil if it cannot be read.
func (rp *RequestPool) directRooms(ctx context.Context, userID string) map[string]bool {
	if rp.userAPI == nil {
		return nil
	}
	var res userapi.QueryAccountDataResponse
	err := rp.userAPI.QueryAccountData(ctx, &userapi.QueryAccountDataRequest{
		UserID:   userID,
		RoomID:   "", // Global account data
		DataType: "m.direct",
	}, &res)
	if err != nil {
		return nil
	}
	rooms := map[string]bool{}
	var directRooms map[string][]string
	if directData, ok := res.GlobalAccountData["m.direct"]; ok && json.Unmarshal(directData, &directRooms) == nil {
		for _, roomIDs := range directRooms {
			for _, roomID := range roomIDs {
				rooms[roomID] = true
			}
		}
	}
	return rooms
}

// isDirectMessageIn is isDirectMessage, answered from the snapshot's m.direct
// when it holds it.
func (rp *RequestPool) isDirectMessageIn(ctx context.Context, snapshot storage.DatabaseTransaction, roomID, userID string) bool {
	if p, ok := snapshot.(*roomDataSnapshot); ok && p.directRooms != nil && p.userID == userID {
		return p.directRooms[roomID]
	}
	return rp.isDirectMessage(ctx, roomID, userID)
}

func (p *roomDataSnapshot) GetStateEvent(ctx context.Context, roomID, evType, stateKey string) (*rstypes.HeaderedEvent, error) {
	if ev, ok := p.state[types.RoomStateKey{RoomID: roomID, EventType: evType, StateKey: stateKey}]; ok {
		return ev, nil
	}
	return p.DatabaseTransaction.GetStateEvent(ctx, roomID, evType, stateKey)
}

func (p *roomDataSnapshot) GetStateEventsForRoom(ctx context.Context, roomID string, stateFilter *synctypes.StateFilter) ([]*rstypes.HeaderedEvent, error) {
	if stateFilter != nil && stateFilter.Types != nil && stateFilter.NotTypes == nil &&
		stateFilter.Senders == nil && stateFilter.NotSenders == nil && stateFilter.ContainsURL == nil &&
		!stateFilter.LazyLoadMembers {
		sortedTypes := slices.Clone(*stateFilter.Types)
		slices.Sort(sortedTypes)
		if byRoom, ok := p.stateByTypes[stateFilterKey(sortedTypes)]; ok {
			if events, ok := byRoom[roomID]; ok {
				return slices.Clone(events), nil
			}
		}
	}
	return p.DatabaseTransaction.GetStateEventsForRoom(ctx, roomID, stateFilter)
}

func (p *roomDataSnapshot) MembershipCount(ctx context.Context, roomID, membership string, pos types.StreamPosition) (int, error) {
	if p.memberCounts != nil && pos == p.memberCountsPos && p.rooms[roomID] && slices.Contains(prefetchedMembershipCounts, membership) {
		return p.memberCounts[roomID][membership], nil
	}
	return p.DatabaseTransaction.MembershipCount(ctx, roomID, membership, pos)
}

func (p *roomDataSnapshot) GetRoomSummary(ctx context.Context, roomID, userID string) (*types.Summary, error) {
	if summary, ok := p.summaries[roomID]; ok && userID == p.userID {
		return summary, nil
	}
	return p.DatabaseTransaction.GetRoomSummary(ctx, roomID, userID)
}

func (p *roomDataSnapshot) SelectMembershipForUser(ctx context.Context, roomID, userID string, pos int64) (string, int64, error) {
	key := membershipAt{roomID: roomID, pos: pos}
	if userID == p.userID && p.known[key] {
		if at, ok := p.memberships[key]; ok {
			return at.Membership, at.TopologicalPos, nil
		}
		return spec.Leave, 0, nil
	}
	return p.DatabaseTransaction.SelectMembershipForUser(ctx, roomID, userID, pos)
}

func (p *roomDataSnapshot) MaxStreamPositionsForRooms(ctx context.Context, roomIDs []string) (map[string]types.StreamPosition, error) {
	if p.bumpStamps != nil && len(roomIDs) == 1 && p.rooms[roomIDs[0]] {
		result := map[string]types.StreamPosition{}
		if pos, ok := p.bumpStamps[roomIDs[0]]; ok {
			result[roomIDs[0]] = pos
		}
		return result, nil
	}
	return p.DatabaseTransaction.MaxStreamPositionsForRooms(ctx, roomIDs)
}

// InviteEventsInRange is asked the same question for every room the
// response builds; it is answered once.
func (p *roomDataSnapshot) InviteEventsInRange(ctx context.Context, targetUserID string, r types.Range) (map[string]*rstypes.HeaderedEvent, map[string]*rstypes.HeaderedEvent, types.StreamPosition, error) {
	key := inviteQuery{userID: targetUserID, r: r}
	res, ok := p.invites[key]
	if !ok {
		res.invites, res.retired, res.maxID, res.err = p.DatabaseTransaction.InviteEventsInRange(ctx, targetUserID, r)
		if res.err != nil {
			return res.invites, res.retired, res.maxID, res.err
		}
		p.invites[key] = res
	}
	return res.invites, res.retired, res.maxID, nil
}

// IgnoresForUser is asked for every invited room the response builds; it is
// answered once.
func (p *roomDataSnapshot) IgnoresForUser(ctx context.Context, userID string) (*types.IgnoredUsers, error) {
	if userID != p.userID {
		return p.DatabaseTransaction.IgnoresForUser(ctx, userID)
	}
	if p.ignores == nil {
		ignores, err := p.DatabaseTransaction.IgnoresForUser(ctx, userID)
		if err != nil {
			return ignores, err
		}
		p.ignores = ignores
	}
	return p.ignores, nil
}
