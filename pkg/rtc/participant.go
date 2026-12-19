package rtc

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/sfu"
	"github.com/sonambharti/Ruvyra/pkg/sfu/audio"
	"github.com/sonambharti/Ruvyra/pkg/utils"
)

// SignalSink delivers server → client signaling messages.
type SignalSink interface {
	// Send queues a message. It must not block.
	Send(t protocol.MessageType, payload any) error
	// Close closes the underlying connection.
	Close()
}

// Errors returned by participant operations.
var (
	ErrPermissionDenied = errors.New("rtc: permission denied")
	// ErrNotAllowedByPublisher means the publisher's subscription_permission excludes us.
	ErrNotAllowedByPublisher = errors.New("rtc: not allowed by publisher")
	ErrLimitExceeded         = errors.New("rtc: limit exceeded")
	ErrTrackNotFound         = errors.New("rtc: track not found")
)

// Size caps on client-controlled strings (Security.md §4).
const (
	MaxSDPSize    = 128 << 10
	MaxNameLength = 256 // participant name, track name, cid
	maxLayers     = 3
)

type sinkBox struct{ s SignalSink }

// PublishedTrack is a track published by a participant.
type PublishedTrack struct {
	cid       string
	info      *protocol.TrackInfo // guarded by publisher.mu
	receiver  *sfu.Receiver
	publisher *Participant
	muted     atomic.Bool // mirrors info.Muted for the media path
}

// SID returns the track SID.
func (t *PublishedTrack) SID() string { return t.info.SID }

// Receiver returns the SFU receiver (nil until media arrives).
func (t *PublishedTrack) Receiver() *sfu.Receiver { return t.receiver }

// SubscribedTrack is a remote track this participant receives.
type SubscribedTrack struct {
	trackSID     string
	publisherSID string
	source       protocol.TrackSource
	pub          *PublishedTrack
	downTrack    *sfu.DownTrack
}

// ParticipantParams configures a participant.
type ParticipantParams struct {
	Identity      string
	Name          string
	Metadata      string
	Attributes    map[string]string
	Kind          protocol.ParticipantKind
	Grants        *auth.Grants
	Sink          SignalSink
	WebRTC        *WebRTCConfig
	Config        *config.Config
	AutoSubscribe bool
	Logger        *slog.Logger
}

// Participant is one connected client in a room.
type Participant struct {
	sid      string
	identity string
	room     *Room
	cfg      *config.Config
	logger   *slog.Logger
	sink     atomic.Pointer[sinkBox]
	sinkGen  atomic.Uint64
	autoSub  bool

	// The join response must be the first message a client sees. Messages
	// sent before start (room broadcasts racing the join) wait in early.
	startMu  sync.Mutex
	started  bool
	early    []earlyMsg
	done     chan struct{}
	joinedAt int64

	publisher  *PCTransport
	subscriber *PCTransport

	mu            sync.RWMutex
	name          string
	metadata      string
	attributes    map[string]string
	kind          protocol.ParticipantKind
	grants        *auth.Grants
	state         protocol.ParticipantState
	pending       map[string]*protocol.AddTrackRequest    // cid → request
	pendingInfo   map[string]*protocol.TrackInfo          // cid → info assigned at add_track
	published     map[string]*PublishedTrack              // track SID → track
	publishedCID  map[string]*PublishedTrack              // cid → track (simulcast layers)
	subscribed    map[string]*SubscribedTrack             // track SID → subscription
	subPerm       *protocol.SubscriptionPermissionRequest // nil: everyone may subscribe
	permDenied    map[string]*PublishedTrack              // tracks we want but the publisher denies
	wanted        map[string]bool                         // pending tracks (no media yet) we asked for
	subReliable   *webrtc.DataChannel
	subLossy      *webrtc.DataChannel
	lastPing      atomic.Int64
	version       atomic.Uint32 // ParticipantInfo.Version, bumped by ToProto
	closed        atomic.Bool
	closeOnce     sync.Once
	audioLevel    *audio.LevelObserver
	allocator     *sfu.StreamAllocator
	connectedOnce sync.Once
}

// NewParticipant creates a participant and its transports.
func NewParticipant(room *Room, p ParticipantParams) (*Participant, error) {
	sid := utils.NewGUID(utils.ParticipantPrefix)
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("participant", p.Identity, "pID", sid)
	kind := p.Kind
	if kind == "" {
		kind = protocol.KindStandard
	}
	part := &Participant{
		sid:          sid,
		identity:     p.Identity,
		room:         room,
		cfg:          p.Config,
		logger:       logger,
		autoSub:      p.AutoSubscribe,
		done:         make(chan struct{}),
		joinedAt:     time.Now().Unix(),
		name:         p.Name,
		metadata:     p.Metadata,
		attributes:   p.Attributes,
		kind:         kind,
		grants:       p.Grants.Clone(),
		state:        protocol.StateJoining,
		pending:      map[string]*protocol.AddTrackRequest{},
		permDenied:   map[string]*PublishedTrack{},
		wanted:       map[string]bool{},
		pendingInfo:  map[string]*protocol.TrackInfo{},
		published:    map[string]*PublishedTrack{},
		publishedCID: map[string]*PublishedTrack{},
		subscribed:   map[string]*SubscribedTrack{},
	}
	if part.grants == nil {
		part.grants = &auth.Grants{}
	}
	part.sink.Store(&sinkBox{s: p.Sink})
	part.audioLevel = audio.NewLevelObserver(audio.Params{
		ActiveLevel:     p.Config.Audio.ActiveLevel,
		MinPercentile:   p.Config.Audio.MinPercentile,
		SmoothIntervals: p.Config.Audio.SmoothIntervals,
	})
	part.lastPing.Store(time.Now().UnixNano())

	var err error
	part.publisher, err = NewPCTransport(TransportParams{
		Target: protocol.TargetPublisher, WebRTC: p.WebRTC, Logger: logger,
		OnICECandidate: part.sendCandidate,
	})
	if err != nil {
		return nil, err
	}
	part.subscriber, err = NewPCTransport(TransportParams{
		Target: protocol.TargetSubscriber, WebRTC: p.WebRTC, Logger: logger,
		OnICECandidate: part.sendCandidate,
		OnOffer: func(sd webrtc.SessionDescription) {
			part.SendMessage(protocol.ServerOffer, &protocol.SessionDescription{Type: sd.Type.String(), SDP: sd.SDP})
		},
	})
	if err != nil {
		part.publisher.Close()
		return nil, err
	}

	part.allocator = sfu.NewStreamAllocator(sfu.AllocatorParams{
		Enabled:             p.Config.RTC.CongestionControl.Enabled,
		AllowPause:          p.Config.RTC.CongestionControl.AllowPause,
		OnStreamStateChange: part.onStreamStateChange,
		Logger:              logger,
	})
	part.allocator.SetEstimator(part.subscriber.Estimator())

	pub := part.publisher.PC()
	pub.OnTrack(part.onMediaTrack)
	pub.OnDataChannel(part.onPublisherDataChannel)
	pub.OnConnectionStateChange(part.onConnectionState)
	part.subscriber.PC().OnConnectionStateChange(part.onConnectionState)

	// Server → client data channels on the subscriber PC.
	ordered := false
	var zero uint16
	if part.subReliable, err = part.subscriber.PC().CreateDataChannel(protocol.DataChannelReliable, nil); err != nil {
		part.closeTransports()
		return nil, err
	}
	if part.subLossy, err = part.subscriber.PC().CreateDataChannel(protocol.DataChannelLossy,
		&webrtc.DataChannelInit{Ordered: &ordered, MaxRetransmits: &zero}); err != nil {
		part.closeTransports()
		return nil, err
	}
	return part, nil
}

// SID returns the participant SID.
func (p *Participant) SID() string { return p.sid }

// Identity returns the participant identity.
func (p *Participant) Identity() string { return p.identity }

// Kind returns the participant kind.
func (p *Participant) Kind() protocol.ParticipantKind {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.kind
}

// Grants returns a copy of the current grants.
func (p *Participant) Grants() *auth.Grants {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants.Clone()
}

// Hidden reports whether the participant is hidden from others.
func (p *Participant) Hidden() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants.Hidden
}

// CanSubscribe reports the can_subscribe permission.
func (p *Participant) CanSubscribe() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants.GetCanSubscribe()
}

// State returns the lifecycle state.
func (p *Participant) State() protocol.ParticipantState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state
}

func (p *Participant) setState(s protocol.ParticipantState) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == s || p.state == protocol.StateDisconnected {
		return false
	}
	p.state = s
	return true
}

// Done is closed when the participant is closed.
func (p *Participant) Done() <-chan struct{} { return p.done }

// SinkGeneration increments every time the signal connection is replaced.
func (p *Participant) SinkGeneration() uint64 { return p.sinkGen.Load() }

// Resume swaps in a new signal connection (Architecture §3.8) and re-syncs both
// transports. The caller sends the join response first.
func (p *Participant) Resume(sink SignalSink, join *protocol.JoinResponse) {
	old := p.sink.Swap(&sinkBox{s: sink})
	p.sinkGen.Add(1)
	if old != nil && old.s != sink {
		old.s.Close()
	}
	join.Participant = p.ToProto()
	p.SendMessage(protocol.ServerJoin, join)
	p.subscriber.Resume()
	p.logger.Info("participant resumed")
}

// IsClosed reports whether Close has been called.
func (p *Participant) IsClosed() bool { return p.closed.Load() }

// LastSeen returns the last time a ping (or any message) arrived.
func (p *Participant) LastSeen() time.Time { return time.Unix(0, p.lastPing.Load()) }

// Touch records activity from the client.
func (p *Participant) Touch() { p.lastPing.Store(time.Now().UnixNano()) }

// ToProto returns the public participant info.
func (p *Participant) ToProto() *protocol.ParticipantInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	info := &protocol.ParticipantInfo{
		SID:         p.sid,
		Identity:    p.identity,
		Name:        p.name,
		Metadata:    p.metadata,
		State:       p.state,
		Kind:        p.kind,
		JoinedAt:    p.joinedAt,
		IsPublisher: len(p.published) > 0,
		Permission:  permissionFromGrants(p.grants),
		Tracks:      make([]*protocol.TrackInfo, 0, len(p.published)),
		// Taken under the state lock, so a higher version never carries
		// older state than a lower one.
		Version: p.version.Add(1),
	}
	if len(p.attributes) > 0 {
		info.Attributes = make(map[string]string, len(p.attributes))
		for k, v := range p.attributes {
			info.Attributes[k] = v
		}
	}
	for _, t := range p.published {
		c := *t.info
		info.Tracks = append(info.Tracks, &c)
	}
	slices.SortFunc(info.Tracks, func(a, b *protocol.TrackInfo) int { return strings.Compare(a.SID, b.SID) })
	return info
}

func permissionFromGrants(g *auth.Grants) *protocol.ParticipantPermission {
	perm := &protocol.ParticipantPermission{
		CanSubscribe:      g.GetCanSubscribe(),
		CanPublish:        g.GetCanPublish(),
		CanPublishData:    g.GetCanPublishData(),
		CanUpdateMetadata: g.CanUpdateOwnMetadata,
		Hidden:            g.Hidden,
		Recorder:          g.Recorder,
		Agent:             g.Agent,
	}
	for _, s := range g.CanPublishSources {
		perm.CanPublishSources = append(perm.CanPublishSources, protocol.TrackSource(s))
	}
	return perm
}

// PublishedTracks returns a snapshot of published tracks that have media.
func (p *Participant) PublishedTracks() []*PublishedTrack {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*PublishedTrack, 0, len(p.published))
	for _, t := range p.published {
		out = append(out, t)
	}
	return out
}

// TrackInfos returns copies of every track the participant has announced:
// published ones and those whose media hasn't arrived yet (clients learn
// about a track from track_published before its media flows).
func (p *Participant) TrackInfos() []*protocol.TrackInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*protocol.TrackInfo, 0, len(p.published)+len(p.pendingInfo))
	for _, t := range p.published {
		c := *t.info
		out = append(out, &c)
	}
	for _, info := range p.pendingInfo {
		c := *info
		out = append(out, &c)
	}
	return out
}

// GetPublishedTrack returns a published track by SID.
func (p *Participant) GetPublishedTrack(sid string) *PublishedTrack {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.published[sid]
}

// SubscribedTrackSIDs returns the SIDs of tracks this participant receives.
func (p *Participant) SubscribedTrackSIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.subscribed))
	for sid := range p.subscribed {
		out = append(out, sid)
	}
	return out
}

// ---------------- signaling ----------------

type earlyMsg struct {
	t       protocol.MessageType
	payload any
}

// SendMessage sends a message to this participant's client.
func (p *Participant) SendMessage(t protocol.MessageType, payload any) {
	if p.closed.Load() && t != protocol.ServerLeave {
		return
	}
	p.startMu.Lock()
	if !p.started {
		p.early = append(p.early, earlyMsg{t, payload})
		p.startMu.Unlock()
		return
	}
	p.startMu.Unlock()
	p.send(t, payload)
}

func (p *Participant) send(t protocol.MessageType, payload any) {
	if err := p.sink.Load().s.Send(t, payload); err != nil {
		p.logger.Debug("signal send failed", "type", t, "error", err)
	}
}

func (p *Participant) sendCandidate(c webrtc.ICECandidateInit, target protocol.SignalTarget) {
	p.SendMessage(protocol.ServerTrickle, &protocol.TrickleRequest{Candidate: fromICECandidateInit(c), Target: target})
}

func (p *Participant) sendRequestResponse(reason protocol.RequestReason, msg string) {
	p.SendMessage(protocol.ServerRequestResponse, &protocol.RequestResponse{Reason: reason, Message: msg})
}

// HandleMessage dispatches one decoded client message.
func (p *Participant) HandleMessage(t protocol.MessageType, payload any) {
	p.Touch()
	switch m := payload.(type) {
	case *protocol.SessionDescription:
		if t == protocol.ClientOffer {
			p.handleOffer(m)
		} else {
			p.handleAnswer(m)
		}
	case *protocol.TrickleRequest:
		p.handleTrickle(m)
	case *protocol.AddTrackRequest:
		p.handleAddTrack(m)
	case *protocol.MuteRequest:
		if err := p.SetTrackMuted(m.SID, m.Muted, false); err != nil {
			p.sendRequestResponse(protocol.RequestNotFound, err.Error())
		}
	case *protocol.SubscriptionRequest:
		p.room.UpdateSubscriptions(p, m.TrackSIDs, m.Subscribe)
	case *protocol.TrackSettingRequest:
		p.handleTrackSetting(m)
	case *protocol.UpdateMetadataRequest:
		p.handleUpdateMetadata(m)
	case *protocol.LeaveRequest:
		p.room.RemoveParticipant(p.identity, p.sid, protocol.ReasonClientInitiated)
	case *protocol.Ping:
		p.SendMessage(protocol.ServerPong, &protocol.Pong{Timestamp: time.Now().UnixMilli(), LastPingTimestamp: m.Timestamp})
	case *protocol.SubscriptionPermissionRequest:
		p.room.UpdateSubscriptionPermission(p, m)
	case *protocol.UpdateLayersRequest, *protocol.SyncStateRequest:
		// update_layers is superseded by track_setting; sync_state is unused since resume
		// keeps server state (Architecture §15). Both are accepted as no-ops.
	default:
		p.sendRequestResponse(protocol.RequestNotAllowed, fmt.Sprintf("unsupported message %q", t))
	}
}

func (p *Participant) handleOffer(sd *protocol.SessionDescription) {
	if len(sd.SDP) > MaxSDPSize {
		p.sendRequestResponse(protocol.RequestLimitExceeded, "sdp too large")
		return
	}
	answer, err := p.publisher.HandleRemoteOffer(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sd.SDP})
	if err != nil {
		p.logger.Warn("publisher offer failed", "error", err)
		p.sendRequestResponse(protocol.RequestInvalid, "offer failed")
		return
	}
	p.SendMessage(protocol.ServerAnswer, &protocol.SessionDescription{Type: "answer", SDP: answer.SDP})
}

func (p *Participant) handleAnswer(sd *protocol.SessionDescription) {
	if len(sd.SDP) > MaxSDPSize {
		p.sendRequestResponse(protocol.RequestLimitExceeded, "sdp too large")
		return
	}
	if err := p.subscriber.HandleRemoteAnswer(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sd.SDP}); err != nil {
		p.logger.Warn("subscriber answer failed", "error", err)
	}
}

func (p *Participant) handleTrickle(m *protocol.TrickleRequest) {
	t := p.publisher
	if m.Target == protocol.TargetSubscriber {
		t = p.subscriber
	}
	if err := t.AddICECandidate(toICECandidateInit(m.Candidate)); err != nil {
		p.logger.Debug("add candidate failed", "target", m.Target, "error", err)
	}
}

func (p *Participant) handleAddTrack(req *protocol.AddTrackRequest) {
	switch {
	case req.CID == "":
		p.sendRequestResponse(protocol.RequestInvalid, "cid required")
		return
	case req.Type != protocol.TrackTypeAudio && req.Type != protocol.TrackTypeVideo:
		p.sendRequestResponse(protocol.RequestInvalid, "type must be audio or video")
		return
	case len(req.CID) > MaxNameLength || len(req.Name) > MaxNameLength || len(req.Layers) > maxLayers:
		p.sendRequestResponse(protocol.RequestLimitExceeded, "cid, name or layers too large")
		return
	}
	source := req.Source
	if source == "" {
		source = protocol.SourceUnknown
	}
	p.mu.Lock()
	if !p.grants.CanPublishSource(string(source)) && !(source == protocol.SourceUnknown && p.grants.GetCanPublish() && len(p.grants.CanPublishSources) == 0) {
		p.mu.Unlock()
		p.sendRequestResponse(protocol.RequestNotAllowed, "not allowed to publish "+string(source))
		return
	}
	if _, dup := p.pending[req.CID]; dup {
		p.mu.Unlock()
		return
	}
	if _, dup := p.publishedCID[req.CID]; dup {
		p.mu.Unlock()
		return
	}
	if len(p.published)+len(p.pending) >= p.cfg.Limits.NumTracksPerParticipant {
		p.mu.Unlock()
		p.sendRequestResponse(protocol.RequestLimitExceeded, "too many tracks")
		return
	}
	enc := req.Encryption
	if enc == "" {
		enc = protocol.EncryptionNone
	}
	info := &protocol.TrackInfo{
		SID:        utils.NewGUID(utils.TrackPrefix),
		Type:       req.Type,
		Source:     source,
		Name:       req.Name,
		Muted:      req.Muted,
		Width:      req.Width,
		Height:     req.Height,
		DisableDTX: req.DisableDTX,
		Stereo:     req.Stereo,
		Encryption: enc,
		Layers:     req.Layers,
		Simulcast:  len(req.Layers) > 1,
	}
	p.pending[req.CID] = req
	p.pendingInfo[req.CID] = info
	p.mu.Unlock()

	c := *info
	p.SendMessage(protocol.ServerTrackPublished, &protocol.TrackPublishedResponse{CID: req.CID, Track: &c})
}

// onMediaTrack matches incoming media to a pending add_track (Architecture §5.5).
func (p *Participant) onMediaTrack(track *webrtc.TrackRemote, rr *webrtc.RTPReceiver) {
	cid := track.ID()
	kind := protocol.TrackTypeAudio
	if track.Kind() == webrtc.RTPCodecTypeVideo {
		kind = protocol.TrackTypeVideo
	}

	p.mu.Lock()
	// Additional simulcast layer of a track already published?
	p.logger.Debug("media track", "track_id", cid, "rid", track.RID(), "ssrc", track.SSRC(), "kind", kind)
	if pt, ok := p.publishedCID[cid]; ok && pt.receiver != nil {
		p.mu.Unlock()
		pt.receiver.AddLayer(track, pt.receiver.LayerForRID(track.RID()))
		return
	}
	req, ok := p.pending[cid]
	if !ok {
		// Fallback: oldest pending request of the same kind.
		for c, r := range p.pending {
			if r.Type == kind {
				cid, req, ok = c, r, true
				break
			}
		}
	}
	if !ok {
		p.mu.Unlock()
		p.logger.Warn("media track without add_track; ignoring", "track_id", track.ID(), "kind", kind)
		return
	}
	info := p.pendingInfo[cid]
	delete(p.pending, cid)
	delete(p.pendingInfo, cid)

	codec := track.Codec()
	info.MimeType = codec.MimeType
	if tr := transceiverFor(p.publisher.PC(), rr); tr != nil {
		info.Mid = tr.Mid()
	}

	ridMap := map[string]int32{}
	for _, l := range req.Layers {
		if l.RID != "" {
			ridMap[l.RID] = protocol.QualityToLayer(l.Quality)
		}
	}
	pubTrack := &PublishedTrack{cid: cid, info: info, publisher: p}
	pubTrack.muted.Store(info.Muted)
	recv := sfu.NewReceiver(sfu.ReceiverParams{
		TrackSID:   info.SID,
		Kind:       track.Kind(),
		Codec:      codec,
		RIDToLayer: ridMap,
		Simulcast:  len(req.Layers) > 1,
		SendPLI: func(ssrc uint32) {
			_ = p.publisher.PC().WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
		},
		OnAudioLevel: func(level uint8, _ bool) {
			if info.Source != protocol.SourceScreenShareAudio && !pubTrack.muted.Load() {
				p.audioLevel.Observe(level)
			}
		},
		Logger: p.logger,
	})
	for _, ext := range rr.GetParameters().HeaderExtensions {
		if ext.URI == sfu.AudioLevelURI {
			recv.SetAudioLevelExtID(uint8(ext.ID))
		}
	}
	pubTrack.receiver = recv
	p.published[info.SID] = pubTrack
	p.publishedCID[cid] = pubTrack
	muted := info.Muted
	p.mu.Unlock()

	recv.OnClose(func() { p.onReceiverClosed(pubTrack) })
	if track.Kind() == webrtc.RTPCodecTypeVideo && len(req.Layers) > 1 {
		sid := info.SID
		recv.OnDemandChange(func(maxLayer int32) { p.sendSubscribedQuality(sid, maxLayer) })
	}
	recv.AddLayer(track, recv.LayerForRID(track.RID()))
	if muted {
		p.applyMuteToSubscribers(pubTrack, true)
	}
	p.logger.Info("track published", "track", info.SID, "kind", kind, "mime", codec.MimeType, "rid", track.RID())
	p.room.onTrackPublished(p, pubTrack)
}

func transceiverFor(pc *webrtc.PeerConnection, rr *webrtc.RTPReceiver) *webrtc.RTPTransceiver {
	for _, tr := range pc.GetTransceivers() {
		if tr.Receiver() == rr {
			return tr
		}
	}
	return nil
}

func (p *Participant) onReceiverClosed(t *PublishedTrack) {
	p.mu.Lock()
	_, existed := p.published[t.info.SID]
	delete(p.published, t.info.SID)
	delete(p.publishedCID, t.cid)
	p.mu.Unlock()
	if existed && !p.closed.Load() {
		p.logger.Info("track unpublished", "track", t.info.SID)
		p.SendMessage(protocol.ServerTrackUnpublished, &protocol.TrackUnpublishedResponse{TrackSID: t.info.SID})
		p.room.onTrackUnpublished(p, t)
	}
}

// UnpublishTrack stops a published track (moderation or permission revocation).
func (p *Participant) UnpublishTrack(sid string) {
	p.mu.RLock()
	t := p.published[sid]
	p.mu.RUnlock()
	if t != nil && t.receiver != nil {
		t.receiver.Close()
	}
}

// SetTrackMuted mutes or unmutes a published track. fromServer=true is moderation:
// the publisher is told via a `mute` message.
func (p *Participant) SetTrackMuted(sid string, muted, fromServer bool) error {
	p.mu.Lock()
	t := p.published[sid]
	var info *protocol.TrackInfo
	if t != nil {
		info = t.info
	} else {
		for _, pi := range p.pendingInfo {
			if pi.SID == sid {
				info = pi
			}
		}
	}
	if info == nil {
		p.mu.Unlock()
		return ErrTrackNotFound
	}
	if fromServer && !muted {
		// Unmuting needs the client's consent: only ask (Architecture §3.6).
		p.mu.Unlock()
		p.SendMessage(protocol.ServerMute, &protocol.MuteRequest{SID: sid, Muted: false})
		return nil
	}
	changed := info.Muted != muted
	info.Muted = muted
	if t != nil {
		t.muted.Store(muted)
	}
	p.mu.Unlock()

	if fromServer {
		p.SendMessage(protocol.ServerMute, &protocol.MuteRequest{SID: sid, Muted: muted})
	}
	if t != nil {
		p.applyMuteToSubscribers(t, muted)
	}
	if changed {
		p.room.broadcastParticipantUpdate(p)
	}
	return nil
}

func (p *Participant) applyMuteToSubscribers(t *PublishedTrack, muted bool) {
	if t.receiver == nil {
		return
	}
	for _, d := range t.receiver.DownTracks() {
		d.Forwarder().SetMuted(muted)
	}
	if !muted {
		t.receiver.SendPLI(sfu.MaxLayers - 1)
	}
}

// AudioLevel returns the participant's speaker observer.
func (p *Participant) AudioLevel() *audio.LevelObserver { return p.audioLevel }

// TrackInfo returns a copy of a published track's info.
func (p *Participant) TrackInfo(sid string) *protocol.TrackInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if t := p.published[sid]; t != nil {
		c := *t.info
		return &c
	}
	return nil
}

func (p *Participant) handleTrackSetting(m *protocol.TrackSettingRequest) {
	p.mu.RLock()
	var subs []*SubscribedTrack
	for _, sid := range m.TrackSIDs {
		if st := p.subscribed[sid]; st != nil {
			subs = append(subs, st)
		}
	}
	p.mu.RUnlock()
	for _, st := range subs {
		d := st.downTrack
		d.SetDisabled(m.Disabled)
		if d.Kind() == webrtc.RTPCodecTypeVideo {
			d.SetMaxLayer(layerForSetting(m, st.pub.publisher.TrackInfo(st.trackSID)))
		}
		d.Receiver().UpdateDemand()
		if !m.Disabled {
			d.Receiver().SendPLI(d.Forwarder().TargetLayer())
		}
	}
	p.allocator.Trigger()
}

// layerForSetting maps adaptive-stream preferences to a max spatial layer:
// an explicit quality wins; otherwise the smallest layer covering the rendered size.
func layerForSetting(m *protocol.TrackSettingRequest, info *protocol.TrackInfo) int32 {
	if m.Quality != "" {
		if q := protocol.QualityToLayer(m.Quality); q >= 0 {
			return q
		}
	}
	if (m.Width == 0 && m.Height == 0) || info == nil {
		return sfu.MaxLayers - 1
	}
	want := max(m.Width, m.Height)
	layers := info.Layers
	if len(layers) == 0 {
		w, h := info.Width, info.Height
		layers = []*protocol.SimulcastLayer{
			{Quality: protocol.QualityLow, Width: w / 4, Height: h / 4},
			{Quality: protocol.QualityMedium, Width: w / 2, Height: h / 2},
			{Quality: protocol.QualityHigh, Width: w, Height: h},
		}
	}
	sorted := slices.Clone(layers)
	slices.SortFunc(sorted, func(a, b *protocol.SimulcastLayer) int {
		return int(protocol.QualityToLayer(a.Quality) - protocol.QualityToLayer(b.Quality))
	})
	for _, l := range sorted {
		if max(l.Width, l.Height) >= want {
			return protocol.QualityToLayer(l.Quality)
		}
	}
	return protocol.QualityToLayer(sorted[len(sorted)-1].Quality)
}

func (p *Participant) onStreamStateChange(d *sfu.DownTrack, paused bool) {
	p.mu.RLock()
	st := p.subscribed[d.Receiver().TrackSID()]
	p.mu.RUnlock()
	if st == nil {
		return
	}
	state := protocol.StreamActive
	if paused {
		state = protocol.StreamPaused
	}
	p.SendMessage(protocol.ServerStreamStateUpdate, &protocol.StreamStateUpdate{StreamStates: []*protocol.StreamStateInfo{
		{ParticipantSID: st.publisherSID, TrackSID: st.trackSID, State: state},
	}})
}

// sendSubscribedQuality tells the publisher which simulcast layers are needed (dynacast).
func (p *Participant) sendSubscribedQuality(trackSID string, maxLayer int32) {
	qs := make([]*protocol.SubscribedQuality, 0, sfu.MaxLayers)
	for l := int32(0); l < sfu.MaxLayers; l++ {
		qs = append(qs, &protocol.SubscribedQuality{Quality: protocol.LayerToQuality(l), Enabled: l <= maxLayer})
	}
	p.SendMessage(protocol.ServerSubscribedQualityUpdate, &protocol.SubscribedQualityUpdate{TrackSID: trackSID, SubscribedQualities: qs})
}

// updateSpeakerPriorities raises allocation priority for active speakers' video.
func (p *Participant) updateSpeakerPriorities(active map[string]bool) {
	p.mu.RLock()
	changed := false
	for _, st := range p.subscribed {
		if st.downTrack.Kind() != webrtc.RTPCodecTypeVideo {
			continue
		}
		prio := int32(0)
		switch {
		case st.source == protocol.SourceScreenShare:
			prio = 2
		case active[st.publisherSID]:
			prio = 1
		}
		if st.downTrack.Priority() != prio {
			st.downTrack.SetPriority(prio)
			changed = true
		}
	}
	p.mu.RUnlock()
	if changed {
		p.allocator.Trigger()
	}
}

func (p *Participant) handleUpdateMetadata(m *protocol.UpdateMetadataRequest) {
	p.mu.RLock()
	allowed := p.grants.CanUpdateOwnMetadata
	p.mu.RUnlock()
	if !allowed {
		p.sendRequestResponse(protocol.RequestNotAllowed, "can_update_own_metadata required")
		return
	}
	if err := p.UpdateInfo(m.Name, m.Metadata, m.Attributes); err != nil {
		p.sendRequestResponse(protocol.RequestLimitExceeded, err.Error())
	}
}

// UpdateInfo changes name/metadata/attributes (nil = unchanged) and broadcasts.
// Attribute values that are empty strings delete the key.
func (p *Participant) UpdateInfo(name, metadata *string, attrs map[string]string) error {
	if metadata != nil && len(*metadata) > p.cfg.Limits.MaxMetadataSize {
		return fmt.Errorf("%w: metadata too large", ErrLimitExceeded)
	}
	if name != nil && len(*name) > MaxNameLength {
		return fmt.Errorf("%w: name too long", ErrLimitExceeded)
	}
	p.mu.Lock()
	if name != nil {
		p.name = *name
	}
	if metadata != nil {
		p.metadata = *metadata
	}
	if len(attrs) > 0 {
		next := make(map[string]string, len(p.attributes)+len(attrs))
		for k, v := range p.attributes {
			next[k] = v
		}
		size := 0
		for k, v := range attrs {
			if v == "" {
				delete(next, k)
			} else {
				next[k] = v
			}
		}
		for k, v := range next {
			size += len(k) + len(v)
		}
		if size > p.cfg.Limits.MaxAttributesSize {
			p.mu.Unlock()
			return fmt.Errorf("%w: attributes too large", ErrLimitExceeded)
		}
		p.attributes = next
	}
	p.mu.Unlock()
	p.room.broadcastParticipantUpdate(p)
	return nil
}

// SetPermission replaces runtime permissions; revocations apply immediately.
func (p *Participant) SetPermission(perm *protocol.ParticipantPermission) {
	p.mu.Lock()
	g := p.grants
	g.SetCanPublish(perm.CanPublish)
	g.SetCanSubscribe(perm.CanSubscribe)
	g.SetCanPublishData(perm.CanPublishData)
	g.CanUpdateOwnMetadata = perm.CanUpdateMetadata
	g.Hidden = perm.Hidden
	g.CanPublishSources = nil
	for _, s := range perm.CanPublishSources {
		g.CanPublishSources = append(g.CanPublishSources, string(s))
	}
	var revoke []string
	for sid, t := range p.published {
		if !g.CanPublishSource(string(t.info.Source)) && !(t.info.Source == protocol.SourceUnknown && g.GetCanPublish()) {
			revoke = append(revoke, sid)
		}
	}
	canSub := g.GetCanSubscribe()
	p.mu.Unlock()

	for _, sid := range revoke {
		p.UnpublishTrack(sid)
	}
	if !canSub {
		for _, sid := range p.SubscribedTrackSIDs() {
			p.Unsubscribe(sid)
		}
	}
	p.room.broadcastParticipantUpdate(p)
}

// ---------------- subscriptions ----------------

// Subscribe starts forwarding pub's track to this participant.
func (p *Participant) Subscribe(pubTrack *PublishedTrack) error {
	if p.closed.Load() || pubTrack.receiver == nil {
		return ErrTrackNotFound
	}
	if !p.CanSubscribe() {
		return ErrPermissionDenied
	}
	sid := pubTrack.SID()
	pub := pubTrack.publisher
	if pub == p {
		return nil
	}
	if !pub.AllowsSubscriber(p.identity, sid) {
		p.mu.Lock()
		_, already := p.permDenied[sid]
		p.permDenied[sid] = pubTrack
		p.mu.Unlock()
		if !already {
			p.SendMessage(protocol.ServerSubscriptionPermissionUpdate, &protocol.SubscriptionPermissionUpdate{
				ParticipantSID: pub.SID(), TrackSID: sid, Allowed: false})
		}
		return ErrNotAllowedByPublisher
	}
	p.mu.Lock()
	delete(p.permDenied, sid)
	if _, ok := p.subscribed[sid]; ok {
		p.mu.Unlock()
		return nil
	}
	dt, err := sfu.NewDownTrack(pubTrack.receiver, p.sid, pub.SID()+"|"+sid, p.logger)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	sender, err := p.subscriber.PC().AddTrack(dt.TrackLocal())
	if err != nil {
		p.mu.Unlock()
		return err
	}
	info := pub.TrackInfo(sid)
	st := &SubscribedTrack{trackSID: sid, publisherSID: pub.SID(), pub: pubTrack, downTrack: dt}
	if info != nil {
		st.source = info.Source
		if info.Source == protocol.SourceScreenShare {
			dt.SetPriority(2)
		}
	}
	p.subscribed[sid] = st
	p.mu.Unlock()

	dt.SetSender(sender)
	dt.OnClose(func() { p.onDownTrackClosed(st, sender) })
	if info != nil && info.Muted {
		dt.Forwarder().SetMuted(true)
	}
	pubTrack.receiver.AddDownTrack(dt)
	pubTrack.receiver.UpdateDemand()
	p.allocator.Add(dt)
	p.subscriber.Negotiate(false)
	p.logger.Debug("subscribed", "track", sid, "publisher", pub.Identity())
	return nil
}

// AllowsSubscriber reports whether identity may subscribe to trackSID under
// this participant's subscription_permission.
func (p *Participant) AllowsSubscriber(identity, trackSID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	perm := p.subPerm
	if perm == nil || perm.AllParticipants {
		return true
	}
	for _, tp := range perm.TrackPermissions {
		if tp == nil || tp.ParticipantIdentity != identity {
			continue
		}
		if tp.AllTracks {
			return true
		}
		for _, s := range tp.TrackSIDs {
			if s == trackSID {
				return true
			}
		}
	}
	return false
}

func (p *Participant) setSubscriptionPermission(perm *protocol.SubscriptionPermissionRequest) {
	p.mu.Lock()
	p.subPerm = perm
	p.mu.Unlock()
}

// reevaluatePermission re-checks access to every track of pub after pub changed
// its permissions: revoked subscriptions end, previously denied ones start.
func (p *Participant) reevaluatePermission(pub *Participant) {
	// Snapshot under our lock, check pub's permission outside it: never hold two
	// participants' locks at once.
	p.mu.RLock()
	var subs []*SubscribedTrack
	for _, st := range p.subscribed {
		if st.pub.publisher == pub {
			subs = append(subs, st)
		}
	}
	var retry []*PublishedTrack
	for _, t := range p.permDenied {
		if t.publisher == pub {
			retry = append(retry, t)
		}
	}
	p.mu.RUnlock()

	for _, st := range subs {
		if pub.AllowsSubscriber(p.identity, st.trackSID) {
			continue
		}
		p.mu.Lock()
		p.permDenied[st.trackSID] = st.pub
		p.mu.Unlock()
		st.downTrack.Close()
		p.SendMessage(protocol.ServerSubscriptionPermissionUpdate, &protocol.SubscriptionPermissionUpdate{
			ParticipantSID: pub.SID(), TrackSID: st.trackSID, Allowed: false})
	}
	for _, t := range retry {
		if !pub.AllowsSubscriber(p.identity, t.SID()) {
			continue
		}
		if pub.TrackInfo(t.SID()) == nil { // unpublished meanwhile
			p.mu.Lock()
			delete(p.permDenied, t.SID())
			p.mu.Unlock()
			continue
		}
		p.SendMessage(protocol.ServerSubscriptionPermissionUpdate, &protocol.SubscriptionPermissionUpdate{
			ParticipantSID: pub.SID(), TrackSID: t.SID(), Allowed: true})
		if err := p.Subscribe(t); err != nil {
			p.logger.Debug("subscribe after permission grant failed", "track", t.SID(), "error", err)
		}
	}
}

// forgetDenied drops a pending denied subscription and a wanted pending
// track (track unpublished or subscriber no longer wants it).
func (p *Participant) forgetDenied(trackSID string) {
	p.mu.Lock()
	delete(p.permDenied, trackSID)
	delete(p.wanted, trackSID)
	p.mu.Unlock()
}

// HasPendingTrack reports whether trackSID was announced (add_track) but its
// media hasn't arrived yet.
func (p *Participant) HasPendingTrack(trackSID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, info := range p.pendingInfo {
		if info.SID == trackSID {
			return true
		}
	}
	return false
}

// want remembers a subscription to a pending track.
func (p *Participant) want(trackSID string) {
	p.mu.Lock()
	p.wanted[trackSID] = true
	p.mu.Unlock()
}

// takeWanted reports (and forgets) whether p asked for trackSID while it was pending.
func (p *Participant) takeWanted(trackSID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ok := p.wanted[trackSID]
	delete(p.wanted, trackSID)
	return ok
}

// Unsubscribe stops forwarding a track.
func (p *Participant) Unsubscribe(trackSID string) {
	p.forgetDenied(trackSID)
	p.mu.RLock()
	st := p.subscribed[trackSID]
	p.mu.RUnlock()
	if st != nil {
		st.downTrack.Close()
	}
}

func (p *Participant) onDownTrackClosed(st *SubscribedTrack, sender *webrtc.RTPSender) {
	p.mu.Lock()
	if cur := p.subscribed[st.trackSID]; cur == st {
		delete(p.subscribed, st.trackSID)
	}
	p.mu.Unlock()
	p.allocator.Remove(st.downTrack)
	st.downTrack.Receiver().UpdateDemand()
	if p.closed.Load() {
		return
	}
	if err := p.subscriber.PC().RemoveTrack(sender); err != nil {
		p.logger.Debug("remove track failed", "track", st.trackSID, "error", err)
	}
	p.subscriber.Negotiate(false)
}

// ---------------- data ----------------

func (p *Participant) onPublisherDataChannel(dc *webrtc.DataChannel) {
	reliable := dc.Label() == protocol.DataChannelReliable
	if !reliable && dc.Label() != protocol.DataChannelLossy {
		p.logger.Debug("ignoring unknown data channel", "label", dc.Label())
		return
	}
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		p.room.handleData(p, reliable, msg.Data)
	})
}

// SendData delivers an encoded data packet over the subscriber data channel.
func (p *Participant) SendData(reliable bool, data []byte) {
	dc := p.subLossy
	if reliable {
		dc = p.subReliable
	}
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	if err := dc.Send(data); err != nil {
		p.logger.Debug("data send failed", "error", err)
	}
}

// CanPublishData reports the can_publish_data permission.
func (p *Participant) CanPublishData() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.grants.GetCanPublishData()
}

// ---------------- lifecycle ----------------

func (p *Participant) onConnectionState(s webrtc.PeerConnectionState) {
	switch s {
	case webrtc.PeerConnectionStateConnected:
		p.connectedOnce.Do(func() {
			if p.setState(protocol.StateActive) {
				p.room.broadcastParticipantUpdate(p)
			}
		})
	case webrtc.PeerConnectionStateFailed:
		if !p.closed.Load() {
			p.logger.Info("peer connection failed")
			p.SendMessage(protocol.ServerLeave, &protocol.LeaveRequest{Reason: protocol.ReasonStateMismatch, Action: protocol.ActionReconnect, CanReconnect: true})
			p.room.RemoveParticipant(p.identity, p.sid, protocol.ReasonStateMismatch)
		}
	}
}

// start sends the join response and kicks off subscriber negotiation.
func (p *Participant) start(join *protocol.JoinResponse) {
	p.setState(protocol.StateJoined)
	join.Participant = p.ToProto()
	p.sendJoin(join)
	p.subscriber.Negotiate(false)
}

// sendJoin sends the join response, then any messages that arrived earlier.
func (p *Participant) sendJoin(join *protocol.JoinResponse) {
	p.startMu.Lock()
	defer p.startMu.Unlock()
	p.send(protocol.ServerJoin, join)
	for _, m := range p.early {
		p.send(m.t, m.payload)
	}
	p.early, p.started = nil, true
}

// Close tears the participant down. Called by the Room (use Room.RemoveParticipant).
func (p *Participant) Close(reason protocol.DisconnectReason, sendLeave bool) {
	p.closeOnce.Do(func() {
		if sendLeave {
			action := protocol.ActionDisconnect
			if reason == protocol.ReasonServerShutdown {
				action = protocol.ActionReconnect
			}
			_ = p.sink.Load().s.Send(protocol.ServerLeave, &protocol.LeaveRequest{Reason: reason, Action: action})
		}
		p.closed.Store(true)
		p.mu.Lock()
		p.state = protocol.StateDisconnected
		pubs := make([]*PublishedTrack, 0, len(p.published))
		for _, t := range p.published {
			pubs = append(pubs, t)
		}
		subs := make([]*SubscribedTrack, 0, len(p.subscribed))
		for _, s := range p.subscribed {
			subs = append(subs, s)
		}
		p.published = map[string]*PublishedTrack{}
		p.publishedCID = map[string]*PublishedTrack{}
		p.subscribed = map[string]*SubscribedTrack{}
		p.mu.Unlock()

		for _, s := range subs {
			s.downTrack.Close()
		}
		for _, t := range pubs {
			if t.receiver != nil {
				t.receiver.Close()
			}
		}
		p.allocator.Close()
		p.closeTransports()
		p.sink.Load().s.Close()
		close(p.done)
		p.logger.Info("participant closed", "reason", reason)
	})
}

func (p *Participant) closeTransports() {
	p.publisher.Close()
	p.subscriber.Close()
}
