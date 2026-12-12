package consumers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"codefloe.com/pat-s/gomatrixserverlib"
	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/nats-io/nats.go"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"

	"codefloe.com/pat-s/zendrite/internal/eventutil"
	"codefloe.com/pat-s/zendrite/internal/livekit"
	"codefloe.com/pat-s/zendrite/internal/pushgateway"
	"codefloe.com/pat-s/zendrite/internal/pushrules"
	"codefloe.com/pat-s/zendrite/internal/receipts"
	rsapi "codefloe.com/pat-s/zendrite/roomserver/api"
	rstypes "codefloe.com/pat-s/zendrite/roomserver/types"
	"codefloe.com/pat-s/zendrite/setup/config"
	"codefloe.com/pat-s/zendrite/setup/jetstream"
	"codefloe.com/pat-s/zendrite/setup/process"
	"codefloe.com/pat-s/zendrite/syncapi/synctypes"
	"codefloe.com/pat-s/zendrite/syncapi/types"
	"codefloe.com/pat-s/zendrite/userapi/api"
	"codefloe.com/pat-s/zendrite/userapi/producers"
	"codefloe.com/pat-s/zendrite/userapi/storage"
	"codefloe.com/pat-s/zendrite/userapi/storage/tables"
	userAPITypes "codefloe.com/pat-s/zendrite/userapi/types"
	"codefloe.com/pat-s/zendrite/userapi/util"
)

type OutputRoomEventConsumer struct {
	ctx          context.Context
	cfg          *config.UserAPI
	rsAPI        rsapi.UserRoomserverAPI
	jetstream    nats.JetStreamContext
	durable      string
	db           storage.UserDatabase
	topic        string
	pgClient     pushgateway.Client
	syncProducer *producers.SyncAPI
	msgCounts    map[spec.ServerName]userAPITypes.MessageStats
	roomCounts   map[spec.ServerName]map[string]bool // map from serverName to map from rommID to "isEncrypted"
	lastUpdate   time.Time
	countsLock   sync.Mutex
	serverName   spec.ServerName
	// unPartialStated handles a room that got its full state after a
	// partial-state join (MSC3902).
	unPartialStated func(ctx context.Context, msg *rsapi.OutputUnPartialStatedRoom) error
	// forgetUntracked drops the device lists kept of those of the given
	// remote users who share no room with this server any more.
	forgetUntracked func(ctx context.Context, userIDs []string) error
}

// OnUnPartialStated sets what handles a room that got its full state after a
// partial-state join (MSC3902).
func (s *OutputRoomEventConsumer) OnUnPartialStated(f func(ctx context.Context, msg *rsapi.OutputUnPartialStatedRoom) error) {
	s.unPartialStated = f
}

// OnMembershipLeft sets what drops the device lists of the remote users who
// no longer share a room with this server once a membership leaves a room.
func (s *OutputRoomEventConsumer) OnMembershipLeft(f func(ctx context.Context, userIDs []string) error) {
	s.forgetUntracked = f
}

func NewOutputRoomEventConsumer(
	process *process.ProcessContext,
	cfg *config.UserAPI,
	js nats.JetStreamContext,
	store storage.UserDatabase,
	pgClient pushgateway.Client,
	rsAPI rsapi.UserRoomserverAPI,
	syncProducer *producers.SyncAPI,
) *OutputRoomEventConsumer {
	return &OutputRoomEventConsumer{
		ctx:       process.Context(),
		cfg:       cfg,
		jetstream: js,
		db:        store,
		durable:   cfg.Matrix.JetStream.Durable("UserAPIRoomServerConsumer"),
		// Consume the syncapi-forwarded topic, not the raw roomserver output -
		// see producers.PushEventProducer for why.
		topic:        cfg.Matrix.JetStream.Prefixed(jetstream.OutputPushEvent),
		pgClient:     pgClient,
		rsAPI:        rsAPI,
		syncProducer: syncProducer,
		msgCounts:    map[spec.ServerName]userAPITypes.MessageStats{},
		roomCounts:   map[spec.ServerName]map[string]bool{},
		lastUpdate:   time.Now(),
		countsLock:   sync.Mutex{},
		serverName:   cfg.Matrix.ServerName,
	}
}

func (s *OutputRoomEventConsumer) Start() error {
	if err := jetstream.JetStreamConsumer(
		s.ctx, s.jetstream, s.topic, s.durable, 1,
		s.onMessage, nats.DeliverAll(), nats.ManualAck(),
	); err != nil {
		return err
	}
	// This consumer used to read the raw roomserver output. Delete the durables
	// left behind on that stream: OutputRoomEvent is interest-based with no
	// MaxAge, so an abandoned consumer pins every message on it forever. Both
	// names are tried because pre-Pull-era deployments have the unsuffixed one.
	//
	// HA refuses to delete a consumer that exists, so there the cleanup is an offline
	// migration step. Failing to clean up never aborts startup: the caller
	// panics on a Start error, and an orphaned consumer is not worth that.
	if jetstream.OwnershipOf(s.jetstream) == nil {
		stream := s.cfg.Matrix.JetStream.Prefixed(jetstream.OutputRoomEvent)
		for _, durable := range []string{s.durable + "Pull", s.durable} {
			err := s.jetstream.DeleteConsumer(stream, durable)
			if err != nil && !errors.Is(err, nats.ErrConsumerNotFound) {
				log.WithError(err).Warnf("Failed to clean up old consumer %q on stream %q", durable, stream)
			}
		}
	}
	return nil
}

func (s *OutputRoomEventConsumer) onMessage(ctx context.Context, msgs []*nats.Msg) bool {
	msg := msgs[0] // Guaranteed to exist if onMessage is called
	// Only handle events we care about

	var event *rstypes.HeaderedEvent
	var isNewRoomEvent bool
	switch rsapi.OutputType(msg.Header.Get(jetstream.RoomEventType)) {
	case rsapi.OutputTypeUnPartialStatedRoom:
		var output rsapi.OutputEvent
		if err := json.Unmarshal(msg.Data, &output); err != nil || output.UnPartialStatedRoom == nil {
			log.WithError(err).Errorf("roomserver output log: message parse failure")
			return true
		}
		if s.unPartialStated != nil {
			if err := s.unPartialStated(ctx, output.UnPartialStatedRoom); err != nil {
				log.WithError(err).WithField("room_id", output.UnPartialStatedRoom.RoomID).Error("Failed to handle a room that got its full state")
				return false
			}
		}
		return true
	case rsapi.OutputTypeNewRoomEvent:
		isNewRoomEvent = true
		fallthrough
	case rsapi.OutputTypeNewInviteEvent:
		var output rsapi.OutputEvent
		if err := json.Unmarshal(msg.Data, &output); err != nil {
			// If the message was invalid, log it and move on to the next message in the stream
			log.WithError(err).Errorf("roomserver output log: message parse failure")
			return true
		}
		if isNewRoomEvent {
			event = output.NewRoomEvent.Event
			if event != nil {
				s.cancelDelayedStateEvents(ctx, output.NewRoomEvent)
				s.forgetLeftDeviceLists(ctx, output.NewRoomEvent)
				s.removeFromLiveKit(ctx, output.NewRoomEvent)
			}
		} else {
			event = output.NewInviteEvent.Event
		}

		if event == nil {
			log.Errorf("userapi consumer: expected event")
			return true
		}

		log.WithFields(log.Fields{
			"event_id":   event.EventID(),
			"event_type": event.Type(),
		}).Tracef("Received message from roomserver: %#v", output)
	default:
		return true
	}

	if s.cfg.Matrix.ReportStats.Enabled {
		process.Go(ctx, func() { s.storeMessageStats(ctx, event.Type(), string(event.SenderID()), event.RoomID().String()) })
	}

	metadata, err := msg.Metadata()
	if err != nil {
		return true
	}

	if err := s.processMessage(ctx, event, uint64(spec.AsTimestamp(metadata.Timestamp))); err != nil {
		log.WithFields(log.Fields{
			"event_id": event.EventID(),
		}).WithError(err).Errorf("userapi consumer: process room event failure")
	}

	return true
}

// removeFromLiveKit removes a user who left or was banned from a room from
// the LiveKit rooms of its MatrixRTC sessions that Zendrite issued them
// tokens for (MSC4195).
func (s *OutputRoomEventConsumer) removeFromLiveKit(ctx context.Context, output *rsapi.OutputNewRoomEvent) {
	if !endsMembership(output) {
		return
	}
	event := output.Event
	userID, err := spec.NewUserID(*event.StateKey(), true)
	if err != nil {
		// In rooms with pseudo IDs, the state key is the member's sender ID.
		if userID, err = s.rsAPI.QueryUserIDForSender(ctx, event.RoomID(), spec.SenderID(*event.StateKey())); err != nil || userID == nil {
			return
		}
	}
	livekit.For(s.cfg.Matrix).MembershipEnded(ctx, event.RoomID().String(), userID.String())
}

// endsMembership reports whether a new room event is a leave or ban that
// changed the room's state.
func endsMembership(output *rsapi.OutputNewRoomEvent) bool {
	event := output.Event
	if event.Type() != spec.MRoomMember || event.StateKey() == nil ||
		!slices.Contains(output.AddsStateEventIDs, event.EventID()) {
		return false
	}
	membership, err := event.Membership()
	return err == nil && (membership == spec.Leave || membership == spec.Ban)
}

// forgetLeftDeviceLists drops the device lists kept of the remote users who
// share no room with this server any more after a membership left a room:
// their servers no longer send their updates, so the lists would go stale,
// and are fetched again should the users share a room again. A remote user's
// leave can end their last shared room, and a local user's leave that of the
// room's remote members.
func (s *OutputRoomEventConsumer) forgetLeftDeviceLists(ctx context.Context, output *rsapi.OutputNewRoomEvent) {
	event := output.Event
	if s.forgetUntracked == nil || !endsMembership(output) {
		return
	}
	target, err := spec.NewUserID(*event.StateKey(), true)
	if err != nil {
		// Pseudo IDs are not user IDs, and are left alone.
		return
	}
	var candidates []string
	if !s.cfg.Matrix.IsLocalServerName(target.Domain()) {
		candidates = []string{target.String()}
	} else {
		res := rsapi.QueryMembershipsForRoomResponse{}
		if err = s.rsAPI.QueryMembershipsForRoom(ctx, &rsapi.QueryMembershipsForRoomRequest{
			RoomID: event.RoomID().String(), JoinedOnly: true,
		}, &res); err != nil {
			log.WithError(err).WithField("room_id", event.RoomID().String()).Warn("Failed to get the members of a room a local user left")
			return
		}
		for i := range res.JoinEvents {
			if res.JoinEvents[i].StateKey == nil {
				continue
			}
			member, merr := spec.NewUserID(*res.JoinEvents[i].StateKey, true)
			if merr == nil && !s.cfg.Matrix.IsLocalServerName(member.Domain()) {
				candidates = append(candidates, member.String())
			}
		}
	}
	if len(candidates) == 0 {
		return
	}
	if err = s.forgetUntracked(ctx, candidates); err != nil {
		log.WithError(err).WithField("room_id", event.RoomID().String()).Warn("Failed to drop the device lists of users who no longer share a room")
	}
}

// cancelDelayedStateEvents cancels other users' MSC4140 delayed events for
// state that this event has just changed, as Synapse does: a delayed state
// event must not overwrite state that someone else set in the meantime. A
// user's own delayed events survive their own changes, so that clients may
// update the state they will reset later.
func (s *OutputRoomEventConsumer) cancelDelayedStateEvents(ctx context.Context, output *rsapi.OutputNewRoomEvent) {
	event := output.Event
	if event.StateKey() == nil || !slices.Contains(output.AddsStateEventIDs, event.EventID()) {
		return
	}
	sender, err := s.rsAPI.QueryUserIDForSender(ctx, event.RoomID(), event.SenderID())
	if err != nil || sender == nil {
		log.WithError(err).WithField("event_id", event.EventID()).Warn("userapi consumer: unknown sender, not canceling delayed state events")
		return
	}
	// A remote sender is nobody's own change, so it cancels every local user's.
	var exceptLocalpart string
	var exceptServerName spec.ServerName
	if s.cfg.Matrix.IsLocalServerName(sender.Domain()) {
		exceptLocalpart, exceptServerName = sender.Local(), sender.Domain()
	}
	if err = s.db.CancelDelayedStateEvents(
		ctx, event.RoomID().String(), event.Type(), *event.StateKey(),
		exceptLocalpart, exceptServerName, spec.AsTimestamp(time.Now()),
	); err != nil {
		log.WithError(err).WithField("event_id", event.EventID()).Error("userapi consumer: failed to cancel delayed state events")
	}
}

func (s *OutputRoomEventConsumer) storeMessageStats(ctx context.Context, eventType, eventSender, roomID string) {
	s.countsLock.Lock()
	defer s.countsLock.Unlock()

	// reset the roomCounts on a day change
	if s.lastUpdate.Day() != time.Now().Day() {
		s.roomCounts[s.serverName] = make(map[string]bool)
		s.lastUpdate = time.Now()
	}

	_, sender, err := gomatrixserverlib.SplitID('@', eventSender)
	if err != nil {
		return
	}
	msgCount := s.msgCounts[s.serverName]
	roomCount := s.roomCounts[s.serverName]
	if roomCount == nil {
		roomCount = make(map[string]bool)
	}
	switch eventType {
	case "m.room.message":
		roomCount[roomID] = false
		msgCount.Messages++
		if sender == s.serverName {
			msgCount.SentMessages++
		}
	case "m.room.encrypted":
		roomCount[roomID] = true
		msgCount.MessagesE2EE++
		if sender == s.serverName {
			msgCount.SentMessagesE2EE++
		}
	default:
		return
	}
	s.msgCounts[s.serverName] = msgCount
	s.roomCounts[s.serverName] = roomCount

	for serverName, stats := range s.msgCounts {
		var normalRooms, encryptedRooms int64 = 0, 0
		for _, isEncrypted := range s.roomCounts[s.serverName] {
			if isEncrypted {
				encryptedRooms++
			} else {
				normalRooms++
			}
		}
		err := s.db.UpsertDailyRoomsMessages(ctx, serverName, stats, normalRooms, encryptedRooms)
		if err != nil {
			log.WithError(err).Errorf("failed to upsert daily messages")
		}
		// Clear stats if we successfully stored it
		if err == nil {
			stats.Messages = 0
			stats.SentMessages = 0
			stats.MessagesE2EE = 0
			stats.SentMessagesE2EE = 0
			s.msgCounts[serverName] = stats
		}
	}
}

func (s *OutputRoomEventConsumer) handleRoomUpgrade(ctx context.Context, oldRoomID, newRoomID string, localMembers []*localMembership, roomSize int) error {
	for _, membership := range localMembers {
		// Copy any existing push rules from old -> new room
		changed, err := s.copyPushrules(ctx, oldRoomID, newRoomID, membership.Localpart, membership.Domain)
		if err != nil {
			return err
		}
		// Inform the SyncAPI about the updated push_rules
		if changed {
			if err = s.syncProducer.SendAccountData(membership.UserID, eventutil.AccountData{
				Type: "m.push_rules",
			}); err != nil {
				return err
			}
		}

		// preserve m.direct room state
		changed, err = s.updateMDirect(ctx, oldRoomID, newRoomID, membership.Localpart, membership.Domain, roomSize)
		if err != nil {
			return err
		}
		// Inform the SyncAPI about the updated m.direct
		if changed {
			if err = s.syncProducer.SendAccountData(membership.UserID, eventutil.AccountData{
				Type: "m.direct",
			}); err != nil {
				return err
			}
		}

		// copy existing m.tag entries, if any
		changed, err = s.copyTags(ctx, oldRoomID, newRoomID, membership.Localpart, membership.Domain)
		if err != nil {
			return err
		}
		// Inform the SyncAPI about the updated m.tag
		if changed {
			if err = s.syncProducer.SendAccountData(membership.UserID, eventutil.AccountData{
				RoomID: newRoomID,
				Type:   "m.tag",
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyPushrules copies the push rules of a user for oldRoomID to newRoomID.
func (s *OutputRoomEventConsumer) copyPushrules(ctx context.Context, oldRoomID, newRoomID, localpart string, serverName spec.ServerName) (hasChanges bool, err error) {
	return s.db.UpdatePushRules(ctx, localpart, serverName, func(ruleSets *pushrules.AccountRuleSets) (bool, error) {
		return pushrules.CopyRoomRules(&ruleSets.Global, oldRoomID, newRoomID), nil
	})
}

// updateMDirect copies the "is_direct" flag from oldRoomID to newROomID.
func (s *OutputRoomEventConsumer) updateMDirect(ctx context.Context, oldRoomID, newRoomID, localpart string, serverName spec.ServerName, roomSize int) (hasChanges bool, err error) {
	// this is most likely not a DM, so skip updating m.direct state
	if roomSize > 2 { //nolint:mnd
		return false, nil
	}
	// Get direct message state
	directChatsRaw, err := s.db.GetAccountDataByType(ctx, localpart, serverName, "", "m.direct")
	if err != nil {
		return false, fmt.Errorf("failed to get m.direct from database: %w", err)
	}
	directChats := gjson.ParseBytes(directChatsRaw)
	newDirectChats := make(map[string][]string)
	// iterate over all userID -> roomIDs
	var found bool
	directChats.ForEach(func(userID, roomIDs gjson.Result) bool {
		for _, roomID := range roomIDs.Array() {
			newDirectChats[userID.Str] = append(newDirectChats[userID.Str], roomID.Str)
			// add the new roomID to m.direct
			if roomID.Str == oldRoomID {
				found = true
				newDirectChats[userID.Str] = append(newDirectChats[userID.Str], newRoomID)
			}
		}
		return true
	})

	// Only hit the database if we found the old room as a DM for this user
	if found {
		var data []byte
		data, err = json.Marshal(newDirectChats)
		if err != nil {
			return false, err
		}
		if err = s.db.SaveAccountData(ctx, localpart, serverName, "", "m.direct", data); err != nil {
			return false, fmt.Errorf("failed to update m.direct state: %w", err)
		}
		return true, nil
	}

	return false, nil
}

func (s *OutputRoomEventConsumer) copyTags(ctx context.Context, oldRoomID, newRoomID, localpart string, serverName spec.ServerName) (hasChanges bool, err error) {
	tag, err := s.db.GetAccountDataByType(ctx, localpart, serverName, oldRoomID, "m.tag")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if tag == nil {
		return false, nil
	}
	if err := s.db.SaveAccountData(ctx, localpart, serverName, newRoomID, "m.tag", tag); err != nil {
		return false, err
	}
	return true, nil
}

func (s *OutputRoomEventConsumer) processMessage(ctx context.Context, event *rstypes.HeaderedEvent, streamPos uint64) error {
	members, roomSize, err := s.localRoomMembers(ctx, event.RoomID().String())
	if err != nil {
		return fmt.Errorf("s.localRoomMembers: %w", err)
	}

	switch {
	case event.Type() == spec.MRoomMember:
		cevent, clientEvErr := synctypes.ToClientEvent(event, synctypes.FormatAll, func(roomID spec.RoomID, senderID spec.SenderID) (*spec.UserID, error) {
			return s.rsAPI.QueryUserIDForSender(ctx, roomID, senderID)
		})
		if clientEvErr != nil {
			return clientEvErr
		}
		var member *localMembership
		member, err = newLocalMembership(cevent)
		if err != nil {
			return fmt.Errorf("newLocalMembership: %w", err)
		}
		if member.Membership == spec.Invite && member.Domain == s.cfg.Matrix.ServerName && s.inviteNotifies(ctx, member.UserID, cevent.Sender) {
			// localRoomMembers only adds joined members. An invite
			// should also be pushed to the target user.
			members = append(members, member)
		}
	case event.Type() == "m.room.tombstone" && event.StateKeyEquals(""):
		// Handle room upgrades
		oldRoomID := event.RoomID().String()
		newRoomID := gjson.GetBytes(event.Content(), "replacement_room").Str
		if err = s.handleRoomUpgrade(ctx, oldRoomID, newRoomID, members, roomSize); err != nil {
			// while inconvenient, this shouldn't stop us from sending push notifications
			log.WithError(err).Errorf("UserAPI: failed to handle room upgrade for users")
		}
	}

	// TODO: run in parallel with localRoomMembers.
	roomName, err := s.roomName(ctx, event)
	if err != nil {
		return fmt.Errorf("s.roomName: %w", err)
	}

	log.WithFields(log.Fields{
		"event_id":    event.EventID(),
		"room_id":     event.RoomID().String(),
		"num_members": len(members),
		"room_size":   roomSize,
	}).Tracef("Notifying members")

	// The thread decides the MSC4306 thread subscription push rules, and
	// whose notification counts the event joins.
	threadID, threadErr := receipts.EventThreadID(ctx, s.rsAPI, event)
	var thread eventThread
	if threadErr == nil && threadID != "main" {
		thread.inThread = true
		if thread.subscribers, err = s.threadSubscribers(ctx, event.RoomID().String(), threadID); err != nil {
			// Without the subscriptions the event is treated as if it was
			// not in a thread, rather than dropping its notifications.
			log.WithField("event_id", event.EventID()).WithError(err).Error("Unable to load thread subscriptions")
			thread = eventThread{}
		}
	}

	// The events this one relates to are looked up at most once, for all
	// members, when a related_event_match condition needs them (MSC3664).
	related := &relatedEvents{ctx: ctx, rsAPI: s.rsAPI, event: event, enabled: s.cfg.MSCs != nil && s.cfg.MSCs.Enabled("msc3664")}

	// Notification.UserIsTarget is a per-member field, so we
	// cannot group all users in a single request.
	//
	// TODO: does it have to be set? It's not required, and
	// removing it means we can send all notifications to
	// e.g. Element's Push gateway in one go.
	var notified []string
	for _, mem := range members {
		inserted, err := s.notifyLocal(ctx, event, mem, roomSize, roomName, streamPos, thread, related)
		if inserted {
			notified = append(notified, mem.UserID)
		}
		if err != nil {
			log.WithFields(log.Fields{
				"localpart": mem.Localpart,
			}).WithError(err).Error("Unable to push to local user")
			continue
		}
	}

	var users []string
	err = threadErr
	if err == nil {
		users, err = s.db.StoreNotificationEvent(ctx, event.RoomID().String(), event.EventID(), threadID, streamPos)
	}
	// Counts are published once the event's thread is recorded, so that a
	// new notification is counted in its thread rather than the main timeline.
	// They are published even if recording failed, counting the event in the
	// main timeline, because the notifications are already stored and pushed.
	for _, userID := range notified {
		if slices.Contains(users, userID) {
			continue
		}
		if publishErr := s.syncProducer.GetAndSendNotificationData(ctx, userID, event.RoomID().String()); publishErr != nil {
			log.WithField("user_id", userID).WithError(publishErr).Error("Unable to send notification counts")
		}
	}
	if err != nil {
		return err
	}
	for _, userID := range users {
		if err = s.syncProducer.GetAndSendNotificationData(ctx, userID, event.RoomID().String()); err != nil {
			return err
		}
		localpart, domain, err := gomatrixserverlib.SplitID('@', userID)
		if err != nil {
			return err
		}
		if err = util.NotifyUserCountsAsync(ctx, s.pgClient, localpart, domain, s.db); err != nil {
			return err
		}
	}
	return nil
}

type localMembership struct {
	gomatrixserverlib.MemberContent
	UserID    string
	Localpart string
	Domain    spec.ServerName
}

// inviteNotifies reports whether an invite from inviter notifies the local
// user invitee: invites their invite configuration ignores or blocks never
// notify (MSC4155). A failure to read the configuration is logged and the
// invite notifies.
func (s *OutputRoomEventConsumer) inviteNotifies(ctx context.Context, invitee, inviter string) bool {
	rule, err := api.InviteRuleFor(ctx, accountDataReader{s.db}, invitee, inviter)
	if err != nil {
		log.WithError(err).WithField("user_id", invitee).Warn("Failed to read the invite permission config")
		return true
	}
	return rule == api.InviteAllow
}

// accountDataReader answers global account data queries from the database.
type accountDataReader struct {
	db storage.UserDatabase
}

func (r accountDataReader) QueryAccountData(ctx context.Context, req *api.QueryAccountDataRequest, res *api.QueryAccountDataResponse) error {
	localpart, domain, err := gomatrixserverlib.SplitID('@', req.UserID)
	if err != nil {
		return err
	}
	data, err := r.db.GetAccountDataByType(ctx, localpart, domain, "", req.DataType)
	if err != nil {
		return err
	}
	res.GlobalAccountData = map[string]json.RawMessage{}
	if data != nil {
		res.GlobalAccountData[req.DataType] = data
	}
	return nil
}

func newLocalMembership(event *synctypes.ClientEvent) (*localMembership, error) {
	if event.StateKey == nil {
		return nil, fmt.Errorf("missing state_key")
	}

	var member localMembership
	if err := json.Unmarshal(event.Content, &member.MemberContent); err != nil {
		return nil, err
	}

	localpart, domain, err := gomatrixserverlib.SplitID('@', *event.StateKey)
	if err != nil {
		return nil, err
	}

	member.UserID = *event.StateKey
	member.Localpart = localpart
	member.Domain = domain
	return &member, nil
}

// localRoomMembers fetches the current local members of a room, and
// the total number of members.
func (s *OutputRoomEventConsumer) localRoomMembers(ctx context.Context, roomID string) ([]*localMembership, int, error) {
	// Get only locally joined users to avoid unmarshalling and caching
	// membership events we only use to calculate the room size.
	req := &rsapi.QueryMembershipsForRoomRequest{
		RoomID:     roomID,
		JoinedOnly: true,
		LocalOnly:  true,
	}
	var res rsapi.QueryMembershipsForRoomResponse
	if err := s.rsAPI.QueryMembershipsForRoom(ctx, req, &res); err != nil {
		return nil, 0, err
	}

	// Since we only queried locally joined users above,
	// we also need to ask the roomserver about the joined user count.
	totalCount, err := s.rsAPI.JoinedUserCount(ctx, roomID)
	if err != nil {
		return nil, 0, err
	}

	var members []*localMembership
	for _, event := range res.JoinEvents {
		// Filter out invalid join events
		if event.StateKey == nil {
			continue
		}
		if *event.StateKey == "" {
			continue
		}
		// We're going to trust the Query from above to really just return
		// local users
		member, err := newLocalMembership(&event)
		if err != nil {
			log.WithError(err).Errorf("Parsing MemberContent")
			continue
		}

		members = append(members, member)
	}

	return members, totalCount, nil
}

// roomName returns the name in the event (if type==m.room.name), or
// looks it up in roomserver. If there is no name,
// m.room.canonical_alias is consulted. Returns an empty string if the
// room has no name.
func (s *OutputRoomEventConsumer) roomName(ctx context.Context, event *rstypes.HeaderedEvent) (string, error) {
	if event.Type() == spec.MRoomName {
		name, err := unmarshalRoomName(event)
		if err != nil {
			return "", err
		}

		if name != "" {
			return name, nil
		}
	}

	// Special case for invites, as we don't store any "current state" for these events,
	// we need to make sure that, if present, the m.room.name is sent as well.
	if event.Type() == spec.MRoomMember &&
		gjson.GetBytes(event.Content(), "membership").Str == "invite" {
		invState := gjson.GetBytes(event.JSON(), "unsigned.invite_room_state")
		for _, ev := range invState.Array() {
			if ev.Get("type").Str == spec.MRoomName {
				name := ev.Get("content.name").Str
				return name, nil
			}
		}
	}

	req := &rsapi.QueryCurrentStateRequest{
		RoomID:      event.RoomID().String(),
		StateTuples: []gomatrixserverlib.StateKeyTuple{roomNameTuple, canonicalAliasTuple},
	}
	var res rsapi.QueryCurrentStateResponse

	if err := s.rsAPI.QueryCurrentState(ctx, req, &res); err != nil {
		return "", nil
	}

	if eventS := res.StateEvents[roomNameTuple]; eventS != nil {
		return unmarshalRoomName(eventS)
	}

	if event.Type() == spec.MRoomCanonicalAlias {
		alias, err := unmarshalCanonicalAlias(event)
		if err != nil {
			return "", err
		}

		if alias != "" {
			return alias, nil
		}
	}

	if event = res.StateEvents[canonicalAliasTuple]; event != nil {
		return unmarshalCanonicalAlias(event)
	}

	return "", nil
}

var (
	canonicalAliasTuple = gomatrixserverlib.StateKeyTuple{EventType: spec.MRoomCanonicalAlias}
	roomNameTuple       = gomatrixserverlib.StateKeyTuple{EventType: spec.MRoomName}
)

func unmarshalRoomName(event *rstypes.HeaderedEvent) (string, error) {
	var nc eventutil.NameContent
	if err := json.Unmarshal(event.Content(), &nc); err != nil {
		return "", fmt.Errorf("unmarshaling NameContent: %w", err)
	}

	return nc.Name, nil
}

func unmarshalCanonicalAlias(event *rstypes.HeaderedEvent) (string, error) {
	var cac eventutil.CanonicalAliasContent
	if err := json.Unmarshal(event.Content(), &cac); err != nil {
		return "", fmt.Errorf("unmarshaling CanonicalAliasContent: %w", err)
	}

	return cac.Alias, nil
}

// notifyLocal finds the right push actions for a local user, given an event.
// It reports whether it stored a notification, even when a later step fails.
func (s *OutputRoomEventConsumer) notifyLocal(ctx context.Context, event *rstypes.HeaderedEvent, mem *localMembership, roomSize int, roomName string, streamPos uint64, thread eventThread, related *relatedEvents) (bool, error) {
	actions, err := s.evaluatePushRules(ctx, event, mem, roomSize, thread, related)
	if err != nil {
		return false, fmt.Errorf("s.evaluatePushRules: %w", err)
	}
	a, tweaks, err := pushrules.ActionsToTweaks(actions)
	if err != nil {
		return false, fmt.Errorf("pushrules.ActionsToTweaks: %w", err)
	}

	if a != pushrules.NotifyAction {
		log.WithFields(log.Fields{
			"event_id":  event.EventID(),
			"room_id":   event.RoomID().String(),
			"localpart": mem.Localpart,
		}).Tracef("Push rule evaluation rejected the event")
		return false, nil
	}

	devicesByURLAndFormat, profileTag, err := s.localPushDevices(ctx, mem.Localpart, mem.Domain, tweaks)
	if err != nil {
		return false, fmt.Errorf("s.localPushDevices: %w", err)
	}
	clientEvent, err := synctypes.ToClientEvent(event, synctypes.FormatSync, func(roomID spec.RoomID, senderID spec.SenderID) (*spec.UserID, error) {
		return s.rsAPI.QueryUserIDForSender(ctx, roomID, senderID)
	})
	if err != nil {
		return false, err
	}

	n := &api.Notification{
		Actions: actions,
		// UNSPEC: the spec doesn't say this is a ClientEvent, but the
		// fields seem to match. room_id should be missing, which
		// matches the behavior of FormatSync.
		Event: *clientEvent,
		// TODO: this is per-device, but it's not part of the primary
		// key. So inserting one notification per profile tag doesn't
		// make sense. What is this supposed to be? Sytests require it
		// to "work", but they only use a single device.
		ProfileTag: profileTag,
		RoomID:     event.RoomID().String(),
		TS:         spec.AsTimestamp(time.Now()),
	}
	if err = s.db.InsertNotification(ctx, mem.Localpart, mem.Domain, event.EventID(), streamPos, tweaks, n); err != nil {
		return false, fmt.Errorf("s.db.InsertNotification: %w", err)
	}

	// We do this after InsertNotification. Thus, this should always return >=1.
	userNumUnreadNotifs, err := s.db.GetNotificationCount(ctx, mem.Localpart, mem.Domain, tables.AllNotifications)
	if err != nil {
		return true, fmt.Errorf("s.db.GetNotificationCount: %w", err)
	}

	log.WithFields(log.Fields{
		"event_id":   event.EventID(),
		"room_id":    event.RoomID().String(),
		"localpart":  mem.Localpart,
		"num_urls":   len(devicesByURLAndFormat),
		"num_unread": userNumUnreadNotifs,
	}).Trace("Notifying single member")

	// Push gateways are out of our control, and we cannot risk
	// looking up the server on a misbehaving push gateway. Each user
	// receives a goroutine now that all internal API calls have been
	// made.
	//
	// TODO: think about bounding this to one per user, and what
	// ordering guarantees we must provide.
	process.Go(process.Lifetime(ctx), func() {
		// This background processing cannot be tied to a request.
		// We're generous with the "global" timeout, each HTTP request gets its own context with
		// at most 30 seconds below.
		ctx, cancel := context.WithTimeout(process.Lifetime(ctx), 5*time.Minute) //nolint:mnd
		defer cancel()

		var rejected []*pushgateway.Device
		for url, fmts := range devicesByURLAndFormat {
			for format, devices := range fmts {
				// TODO: support "email".
				if !strings.HasPrefix(url, "http") {
					continue
				}

				// UNSPEC: the specification suggests there can be
				// more than one device per request. There is at least
				// one Sytest that expects one HTTP request per
				// device, rather than per URL. For now, we must
				// notify each one separately.
				// Delivery begins inside the consumer callback, which the
				// fetch and acknowledgement barriers do not cover.
				if err := jetstream.Owned(s.jetstream); err != nil {
					log.WithError(err).Warn("Not notifying pushers: ownership is no longer held")
					return
				}
				for _, dev := range devices {
					// Give each HTTP request its own context.
					httpCtx, httpCancel := context.WithTimeout(ctx, 30*time.Second) //nolint:mnd
					rej, err := s.notifyHTTP(httpCtx, event, url, format, []*pushgateway.Device{dev}, mem.Localpart, roomName, int(userNumUnreadNotifs), tweaks)
					httpCancel()
					if err != nil {
						log.WithFields(log.Fields{
							"event_id":  event.EventID(),
							"localpart": mem.Localpart,
						}).WithError(err).Errorf("Unable to notify HTTP pusher")
						continue
					}
					rejected = append(rejected, rej...)
				}
			}
		}

		if len(rejected) > 0 {
			s.deleteRejectedPushers(ctx, rejected, mem.Localpart, mem.Domain)
		}
	})

	return true, nil
}

// evaluatePushRules fetches and evaluates the push rules of a local
// user. Returns the actions without the historical dont_notify and
// coalesce actions (MSC3987).
func (s *OutputRoomEventConsumer) evaluatePushRules(ctx context.Context, event *rstypes.HeaderedEvent, mem *localMembership, roomSize int, thread eventThread, related *relatedEvents) ([]*pushrules.Action, error) {
	user := ""
	sender, err := s.rsAPI.QueryUserIDForSender(ctx, event.RoomID(), event.SenderID())
	if err == nil {
		user = sender.String()
	}
	if user == mem.UserID {
		// SPEC: Homeservers MUST NOT notify the Push Gateway for
		// events that the user has sent themselves.
		return nil, nil
	}

	// Get accountdata to check if the event.Sender() is ignored by mem.LocalPart
	data, err := s.db.GetAccountDataByType(ctx, mem.Localpart, mem.Domain, "", "m.ignored_user_list")
	if err != nil {
		return nil, err
	}
	if data != nil {
		ignored := types.IgnoredUsers{}
		err = json.Unmarshal(data, &ignored)
		if err != nil {
			return nil, err
		}
		if _, ok := ignored.List[sender.String()]; ok {
			return nil, fmt.Errorf("user %s is ignored", sender.String())
		}
	}
	ruleSets, err := s.db.QueryPushRules(ctx, mem.Localpart, mem.Domain)
	if err != nil {
		return nil, err
	}

	ec := &ruleSetEvalContext{
		ctx:      ctx,
		rsAPI:    s.rsAPI,
		mem:      mem,
		roomID:   event.RoomID().String(),
		roomSize: roomSize,
		thread:   thread,
		related:  related,
	}
	eval := pushrules.NewRuleSetEvaluator(ec, &ruleSets.Global)
	rule, err := eval.MatchEvent(event.PDU, func(roomID spec.RoomID, senderID spec.SenderID) (*spec.UserID, error) {
		return s.rsAPI.QueryUserIDForSender(ctx, roomID, senderID)
	})
	if err != nil {
		return nil, err
	}
	if rule == nil {
		// SPEC: If no rules match an event, the homeserver MUST NOT
		// notify the Push Gateway for that event.
		return nil, nil
	}

	log.WithFields(log.Fields{
		"event_id":  event.EventID(),
		"room_id":   event.RoomID().String(),
		"localpart": mem.Localpart,
		"rule_id":   rule.RuleID,
	}).Trace("Matched a push rule")

	return pushrules.StripHistoricalActions(rule.Actions), nil
}

// eventThread is the thread of an event, for the MSC4306 thread
// subscription push rules.
type eventThread struct {
	inThread bool
	// subscribers are the local users subscribed to the thread.
	subscribers map[string]bool
}

// threadSubscribers returns the local users subscribed to a thread.
func (s *OutputRoomEventConsumer) threadSubscribers(ctx context.Context, roomID, threadRootID string) (map[string]bool, error) {
	userIDs, err := s.db.GetThreadSubscribers(ctx, roomID, threadRootID)
	if err != nil {
		return nil, err
	}
	subscribers := make(map[string]bool, len(userIDs))
	for _, userID := range userIDs {
		subscribers[userID] = true
	}
	return subscribers, nil
}

type ruleSetEvalContext struct {
	ctx      context.Context
	rsAPI    rsapi.UserRoomserverAPI
	mem      *localMembership
	roomID   string
	roomSize int
	thread   eventThread
	related  *relatedEvents
}

func (rse *ruleSetEvalContext) RelatedEvent(relType string) (gomatrixserverlib.PDU, bool, error) {
	return rse.related.get(relType)
}

// relatedEvents holds the events that an event relates to, for MSC3664
// related_event_match conditions. Each is looked up once, on first use.
type relatedEvents struct {
	ctx     context.Context
	rsAPI   rsapi.UserRoomserverAPI
	event   *rstypes.HeaderedEvent
	enabled bool

	mu     sync.Mutex
	parsed bool
	// relType and relEventID are the event's m.relates_to relation, and
	// replyEventID its m.in_reply_to target. replyFallback is whether the
	// reply is the fallback of a thread event.
	relType, relEventID, replyEventID string
	replyFallback                     bool
	// loaded holds the events looked up so far, nil for those not found.
	loaded map[string]gomatrixserverlib.PDU
}

// get returns the event related with relType, with replies as m.in_reply_to,
// and whether the relation is a fallback, as Synapse works them out: the
// m.relates_to target under its rel_type, and the m.in_reply_to target, as a
// fallback when it is the reply fallback of a thread event. Without the MSC,
// or when the event is not stored in the room, it returns nil: the MSC lets
// a condition that cannot be evaluated count as not matching.
func (r *relatedEvents) get(relType string) (gomatrixserverlib.PDU, bool, error) {
	if r == nil || !r.enabled {
		return nil, false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.parsed {
		r.parsed = true
		relatesTo := gjson.GetBytes(r.event.Content(), `m\.relates_to`)
		if relatesTo.IsObject() {
			r.relType, r.relEventID = relatesTo.Get("rel_type").Str, relatesTo.Get("event_id").Str
			r.replyEventID = relatesTo.Get(`m\.in_reply_to.event_id`).Str
			r.replyFallback = r.relType == "m.thread" && relatesTo.Get("is_falling_back").Type == gjson.True
		}
	}
	var eventID string
	fallback := false
	switch {
	case relType == "m.in_reply_to":
		eventID, fallback = r.replyEventID, r.replyFallback
	case relType != "" && relType == r.relType:
		eventID = r.relEventID
	}
	if eventID == "" {
		return nil, false, nil
	}
	event, ok := r.loaded[eventID]
	if !ok {
		event = r.load(eventID)
		if r.loaded == nil {
			r.loaded = map[string]gomatrixserverlib.PDU{}
		}
		r.loaded[eventID] = event
	}
	if event == nil {
		return nil, false, nil
	}
	return event, fallback, nil
}

// load looks up a related event that is stored, and not rejected, in the
// room of the event.
func (r *relatedEvents) load(eventID string) gomatrixserverlib.PDU {
	roomID := r.event.RoomID().String()
	var res rsapi.QueryEventsByIDResponse
	if err := r.rsAPI.QueryEventsByID(r.ctx, &rsapi.QueryEventsByIDRequest{EventIDs: []string{eventID}, RoomID: roomID, ExcludeRejected: true}, &res); err != nil {
		log.WithField("event_id", r.event.EventID()).WithError(err).Error("Unable to load a related event for push rules")
		return nil
	}
	for _, event := range res.Events {
		if event.EventID() == eventID && event.RoomID().String() == roomID {
			return event.PDU
		}
	}
	return nil
}

func (rse *ruleSetEvalContext) ThreadSubscription() (inThread, subscribed bool, err error) {
	return rse.thread.inThread, rse.thread.subscribers[rse.mem.UserID], nil
}

func (rse *ruleSetEvalContext) UserDisplayName() string { return rse.mem.DisplayName }

func (rse *ruleSetEvalContext) RoomMemberCount() (int, error) { return rse.roomSize, nil }

func (rse *ruleSetEvalContext) HasPowerLevel(senderID spec.SenderID, levelKey string) (bool, error) {
	req := &rsapi.QueryLatestEventsAndStateRequest{
		RoomID: rse.roomID,
		StateToFetch: []gomatrixserverlib.StateKeyTuple{
			{EventType: spec.MRoomPowerLevels, StateKey: ""},
			{EventType: spec.MRoomCreate, StateKey: ""},
		},
	}
	var res rsapi.QueryLatestEventsAndStateResponse
	if err := rse.rsAPI.QueryLatestEventsAndState(rse.ctx, req, &res); err != nil {
		return false, err
	}
	var createEvent, plEvent *rstypes.HeaderedEvent
	for i, ev := range res.StateEvents {
		if ev.Type() == spec.MRoomCreate {
			createEvent = res.StateEvents[i]
		} else if ev.Type() == spec.MRoomPowerLevels {
			plEvent = res.StateEvents[i]
		}
	}
	if createEvent == nil {
		return false, fmt.Errorf("missing room create event for notification permissions")
	}
	verImpl := gomatrixserverlib.MustGetRoomVersion(createEvent.Version())
	if verImpl.PrivilegedCreators() && slices.Contains(gomatrixserverlib.CreatorsFromCreateEvent(createEvent), string(senderID)) {
		return true, nil
	}
	if plEvent == nil {
		return senderID == createEvent.SenderID(), nil
	}
	plc, err := gomatrixserverlib.NewPowerLevelContentFromEvent(plEvent.PDU)
	if err != nil {
		return false, err
	}
	return plc.UserLevel(senderID) >= plc.NotificationLevel(levelKey), nil
}

// localPushDevices pushes to the configured devices of a local
// user. The map keys are [url][format].
func (s *OutputRoomEventConsumer) localPushDevices(ctx context.Context, localpart string, serverName spec.ServerName, tweaks map[string]any) (map[string]map[string][]*pushgateway.Device, string, error) {
	pusherDevices, err := util.GetPushDevices(ctx, localpart, serverName, tweaks, s.db)
	if err != nil {
		return nil, "", fmt.Errorf("util.GetPushDevices: %w", err)
	}

	var profileTag string
	devicesByURL := make(map[string]map[string][]*pushgateway.Device, len(pusherDevices))
	for _, pusherDevice := range pusherDevices {
		if profileTag == "" {
			profileTag = pusherDevice.Pusher.ProfileTag
		}

		url := pusherDevice.URL
		if devicesByURL[url] == nil {
			devicesByURL[url] = make(map[string][]*pushgateway.Device, 2)
		}
		devicesByURL[url][pusherDevice.Format] = append(devicesByURL[url][pusherDevice.Format], &pusherDevice.Device)
	}

	return devicesByURL, profileTag, nil
}

// notifyHTTP performs a notificatation to a Push Gateway.
func (s *OutputRoomEventConsumer) notifyHTTP(ctx context.Context, event *rstypes.HeaderedEvent, url, format string, devices []*pushgateway.Device, localpart, roomName string, userNumUnreadNotifs int, tweaks map[string]any) ([]*pushgateway.Device, error) {
	logger := log.WithFields(log.Fields{
		"event_id":    event.EventID(),
		"url":         url,
		"localpart":   localpart,
		"num_devices": len(devices),
	})

	// Set high priority so push gateways wake the device immediately
	prio := pushgateway.LowPrio
	if event.Type() == "m.room.encrypted" || tweaks["highlight"] == true || tweaks["sound"] != nil {
		prio = pushgateway.HighPrio
	}

	var req pushgateway.NotifyRequest
	switch format {
	case "event_id_only":
		req = pushgateway.NotifyRequest{
			Notification: pushgateway.Notification{
				Counts: &pushgateway.Counts{
					Unread: userNumUnreadNotifs,
				},
				Devices: devices,
				EventID: event.EventID(),
				Prio:    prio,
				RoomID:  event.RoomID().String(),
			},
		}

	default:
		sender, err := s.rsAPI.QueryUserIDForSender(ctx, event.RoomID(), event.SenderID())
		if err != nil {
			logger.WithError(err).Errorf("Failed to get userID for sender %s", event.SenderID())
			return nil, err
		}
		req = pushgateway.NotifyRequest{
			Notification: pushgateway.Notification{
				Content: event.Content(),
				Counts: &pushgateway.Counts{
					Unread: userNumUnreadNotifs,
				},
				Devices:  devices,
				EventID:  event.EventID(),
				ID:       event.EventID(),
				Prio:     prio,
				RoomID:   event.RoomID().String(),
				RoomName: roomName,
				Sender:   sender.String(),
				Type:     event.Type(),
			},
		}
		if mem, memberErr := event.Membership(); memberErr == nil {
			req.Notification.Membership = mem
		}
		userID, err := spec.NewUserID(fmt.Sprintf("@%s:%s", localpart, s.cfg.Matrix.ServerName), true)
		if err != nil {
			logger.WithError(err).Errorf("Failed to convert local user to userID %s", localpart)
			return nil, err
		}
		localSender, err := s.rsAPI.QuerySenderIDForUser(ctx, event.RoomID(), *userID)
		if err != nil {
			logger.WithError(err).Errorf("Failed to get local user senderID for room %s: %s", userID.String(), event.RoomID().String())
			return nil, err
		} else if localSender == nil {
			logger.WithError(err).Errorf("Failed to get local user senderID for room %s: %s", userID.String(), event.RoomID().String())
			return nil, fmt.Errorf("no sender ID for user %s in %s", userID.String(), event.RoomID().String())
		}
		if event.StateKey() != nil && *event.StateKey() == string(*localSender) {
			req.Notification.UserIsTarget = true
		}
	}

	logger.Tracef("Notifying push gateway %s", url)
	var res pushgateway.NotifyResponse
	if err := s.pgClient.Notify(ctx, url, &req, &res); err != nil {
		logger.WithError(err).Errorf("Failed to notify push gateway %s", url)
		return nil, err
	}
	logger.WithField("num_rejected", len(res.Rejected)).Trace("Push gateway result")

	if len(res.Rejected) == 0 {
		return nil, nil
	}

	devMap := make(map[string]*pushgateway.Device, len(devices))
	for _, d := range devices {
		devMap[d.PushKey] = d
	}
	rejected := make([]*pushgateway.Device, 0, len(res.Rejected))
	for _, pushKey := range res.Rejected {
		d := devMap[pushKey]
		if d != nil {
			rejected = append(rejected, d)
		}
	}

	return rejected, nil
}

// deleteRejectedPushers deletes the pushers associated with the given devices.
func (s *OutputRoomEventConsumer) deleteRejectedPushers(ctx context.Context, devices []*pushgateway.Device, localpart string, serverName spec.ServerName) {
	log.WithFields(log.Fields{
		"localpart":   localpart,
		"app_id0":     devices[0].AppID,
		"num_devices": len(devices),
	}).Warnf("Deleting pushers rejected by the HTTP push gateway")

	for _, d := range devices {
		if err := s.db.RemovePusher(ctx, d.AppID, d.PushKey, localpart, serverName); err != nil {
			log.WithFields(log.Fields{
				"localpart": localpart,
			}).WithError(err).Errorf("Unable to delete rejected pusher")
		}
	}
}
