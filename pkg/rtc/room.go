package rtc

import (
	"errors"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/turn"
	"github.com/sonambharti/Ruvyra/pkg/utils"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

// Errors returned by Room.
var (
	ErrRoomClosed = errors.New("rtc: room closed")
	ErrRoomFull   = errors.New("rtc: room is full")
)

// RoomOptions are per-room settings.
type RoomOptions struct {
	EmptyTimeout     uint32 // seconds
	DepartureTimeout uint32 // seconds
	MaxParticipants  uint32
	Metadata         string
	Agents           []*protocol.RoomAgentDispatch // dispatched when the room starts
}

// RoomListener receives room lifecycle events (webhooks, telemetry, agents).
type RoomListener interface {
	OnRoomStarted(r *Room)
	OnRoomFinished(r *Room)
	OnParticipantJoined(r *Room, p *Participant)
	OnParticipantLeft(r *Room, p *Participant)
	OnTrackPublished(r *Room, p *Participant, t *protocol.TrackInfo)
	OnTrackUnpublished(r *Room, p *Participant, t *protocol.TrackInfo)
}

// NopRoomListener ignores all events.
type NopRoomListener struct{}

func (NopRoomListener) OnRoomStarted(*Room)                                         {}
func (NopRoomListener) OnRoomFinished(*Room)                                        {}
func (NopRoomListener) OnParticipantJoined(*Room, *Participant)                     {}
func (NopRoomListener) OnParticipantLeft(*Room, *Participant)                       {}
func (NopRoomListener) OnTrackPublished(*Room, *Participant, *protocol.TrackInfo)   {}
func (NopRoomListener) OnTrackUnpublished(*Room, *Participant, *protocol.TrackInfo) {}

// Room is a session that participants join (Architecture §3.2).
type Room struct {
	name      string
	sid       string
	createdAt time.Time
	cfg       *config.Config
	webrtc    *WebRTCConfig
	nodeID    string
	listener  RoomListener
	logger    *slog.Logger

	mu              sync.RWMutex
	opts            RoomOptions
	participants    map[string]*Participant // identity → participant
	everJoined      bool                    // a participant other than a recorder has joined
	activeRecording bool
	lastLeftAt      time.Time
	closed          bool
	closedCh        chan struct{}

	speakerMu    sync.Mutex
	lastSpeakers map[string]protocol.SpeakerInfo // participant SID → last sent
}

func newRoom(name string, opts RoomOptions, cfg *config.Config, wc *WebRTCConfig, nodeID string, l RoomListener, logger *slog.Logger) *Room {
	sid := utils.NewGUID(utils.RoomPrefix)
	return &Room{
		name:         name,
		sid:          sid,
		createdAt:    time.Now(),
		cfg:          cfg,
		webrtc:       wc,
		nodeID:       nodeID,
		listener:     l,
		logger:       logger.With("room", name, "room_sid", sid),
		opts:         opts,
		participants: map[string]*Participant{},
		closedCh:     make(chan struct{}),
		lastSpeakers: map[string]protocol.SpeakerInfo{},
	}
}

// speakerLevelEpsilon is the minimum level change worth notifying.
const speakerLevelEpsilon = 0.05

// runSpeakerLoop emits speakers_changed every audio.update_interval (Architecture §3.5).
func (r *Room) runSpeakerLoop() {
	interval := time.Duration(r.cfg.Audio.UpdateInterval) * time.Millisecond
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-r.closedCh:
			return
		case <-t.C:
			if changed := r.updateSpeakers(); len(changed) > 0 {
				r.broadcast(protocol.ServerSpeakersChanged, &protocol.SpeakersChanged{Speakers: changed}, nil)
			}
		}
	}
}

func (r *Room) updateSpeakers() []*protocol.SpeakerInfo {
	parts := r.Participants()
	r.speakerMu.Lock()
	defer r.speakerMu.Unlock()
	var changed []*protocol.SpeakerInfo
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		if p.Hidden() {
			continue
		}
		seen[p.SID()] = true
		lvl, active := p.AudioLevel().Tick()
		cur := protocol.SpeakerInfo{SID: p.SID(), Level: float32(math.Round(lvl*100) / 100), Active: active}
		prev, had := r.lastSpeakers[p.SID()]
		if !had && !active && cur.Level == 0 {
			r.lastSpeakers[p.SID()] = cur
			continue
		}
		if !had || prev.Active != cur.Active || math.Abs(float64(prev.Level-cur.Level)) >= speakerLevelEpsilon {
			r.lastSpeakers[p.SID()] = cur
			c := cur
			changed = append(changed, &c)
		}
	}
	for sid := range r.lastSpeakers {
		if !seen[sid] {
			delete(r.lastSpeakers, sid)
		}
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Level > changed[j].Level })
	if len(changed) > 0 {
		active := map[string]bool{}
		for sid, s := range r.lastSpeakers {
			if s.Active {
				active[sid] = true
			}
		}
		for _, p := range parts {
			p.updateSpeakerPriorities(active)
		}
	}
	return changed
}

// ActiveSpeakers returns the current active speakers, loudest first.
func (r *Room) ActiveSpeakers() []*protocol.SpeakerInfo {
	r.speakerMu.Lock()
	defer r.speakerMu.Unlock()
	var out []*protocol.SpeakerInfo
	for _, s := range r.lastSpeakers {
		if s.Active {
			c := s
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Level > out[j].Level })
	return out
}

// Name returns the room name.
func (r *Room) Name() string { return r.name }

// SID returns the room SID.
func (r *Room) SID() string { return r.sid }

// Logger returns the room logger.
func (r *Room) Logger() *slog.Logger { return r.logger }

// Closed returns a channel closed when the room closes.
func (r *Room) Closed() <-chan struct{} { return r.closedCh }

// IsClosed reports whether the room is closed.
func (r *Room) IsClosed() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.closed
}

// Agents returns the agents to dispatch when the room starts (CreateRoom
// agents or the creating token's room_config).
func (r *Room) Agents() []*protocol.RoomAgentDispatch { return r.opts.Agents }

// ToProto returns the public room info.
func (r *Room) ToProto() *protocol.Room {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info := &protocol.Room{
		SID:              r.sid,
		Name:             r.name,
		Metadata:         r.opts.Metadata,
		CreationTime:     r.createdAt.Unix(),
		EmptyTimeout:     r.opts.EmptyTimeout,
		DepartureTimeout: r.opts.DepartureTimeout,
		MaxParticipants:  r.opts.MaxParticipants,
		ActiveRecording:  r.activeRecording,
	}
	for _, p := range r.participants {
		if p.Hidden() {
			continue
		}
		info.NumParticipants++
		if len(p.PublishedTracks()) > 0 {
			info.NumPublishers++
		}
	}
	return info
}

// Participants returns a snapshot of all participants.
func (r *Room) Participants() []*Participant {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Participant, 0, len(r.participants))
	for _, p := range r.participants {
		out = append(out, p)
	}
	return out
}

// GetParticipant returns a participant by identity.
func (r *Room) GetParticipant(identity string) *Participant {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.participants[identity]
}

// GetParticipantBySID returns a participant by SID.
func (r *Room) GetParticipantBySID(sid string) *Participant {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.participants {
		if p.SID() == sid {
			return p
		}
	}
	return nil
}

// findTrack locates a published track by SID across participants.
// pendingPublisher returns the participant whose pending track (add_track
// without media yet) has this SID.
func (r *Room) pendingPublisher(trackSID string) *Participant {
	for _, p := range r.Participants() {
		if p.HasPendingTrack(trackSID) {
			return p
		}
	}
	return nil
}

func (r *Room) findTrack(trackSID string) *PublishedTrack {
	for _, p := range r.Participants() {
		if t := p.GetPublishedTrack(trackSID); t != nil {
			return t
		}
	}
	return nil
}

// Join adds a participant, replacing any existing participant with the same identity.
func (r *Room) Join(pp ParticipantParams) (*Participant, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrRoomClosed
	}
	existing := r.participants[pp.Identity]
	count := uint32(len(r.participants))
	if existing != nil {
		count--
	}
	if r.opts.MaxParticipants > 0 && count >= r.opts.MaxParticipants {
		r.mu.Unlock()
		return nil, ErrRoomFull
	}
	if existing != nil {
		delete(r.participants, pp.Identity)
	}
	r.mu.Unlock()

	if existing != nil {
		r.logger.Info("replacing duplicate identity", "participant", pp.Identity)
		r.closeParticipant(existing, protocol.ReasonDuplicateIdentity, true)
		r.afterLeave(existing)
	}

	p, err := NewParticipant(r, pp)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		p.Close(protocol.ReasonRoomDeleted, true)
		return nil, ErrRoomClosed
	}
	r.participants[p.Identity()] = p
	if isOccupant(p.Kind()) {
		r.everJoined = true
	}
	r.mu.Unlock()

	p.start(r.buildJoinResponse(p))
	r.logger.Info("participant joined", "participant", p.Identity(), "pID", p.SID(), "kind", p.Kind())

	if !p.Hidden() {
		r.broadcastParticipantUpdate(p)
	}
	if speakers := r.ActiveSpeakers(); len(speakers) > 0 {
		p.SendMessage(protocol.ServerSpeakersChanged, &protocol.SpeakersChanged{Speakers: speakers})
	}
	if pp.AutoSubscribe {
		for _, o := range r.Participants() {
			if o == p || o.Hidden() {
				continue
			}
			for _, t := range o.PublishedTracks() {
				if err := p.Subscribe(t); err != nil && !errors.Is(err, ErrPermissionDenied) && !errors.Is(err, ErrNotAllowedByPublisher) {
					r.logger.Debug("auto-subscribe failed", "track", t.SID(), "error", err)
				}
			}
		}
	}
	r.listener.OnParticipantJoined(r, p)
	return p, nil
}

// buildJoinResponse assembles the join message for p.
func (r *Room) buildJoinResponse(p *Participant) *protocol.JoinResponse {
	others := make([]*protocol.ParticipantInfo, 0)
	for _, o := range r.Participants() {
		if o != p && !o.Hidden() {
			others = append(others, o.ToProto())
		}
	}
	return &protocol.JoinResponse{
		Room:              r.ToProto(),
		OtherParticipants: others,
		ServerInfo:        &protocol.ServerInfo{Version: version.Version, Protocol: version.ProtocolVersion, NodeID: r.nodeID, Region: r.cfg.Region},
		ICEServers:        append(append([]*protocol.ICEServer{}, r.webrtc.ICEServers...), turn.ICEServers(r.cfg, p.SID(), time.Now())...),
		SubscriberPrimary: true,
		PingInterval:      10,
		PingTimeout:       20,
	}
}

// ResumeWindow is how long a participant survives without a signal connection.
const ResumeWindow = 15 * time.Second

// Resume reattaches a signal connection to an existing participant. ok is false
// when the participant is gone (the client must do a full join).
func (r *Room) Resume(identity, sid string, sink SignalSink) (*Participant, bool) {
	p := r.GetParticipant(identity)
	if p == nil || p.SID() != sid || p.IsClosed() {
		return nil, false
	}
	p.Resume(sink, r.buildJoinResponse(p))
	return p, true
}

// OnSignalClosed starts the resume window for the connection with generation gen.
// If no newer connection has taken over when it ends, the participant is removed.
func (r *Room) OnSignalClosed(p *Participant, gen uint64) {
	if p.IsClosed() || p.SinkGeneration() != gen {
		return
	}
	time.AfterFunc(ResumeWindow, func() {
		if !p.IsClosed() && p.SinkGeneration() == gen {
			r.logger.Info("resume window expired", "participant", p.Identity())
			r.RemoveParticipant(p.Identity(), p.SID(), protocol.ReasonSignalClose)
		}
	})
}

// RemoveParticipant removes a participant. If sid is non-empty it must match
// (so a stale connection can't remove its replacement).
func (r *Room) RemoveParticipant(identity, sid string, reason protocol.DisconnectReason) {
	r.mu.Lock()
	p := r.participants[identity]
	if p == nil || (sid != "" && p.SID() != sid) {
		r.mu.Unlock()
		return
	}
	delete(r.participants, identity)
	r.mu.Unlock()

	sendLeave := reason != protocol.ReasonClientInitiated && reason != protocol.ReasonSignalClose
	r.closeParticipant(p, reason, sendLeave)
	r.afterLeave(p)
}

// closeParticipant closes p and reports each of its tracks as unpublished, so
// listeners (webhooks) see track_unpublished before participant_left.
func (r *Room) closeParticipant(p *Participant, reason protocol.DisconnectReason, sendLeave bool) {
	var infos []*protocol.TrackInfo
	for _, t := range p.PublishedTracks() {
		if info := p.TrackInfo(t.SID()); info != nil {
			infos = append(infos, info)
		}
	}
	p.Close(reason, sendLeave)
	for _, info := range infos {
		r.listener.OnTrackUnpublished(r, p, info)
	}
}

func (r *Room) afterLeave(p *Participant) {
	r.mu.Lock()
	if r.occupantsLocked() == 0 && isOccupant(p.Kind()) {
		r.lastLeftAt = time.Now()
	}
	r.mu.Unlock()
	if !p.Hidden() {
		info := p.ToProto()
		info.State = protocol.StateDisconnected
		info.Tracks = []*protocol.TrackInfo{}
		r.broadcast(protocol.ServerUpdate, &protocol.ParticipantUpdate{Participants: []*protocol.ParticipantInfo{info}}, nil)
	}
	r.listener.OnParticipantLeft(r, p)
}

// broadcast sends a message to all participants except skip.
func (r *Room) broadcast(t protocol.MessageType, payload any, skip *Participant) {
	for _, p := range r.Participants() {
		if p != skip {
			p.SendMessage(t, payload)
		}
	}
}

// broadcastParticipantUpdate sends p's info to everyone (including p, for permission/metadata sync).
func (r *Room) broadcastParticipantUpdate(p *Participant) {
	info := p.ToProto()
	upd := &protocol.ParticipantUpdate{Participants: []*protocol.ParticipantInfo{info}}
	if p.Hidden() {
		p.SendMessage(protocol.ServerUpdate, upd)
		return
	}
	r.broadcast(protocol.ServerUpdate, upd, nil)
}

func (r *Room) onTrackPublished(pub *Participant, t *PublishedTrack) {
	r.broadcastParticipantUpdate(pub)
	if !pub.Hidden() {
		for _, p := range r.Participants() {
			if p == pub || (!p.takeWanted(t.SID()) && !p.autoSub) {
				continue
			}
			if err := p.Subscribe(t); err != nil && !errors.Is(err, ErrPermissionDenied) && !errors.Is(err, ErrNotAllowedByPublisher) {
				r.logger.Debug("subscribe failed", "subscriber", p.Identity(), "track", t.SID(), "error", err)
			}
		}
	}
	if info := pub.TrackInfo(t.SID()); info != nil {
		r.listener.OnTrackPublished(r, pub, info)
	}
}

func (r *Room) onTrackUnpublished(pub *Participant, t *PublishedTrack) {
	r.broadcastParticipantUpdate(pub)
	for _, p := range r.Participants() {
		p.forgetDenied(t.SID())
	}
	c := *t.info
	r.listener.OnTrackUnpublished(r, pub, &c)
}

// UpdateSubscriptionPermission applies pub's subscription_permission and
// re-evaluates every other participant's access to pub's tracks.
func (r *Room) UpdateSubscriptionPermission(pub *Participant, perm *protocol.SubscriptionPermissionRequest) {
	pub.setSubscriptionPermission(perm)
	for _, p := range r.Participants() {
		if p != pub {
			p.reevaluatePermission(pub)
		}
	}
}

// UpdateSubscriptions (un)subscribes p to tracks by SID.
func (r *Room) UpdateSubscriptions(p *Participant, trackSIDs []string, subscribe bool) {
	for _, sid := range trackSIDs {
		if !subscribe {
			p.Unsubscribe(sid)
			continue
		}
		t := r.findTrack(sid)
		if t == nil {
			// Announced but no media yet: subscribe when it arrives.
			if pub := r.pendingPublisher(sid); pub != nil && pub != p && !pub.Hidden() {
				p.want(sid)
				continue
			}
		}
		if t == nil || t.publisher.Hidden() {
			p.SendMessage(protocol.ServerSubscriptionResponse, &protocol.SubscriptionResponse{TrackSID: sid, Error: "not_found"})
			continue
		}
		if err := p.Subscribe(t); err != nil {
			code := "not_found"
			if errors.Is(err, ErrNotAllowedByPublisher) {
				continue // subscription_permission_update already sent; retried on grant
			}
			if errors.Is(err, ErrPermissionDenied) {
				code = "not_allowed"
			}
			p.SendMessage(protocol.ServerSubscriptionResponse, &protocol.SubscriptionResponse{TrackSID: sid, Error: code})
		}
	}
}

// handleData relays a data packet from sender (Architecture §5.6).
func (r *Room) handleData(sender *Participant, reliable bool, raw []byte) {
	if len(raw) > r.cfg.Limits.MaxDataPacketSize {
		r.logger.Debug("data packet too large", "participant", sender.Identity(), "size", len(raw))
		return
	}
	if !sender.CanPublishData() {
		return
	}
	pkt, err := protocol.UnmarshalDataPacket(raw)
	if err != nil {
		r.logger.Debug("bad data packet", "participant", sender.Identity(), "error", err)
		return
	}
	// Anti-spoofing: sender fields come from the server.
	pkt.Header.ParticipantSID = sender.SID()
	pkt.Header.ParticipantIdentity = sender.Identity()
	if pkt.Header.Timestamp == 0 {
		pkt.Header.Timestamp = time.Now().UnixMilli()
	}
	r.SendDataPacket(pkt, reliable, sender)
}

// SendDataPacket delivers pkt to its destinations (all except `from` when none given).
func (r *Room) SendDataPacket(pkt *protocol.DataPacket, reliable bool, from *Participant) {
	out, err := protocol.MarshalDataPacket(pkt)
	if err != nil {
		return
	}
	dest := map[string]bool{}
	for _, id := range pkt.Header.DestinationIdentities {
		dest[id] = true
	}
	for _, p := range r.Participants() {
		if p == from {
			continue
		}
		if len(dest) > 0 && !dest[p.Identity()] {
			continue
		}
		p.SendData(reliable, out)
	}
}

// SetMetadata updates room metadata and notifies participants.
func (r *Room) SetMetadata(m string) {
	r.mu.Lock()
	r.opts.Metadata = m
	r.mu.Unlock()
	r.broadcast(protocol.ServerRoomUpdate, &protocol.RoomUpdate{Room: r.ToProto()}, nil)
}

// SetOptions replaces room options (used when a room is created via API).
func (r *Room) SetOptions(o RoomOptions) {
	r.mu.Lock()
	r.opts = o
	r.mu.Unlock()
}

// NumParticipants counts all participants (including hidden).
func (r *Room) NumParticipants() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.participants)
}

// occupantsLocked counts participants that keep the room open: everyone but
// recorders and agents, so neither keeps an abandoned room alive. r.mu must
// be held.
func (r *Room) occupantsLocked() int {
	n := 0
	for _, p := range r.participants {
		if isOccupant(p.Kind()) {
			n++
		}
	}
	return n
}

// isOccupant reports whether a participant of this kind keeps the room open.
// Recorders and agents serve the people in the room; a room left to them
// closes (and their jobs end).
func isOccupant(kind protocol.ParticipantKind) bool {
	return kind != protocol.KindEgress && kind != protocol.KindAgent
}

// SetActiveRecording marks the room as being recorded (egress running) and
// tells participants with room_update when the flag changes.
func (r *Room) SetActiveRecording(active bool) {
	r.mu.Lock()
	changed := r.activeRecording != active && !r.closed
	r.activeRecording = active
	r.mu.Unlock()
	if changed {
		r.broadcast(protocol.ServerRoomUpdate, &protocol.RoomUpdate{Room: r.ToProto()}, nil)
	}
}

// ShouldClose implements empty/departure timeouts (Architecture §3.7).
func (r *Room) ShouldClose(now time.Time) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.occupantsLocked() > 0 {
		return false
	}
	if !r.everJoined {
		return now.Sub(r.createdAt) >= time.Duration(r.opts.EmptyTimeout)*time.Second
	}
	return now.Sub(r.lastLeftAt) >= time.Duration(r.opts.DepartureTimeout)*time.Second
}

// Close removes all participants and marks the room closed.
func (r *Room) Close(reason protocol.DisconnectReason) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	parts := make([]*Participant, 0, len(r.participants))
	for _, p := range r.participants {
		parts = append(parts, p)
	}
	r.participants = map[string]*Participant{}
	r.mu.Unlock()

	for _, p := range parts {
		r.closeParticipant(p, reason, true)
		r.listener.OnParticipantLeft(r, p)
	}
	close(r.closedCh)
	r.logger.Info("room closed", "reason", reason)
	r.listener.OnRoomFinished(r)
}
