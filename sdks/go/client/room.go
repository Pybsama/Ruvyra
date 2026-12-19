// Package client is a Go room client for Ruvyra. It speaks the signaling protocol
// (Architecture §5) over WebSocket and runs two Pion PeerConnections (publisher +
// subscriber). It is used by agents, egress workers, the CLI load tester and tests.
package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

// ErrDisconnected is returned when the room connection is gone.
var ErrDisconnected = errors.New("client: disconnected")

// TrackSubscribedFunc is called when a remote track starts arriving.
type TrackSubscribedFunc func(track *webrtc.TrackRemote, info *protocol.TrackInfo, participant *protocol.ParticipantInfo)

// Callbacks receive room events. All are optional and may be called from internal goroutines.
type Callbacks struct {
	OnTrackSubscribed    TrackSubscribedFunc
	OnDataReceived       func(pkt *protocol.DataPacket)
	OnParticipantUpdate  func(p *protocol.ParticipantInfo)
	OnParticipantLeft    func(p *protocol.ParticipantInfo)
	OnSpeakersChanged    func(speakers []*protocol.SpeakerInfo)
	OnRoomUpdate         func(room *protocol.Room)
	OnMuteRequested      func(trackSID string, muted bool)
	OnStreamStateChanged func(s *protocol.StreamStateInfo)
	OnQualityUpdate      func(u *protocol.SubscribedQualityUpdate)
	// OnSubscriptionPermission fires when a publisher allows or denies us a track.
	OnSubscriptionPermission func(u *protocol.SubscriptionPermissionUpdate)
	// OnTokenRefreshed fires when the server issues a fresh token (used for resume).
	OnTokenRefreshed func(token string)
	OnDisconnected   func(reason protocol.DisconnectReason)
	// OnMessage sees every server message (after internal handling).
	OnMessage func(t protocol.MessageType, payload any)
}

// ConnectOptions configures Connect.
type ConnectOptions struct {
	AutoSubscribe bool // default true via DefaultConnectOptions
	Callbacks     Callbacks
	Logger        *slog.Logger
	// API overrides the Pion API (custom codecs/interceptors).
	API *webrtc.API
	// SDK identifies the client (query param).
	SDK string
	// ForceRelay only uses TURN relay candidates (testing restrictive networks).
	ForceRelay bool
}

// DefaultConnectOptions returns options with auto-subscribe enabled.
func DefaultConnectOptions() ConnectOptions { return ConnectOptions{AutoSubscribe: true} }

// Room is a connection to a Ruvyra room.
type Room struct {
	opts       ConnectOptions
	logger     *slog.Logger
	serverURL  string
	token      string
	connMu     sync.RWMutex
	conn       *websocket.Conn
	restartICE atomic.Bool
	subDCs     sync.Map // label → *webrtc.DataChannel (server-created, receive side)
	closing    atomic.Bool
	ctx        context.Context
	cancel     context.CancelFunc

	publisher  *webrtc.PeerConnection
	subscriber *webrtc.PeerConnection
	pubReliable,
	pubLossy *webrtc.DataChannel

	writeMu sync.Mutex

	mu             sync.RWMutex
	join           *protocol.JoinResponse
	local          *protocol.ParticipantInfo
	remotes        map[string]*protocol.ParticipantInfo // sid → info
	pendingPublish map[string]chan *protocol.TrackInfo  // cid → ack
	pubCandidates  []webrtc.ICECandidateInit
	subCandidates  []webrtc.ICECandidateInit
	pendingTracks  map[string]*webrtc.TrackRemote // track sid → track waiting for participant info
	left           map[string]uint32              // sid → version of its disconnected info

	negMu      sync.Mutex
	negWaiting bool
	negPending bool

	closeOnce sync.Once
	done      chan struct{}
}

// Connect joins a room. serverURL is ws(s)://host:port (or http(s), converted).
func Connect(ctx context.Context, serverURL, token string, opts ConnectOptions) (*Room, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SDK == "" {
		opts.SDK = "go"
	}
	u, err := signalURL(serverURL, opts)
	if err != nil {
		return nil, err
	}
	conn, resp, err := websocket.Dial(ctx, u, authHeader(token))
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("client: connect failed (%s): %w", resp.Status, err)
		}
		return nil, fmt.Errorf("client: connect failed: %w", err)
	}
	conn.SetReadLimit(1 << 20)

	rctx, cancel := context.WithCancel(context.Background())
	r := &Room{
		opts:           opts,
		logger:         opts.Logger,
		serverURL:      serverURL,
		token:          token,
		conn:           conn,
		ctx:            rctx,
		cancel:         cancel,
		remotes:        map[string]*protocol.ParticipantInfo{},
		left:           map[string]uint32{},
		pendingPublish: map[string]chan *protocol.TrackInfo{},
		pendingTracks:  map[string]*webrtc.TrackRemote{},
		done:           make(chan struct{}),
	}

	// First message must be join.
	_, data, err := conn.Read(ctx)
	if err != nil {
		cancel()
		_ = conn.CloseNow()
		return nil, fmt.Errorf("client: waiting for join: %w", err)
	}
	mt, payload, err := protocol.DecodeServerMessage(data)
	if err != nil {
		cancel()
		_ = conn.CloseNow()
		return nil, err
	}
	if mt != protocol.ServerJoin {
		cancel()
		_ = conn.CloseNow()
		if lv, ok := payload.(*protocol.LeaveRequest); ok {
			return nil, fmt.Errorf("client: join refused: %s", lv.Reason)
		}
		return nil, fmt.Errorf("client: expected join, got %s", mt)
	}
	join := payload.(*protocol.JoinResponse)
	r.join = join
	r.local = join.Participant
	for _, p := range join.OtherParticipants {
		r.storeRemoteLocked(p)
	}

	if err := r.setupPeerConnections(); err != nil {
		r.Disconnect()
		return nil, err
	}
	go r.readLoop()
	go r.pingLoop(time.Duration(join.PingInterval) * time.Second)
	return r, nil
}

// authHeader carries the token in a header rather than the URL: dial errors
// quote the URL, and callers log errors (Security.md §5).
func authHeader(token string) *websocket.DialOptions {
	return &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}
}

func signalURL(serverURL string, opts ConnectOptions) (string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("client: unsupported url scheme %q", u.Scheme)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/rtc"
	q := u.Query()
	q.Set("protocol", fmt.Sprint(version.ProtocolVersion))
	q.Set("sdk", opts.SDK)
	q.Set("version", version.Version)
	if opts.AutoSubscribe {
		q.Set("auto_subscribe", "1")
	} else {
		q.Set("auto_subscribe", "0")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// NewDefaultAPI returns a Pion API with default codecs and interceptors.
func NewDefaultAPI() (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	if err := me.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: "urn:ietf:params:rtp-hdrext:ssrc-audio-level"}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return nil, err
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir)), nil
}

func (r *Room) setupPeerConnections() error {
	api := r.opts.API
	if api == nil {
		var err error
		if api, err = NewDefaultAPI(); err != nil {
			return err
		}
	}
	cfg := webrtc.Configuration{}
	if r.opts.ForceRelay {
		cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	for _, s := range r.join.ICEServers {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	var err error
	if r.publisher, err = api.NewPeerConnection(cfg); err != nil {
		return err
	}
	if r.subscriber, err = api.NewPeerConnection(cfg); err != nil {
		return err
	}

	r.publisher.OnICECandidate(func(c *webrtc.ICECandidate) { r.sendCandidate(c, protocol.TargetPublisher) })
	r.subscriber.OnICECandidate(func(c *webrtc.ICECandidate) { r.sendCandidate(c, protocol.TargetSubscriber) })
	r.publisher.OnNegotiationNeeded(r.negotiate)
	r.subscriber.OnTrack(r.onTrack)
	r.subscriber.OnDataChannel(func(dc *webrtc.DataChannel) {
		r.subDCs.Store(dc.Label(), dc)
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			pkt, err := protocol.UnmarshalDataPacket(m.Data)
			if err != nil {
				r.logger.Debug("bad data packet", "error", err)
				return
			}
			if cb := r.opts.Callbacks.OnDataReceived; cb != nil {
				cb(pkt)
			}
		})
	})

	ordered := false
	var zero uint16
	if r.pubReliable, err = r.publisher.CreateDataChannel(protocol.DataChannelReliable, nil); err != nil {
		return err
	}
	if r.pubLossy, err = r.publisher.CreateDataChannel(protocol.DataChannelLossy, &webrtc.DataChannelInit{Ordered: &ordered, MaxRetransmits: &zero}); err != nil {
		return err
	}
	return nil
}

func (r *Room) sendCandidate(c *webrtc.ICECandidate, target protocol.SignalTarget) {
	if c == nil {
		return
	}
	j := c.ToJSON()
	_ = r.send(protocol.ClientTrickle, &protocol.TrickleRequest{
		Candidate: protocol.ICECandidate{Candidate: j.Candidate, SDPMid: j.SDPMid, SDPMLineIndex: j.SDPMLineIndex, UsernameFragment: j.UsernameFragment},
		Target:    target,
	})
}

// negotiate sends a publisher offer, one at a time.
func (r *Room) negotiate() {
	r.negMu.Lock()
	if r.negWaiting {
		r.negPending = true
		r.negMu.Unlock()
		return
	}
	r.negWaiting = true
	r.negMu.Unlock()

	offer, err := r.publisher.CreateOffer(&webrtc.OfferOptions{ICERestart: r.restartICE.Swap(false)})
	if err == nil {
		err = r.publisher.SetLocalDescription(offer)
	}
	if err != nil {
		r.logger.Warn("publisher offer failed", "error", err)
		r.negMu.Lock()
		r.negWaiting = false
		r.negMu.Unlock()
		return
	}
	_ = r.send(protocol.ClientOffer, &protocol.SessionDescription{Type: "offer", SDP: offer.SDP})
}

func (r *Room) send(t protocol.MessageType, payload any) error {
	b, err := protocol.Encode(t, payload)
	if err != nil {
		return err
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	return r.currentConn().Write(ctx, websocket.MessageText, b)
}

// Send sends an arbitrary client message (advanced use).
func (r *Room) Send(t protocol.MessageType, payload any) error { return r.send(t, payload) }

func (r *Room) pingLoop(interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-t.C:
			_ = r.send(protocol.ClientPing, &protocol.Ping{Timestamp: time.Now().UnixMilli()})
		}
	}
}

func (r *Room) currentConn() *websocket.Conn {
	r.connMu.RLock()
	defer r.connMu.RUnlock()
	return r.conn
}

// resumeWindow matches the server's rtc.ResumeWindow.
const resumeWindow = 15 * time.Second

func (r *Room) readLoop() {
	reason := protocol.ReasonSignalClose
	defer func() { r.close(reason) }()
	for {
		_, data, err := r.currentConn().Read(r.ctx)
		if err != nil {
			if r.closing.Load() || r.ctx.Err() != nil {
				return
			}
			if !r.resume() {
				reason = protocol.ReasonStateMismatch
				return
			}
			continue
		}
		mt, payload, err := protocol.DecodeServerMessage(data)
		if err != nil {
			r.logger.Debug("bad server message", "error", err)
			continue
		}
		if lv, ok := payload.(*protocol.LeaveRequest); ok && mt == protocol.ServerLeave {
			reason = lv.Reason
			r.handleMessage(mt, payload)
			return
		}
		r.handleMessage(mt, payload)
	}
}

// resume reattaches to the same participant after the signal connection dropped
// (Architecture §3.8): reconnect=1&sid=..., then ICE restart on the publisher.
func (r *Room) resume() bool {
	sid := r.LocalParticipant().SID
	deadline := time.Now().Add(resumeWindow)
	backoff := 200 * time.Millisecond
	for time.Now().Before(deadline) {
		if r.ctx.Err() != nil {
			return false
		}
		u, err := signalURL(r.serverURL, r.opts)
		if err != nil {
			return false
		}
		u += "&reconnect=1&sid=" + url.QueryEscape(sid)
		ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
		conn, _, err := websocket.Dial(ctx, u, authHeader(r.currentToken()))
		if err == nil {
			conn.SetReadLimit(1 << 20)
			_, data, rerr := conn.Read(ctx)
			cancel()
			if rerr == nil {
				mt, payload, derr := protocol.DecodeServerMessage(data)
				if derr == nil && mt == protocol.ServerJoin {
					join := payload.(*protocol.JoinResponse)
					if join.Participant == nil || join.Participant.SID != sid {
						// The server did a full join: our session is gone.
						_ = conn.Close(websocket.StatusNormalClosure, "")
						return false
					}
					r.connMu.Lock()
					old := r.conn
					r.conn = conn
					r.connMu.Unlock()
					_ = old.CloseNow()
					r.mu.Lock()
					r.join = join
					if isNewer(r.local, join.Participant) {
						r.local = join.Participant
					}
					for _, p := range join.OtherParticipants {
						r.storeRemoteLocked(p)
					}
					r.mu.Unlock()
					r.negMu.Lock()
					r.negWaiting = false
					r.negMu.Unlock()
					// Re-offer (an offer may have been lost with the socket); restart
					// ICE only if the media path is unhealthy.
					switch r.publisher.ICEConnectionState() {
					case webrtc.ICEConnectionStateConnected, webrtc.ICEConnectionStateCompleted:
					default:
						r.restartICE.Store(true)
					}
					go r.negotiate()
					r.logger.Info("signal connection resumed", "sid", sid)
					return true
				}
			}
			_ = conn.CloseNow()
		} else {
			cancel()
		}
		time.Sleep(backoff)
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
	return false
}

// SimulateSignalDrop closes the signal connection without leaving (testing).
func (r *Room) SimulateSignalDrop() { _ = r.currentConn().CloseNow() }

func (r *Room) handleMessage(mt protocol.MessageType, payload any) {
	switch m := payload.(type) {
	case *protocol.SessionDescription:
		if mt == protocol.ServerAnswer {
			r.handleAnswer(m)
		} else {
			r.handleOffer(m)
		}
	case *protocol.TrickleRequest:
		r.handleTrickle(m)
	case *protocol.TrackPublishedResponse:
		r.mu.Lock()
		ch := r.pendingPublish[m.CID]
		delete(r.pendingPublish, m.CID)
		r.mu.Unlock()
		if ch != nil {
			ch <- m.Track
		}
	case *protocol.ParticipantUpdate:
		r.handleParticipantUpdate(m)
	case *protocol.SpeakersChanged:
		if cb := r.opts.Callbacks.OnSpeakersChanged; cb != nil {
			cb(m.Speakers)
		}
	case *protocol.RoomUpdate:
		if cb := r.opts.Callbacks.OnRoomUpdate; cb != nil {
			cb(m.Room)
		}
	case *protocol.MuteRequest:
		if cb := r.opts.Callbacks.OnMuteRequested; cb != nil {
			cb(m.SID, m.Muted)
		}
	case *protocol.StreamStateUpdate:
		if cb := r.opts.Callbacks.OnStreamStateChanged; cb != nil {
			for _, s := range m.StreamStates {
				cb(s)
			}
		}
	case *protocol.SubscribedQualityUpdate:
		if cb := r.opts.Callbacks.OnQualityUpdate; cb != nil {
			cb(m)
		}
	case *protocol.SubscriptionPermissionUpdate:
		if cb := r.opts.Callbacks.OnSubscriptionPermission; cb != nil {
			cb(m)
		}
	case *protocol.RefreshToken:
		r.connMu.Lock()
		r.token = m.Token
		r.connMu.Unlock()
		if cb := r.opts.Callbacks.OnTokenRefreshed; cb != nil {
			cb(m.Token)
		}
	}
	if cb := r.opts.Callbacks.OnMessage; cb != nil {
		cb(mt, payload)
	}
}

func (r *Room) handleAnswer(m *protocol.SessionDescription) {
	if err := r.publisher.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.SDP}); err != nil {
		r.logger.Warn("set publisher answer failed", "error", err)
	}
	r.mu.Lock()
	cands := r.pubCandidates
	r.pubCandidates = nil
	r.mu.Unlock()
	for _, c := range cands {
		_ = r.publisher.AddICECandidate(c)
	}
	r.negMu.Lock()
	r.negWaiting = false
	again := r.negPending
	r.negPending = false
	r.negMu.Unlock()
	if again {
		go r.negotiate()
	}
}

func (r *Room) handleOffer(m *protocol.SessionDescription) {
	if err := r.subscriber.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: m.SDP}); err != nil {
		r.logger.Warn("set subscriber offer failed", "error", err)
		return
	}
	r.mu.Lock()
	cands := r.subCandidates
	r.subCandidates = nil
	r.mu.Unlock()
	for _, c := range cands {
		_ = r.subscriber.AddICECandidate(c)
	}
	answer, err := r.subscriber.CreateAnswer(nil)
	if err == nil {
		err = r.subscriber.SetLocalDescription(answer)
	}
	if err != nil {
		r.logger.Warn("subscriber answer failed", "error", err)
		return
	}
	_ = r.send(protocol.ClientAnswer, &protocol.SessionDescription{Type: "answer", SDP: answer.SDP})
}

func (r *Room) handleTrickle(m *protocol.TrickleRequest) {
	c := webrtc.ICECandidateInit{Candidate: m.Candidate.Candidate, SDPMid: m.Candidate.SDPMid, SDPMLineIndex: m.Candidate.SDPMLineIndex, UsernameFragment: m.Candidate.UsernameFragment}
	pc := r.publisher
	if m.Target == protocol.TargetSubscriber {
		pc = r.subscriber
	}
	r.mu.Lock()
	if pc.RemoteDescription() == nil {
		if m.Target == protocol.TargetSubscriber {
			r.subCandidates = append(r.subCandidates, c)
		} else {
			r.pubCandidates = append(r.pubCandidates, c)
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	_ = pc.AddICECandidate(c)
}

func (r *Room) handleParticipantUpdate(m *protocol.ParticipantUpdate) {
	for _, p := range m.Participants {
		r.mu.Lock()
		if r.local != nil && p.SID == r.local.SID {
			if isNewer(r.local, p) {
				r.local = p
			}
			r.mu.Unlock()
			continue
		}
		if !r.storeRemoteLocked(p) {
			r.mu.Unlock() // stale snapshot, overtaken by a newer one
			continue
		}
		if p.State == protocol.StateDisconnected {
			delete(r.remotes, p.SID)
			r.mu.Unlock()
			if cb := r.opts.Callbacks.OnParticipantLeft; cb != nil {
				cb(p)
			}
			continue
		}
		// Deliver tracks that arrived before their participant info.
		var ready []*webrtc.TrackRemote
		for _, ti := range p.Tracks {
			if tr := r.pendingTracks[ti.SID]; tr != nil {
				ready = append(ready, tr)
				delete(r.pendingTracks, ti.SID)
			}
		}
		r.mu.Unlock()
		if cb := r.opts.Callbacks.OnParticipantUpdate; cb != nil {
			cb(p)
		}
		for _, tr := range ready {
			r.deliverTrack(tr)
		}
	}
}

// isNewer reports whether next may replace cur. Snapshots can arrive out
// of order (the server sends them from different goroutines), so an info
// older than the one held is dropped. Version 0 means a server that
// doesn't send versions: always accept.
func isNewer(cur, next *protocol.ParticipantInfo) bool {
	return cur == nil || next.Version == 0 || next.Version >= cur.Version
}

// storeRemoteLocked records p unless it is stale, and reports whether it
// was accepted. A participant that left keeps a tombstone so a late
// snapshot can't bring it back. r.mu must be held.
func (r *Room) storeRemoteLocked(p *protocol.ParticipantInfo) bool {
	if v, gone := r.left[p.SID]; gone && (p.Version == 0 || p.Version <= v) {
		return false
	}
	if !isNewer(r.remotes[p.SID], p) {
		return false
	}
	if p.State == protocol.StateDisconnected {
		r.left[p.SID] = p.Version
		return true
	}
	r.remotes[p.SID] = p
	return true
}

// onTrack delivers a subscribed track, or parks it until the participant
// update that describes it arrives. The lookup and the parking happen under
// one lock: handleParticipantUpdate checks pendingTracks under the same lock,
// so a track can't slip between a failed lookup and being parked (it used to
// stay pending forever when the update landed in that gap).
func (r *Room) onTrack(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
	r.mu.Lock()
	p, info := r.resolveTrackLocked(track)
	if p == nil {
		r.pendingTracks[trackSID(track)] = track
	}
	r.mu.Unlock()
	if p != nil {
		r.fireTrackSubscribed(track, info, p)
	}
}

// trackSID is the server track SID from the msid "<participant_sid>|<track_sid>".
func trackSID(track *webrtc.TrackRemote) string {
	if _, tSID, ok := strings.Cut(track.StreamID(), "|"); ok && tSID != "" {
		return tSID
	}
	return track.ID()
}

// resolveTrackLocked finds the participant and track info for track. r.mu must be held.
func (r *Room) resolveTrackLocked(track *webrtc.TrackRemote) (*protocol.ParticipantInfo, *protocol.TrackInfo) {
	pSID, _, _ := strings.Cut(track.StreamID(), "|")
	p := r.remotes[pSID]
	if p == nil {
		return nil, nil
	}
	tSID := trackSID(track)
	for _, t := range p.Tracks {
		if t.SID == tSID {
			return p, t
		}
	}
	return nil, nil
}

func (r *Room) fireTrackSubscribed(track *webrtc.TrackRemote, info *protocol.TrackInfo, p *protocol.ParticipantInfo) {
	if cb := r.opts.Callbacks.OnTrackSubscribed; cb != nil {
		go cb(track, info, p)
	}
}

// deliverTrack resolves participant/track info from the msid and fires the callback.
func (r *Room) deliverTrack(track *webrtc.TrackRemote) bool {
	r.mu.RLock()
	p, info := r.resolveTrackLocked(track)
	r.mu.RUnlock()
	if p == nil {
		return false
	}
	r.fireTrackSubscribed(track, info, p)
	return true
}

// RequestKeyFrame asks the publisher of a subscribed video track for a
// keyframe (an RTCP PLI the server forwards), e.g. when a recorder starts.
func (r *Room) RequestKeyFrame(track *webrtc.TrackRemote) error {
	return r.subscriber.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}})
}

// LocalParticipant returns the latest info about ourselves.
func (r *Room) LocalParticipant() *protocol.ParticipantInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.local
}

// RemoteParticipants returns known remote participants.
func (r *Room) RemoteParticipants() []*protocol.ParticipantInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*protocol.ParticipantInfo, 0, len(r.remotes))
	for _, p := range r.remotes {
		out = append(out, p)
	}
	return out
}

// RoomInfo returns the room info from the join response.
func (r *Room) RoomInfo() *protocol.Room { return r.join.Room }

// JoinResponse returns the raw join response.
func (r *Room) JoinResponse() *protocol.JoinResponse { return r.join }

// PublishOptions describes a track to publish.
type PublishOptions struct {
	Name       string
	Source     protocol.TrackSource
	Width      uint32
	Height     uint32
	Encryption protocol.Encryption
	Muted      bool
}

// PublishTrack announces and publishes a local track. It returns once the server acks.
func (r *Room) PublishTrack(ctx context.Context, track webrtc.TrackLocal, o PublishOptions) (*protocol.TrackInfo, *webrtc.RTPSender, error) {
	kind := protocol.TrackTypeAudio
	if track.Kind() == webrtc.RTPCodecTypeVideo {
		kind = protocol.TrackTypeVideo
	}
	if o.Source == "" {
		if kind == protocol.TrackTypeAudio {
			o.Source = protocol.SourceMicrophone
		} else {
			o.Source = protocol.SourceCamera
		}
	}
	cid := track.ID()
	ack := make(chan *protocol.TrackInfo, 1)
	r.mu.Lock()
	r.pendingPublish[cid] = ack
	r.mu.Unlock()
	if err := r.send(protocol.ClientAddTrack, &protocol.AddTrackRequest{
		CID: cid, Name: o.Name, Type: kind, Source: o.Source, Width: o.Width, Height: o.Height, Encryption: o.Encryption, Muted: o.Muted,
	}); err != nil {
		return nil, nil, err
	}
	var info *protocol.TrackInfo
	select {
	case info = <-ack:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-r.done:
		return nil, nil, ErrDisconnected
	}
	sender, err := r.publisher.AddTrack(track)
	if err != nil {
		return nil, nil, err
	}
	// Drain RTCP so interceptors (NACK, reports) work.
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	return info, sender, nil
}

// PublishSimulcastTrack publishes up to three encodings of one video track. Each
// layer track must share the same ID/StreamID and carry its RID ("q", "h", "f"),
// ordered low → high. specs describe each layer's quality and size.
func (r *Room) PublishSimulcastTrack(ctx context.Context, layers []*webrtc.TrackLocalStaticRTP, specs []*protocol.SimulcastLayer, o PublishOptions) (*protocol.TrackInfo, *webrtc.RTPSender, error) {
	if len(layers) == 0 || len(layers) != len(specs) {
		return nil, nil, errors.New("client: layers and specs must be non-empty and the same length")
	}
	if o.Source == "" {
		o.Source = protocol.SourceCamera
	}
	cid := layers[0].ID()
	ack := make(chan *protocol.TrackInfo, 1)
	r.mu.Lock()
	r.pendingPublish[cid] = ack
	r.mu.Unlock()
	if err := r.send(protocol.ClientAddTrack, &protocol.AddTrackRequest{
		CID: cid, Name: o.Name, Type: protocol.TrackTypeVideo, Source: o.Source, Width: o.Width, Height: o.Height,
		Encryption: o.Encryption, Layers: specs,
	}); err != nil {
		return nil, nil, err
	}
	var info *protocol.TrackInfo
	select {
	case info = <-ack:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-r.done:
		return nil, nil, ErrDisconnected
	}
	tr, err := r.publisher.AddTransceiverFromTrack(layers[0], webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		return nil, nil, err
	}
	sender := tr.Sender()
	for _, l := range layers[1:] {
		if err := sender.AddEncoding(l); err != nil {
			return nil, nil, err
		}
	}
	for _, l := range layers {
		rid := l.RID()
		go func() {
			for {
				if _, _, err := sender.ReadSimulcastRTCP(rid); err != nil {
					return
				}
			}
		}()
	}
	return info, sender, nil
}

// SimulcastHeaderInfo returns what a Pion-based simulcast sender must put on every
// packet so the server can identify layers: the negotiated mid and the extension IDs
// for sdes:mid and sdes:rtp-stream-id. Browsers do this automatically; Pion senders
// must call rtp.Header.SetExtension themselves. ok is false until negotiated.
func (r *Room) SimulcastHeaderInfo(sender *webrtc.RTPSender) (mid string, midExtID, ridExtID uint8, ok bool) {
	for _, tr := range r.publisher.GetTransceivers() {
		if tr.Sender() == sender {
			mid = tr.Mid()
		}
	}
	for _, e := range sender.GetParameters().HeaderExtensions {
		switch e.URI {
		case "urn:ietf:params:rtp-hdrext:sdes:mid":
			midExtID = uint8(e.ID)
		case "urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id":
			ridExtID = uint8(e.ID)
		}
	}
	return mid, midExtID, ridExtID, mid != "" && midExtID != 0 && ridExtID != 0
}

// SetTrackSettings sends adaptive-stream preferences for subscribed tracks.
func (r *Room) SetTrackSettings(s *protocol.TrackSettingRequest) error {
	return r.send(protocol.ClientTrackSetting, s)
}

// SetTrackMuted mutes/unmutes a published track.
func (r *Room) SetTrackMuted(trackSID string, muted bool) error {
	return r.send(protocol.ClientMute, &protocol.MuteRequest{SID: trackSID, Muted: muted})
}

// DataOptions configures PublishData.
type DataOptions struct {
	Kind                  protocol.DataPacketKind // default user
	Topic                 string
	DestinationIdentities []string
	Reliable              bool
}

// PublishData sends a data packet to the room.
func (r *Room) PublishData(payload []byte, o DataOptions) error {
	if o.Kind == 0 {
		o.Kind = protocol.DataKindUser
	}
	b, err := protocol.MarshalDataPacket(&protocol.DataPacket{
		Kind:    o.Kind,
		Header:  protocol.DataHeader{Topic: o.Topic, DestinationIdentities: o.DestinationIdentities, Timestamp: time.Now().UnixMilli()},
		Payload: payload,
	})
	if err != nil {
		return err
	}
	dc := r.pubLossy
	if o.Reliable {
		dc = r.pubReliable
	}
	if dc.ReadyState() != webrtc.DataChannelStateOpen {
		return errors.New("client: data channel not open")
	}
	return dc.Send(b)
}

// WaitDataReady blocks until data can flow both ways: our publisher channels and
// the server-created subscriber channels are open.
func (r *Room) WaitDataReady(ctx context.Context) error {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		if r.pubReliable.ReadyState() == webrtc.DataChannelStateOpen && r.pubLossy.ReadyState() == webrtc.DataChannelStateOpen &&
			r.subDCOpen(protocol.DataChannelReliable) && r.subDCOpen(protocol.DataChannelLossy) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.done:
			return ErrDisconnected
		case <-t.C:
		}
	}
}

func (r *Room) subDCOpen(label string) bool {
	v, ok := r.subDCs.Load(label)
	return ok && v.(*webrtc.DataChannel).ReadyState() == webrtc.DataChannelStateOpen
}

// UpdateMetadata updates our own name/metadata/attributes (needs can_update_own_metadata).
func (r *Room) UpdateMetadata(name, metadata *string, attrs map[string]string) error {
	return r.send(protocol.ClientUpdateMetadata, &protocol.UpdateMetadataRequest{Name: name, Metadata: metadata, Attributes: attrs})
}

// SetSubscriptionPermission controls who may subscribe to our tracks. With
// allParticipants false, only the listed permissions apply (empty = nobody).
func (r *Room) SetSubscriptionPermission(allParticipants bool, perms ...*protocol.TrackPermission) error {
	return r.send(protocol.ClientSubscriptionPermission, &protocol.SubscriptionPermissionRequest{
		AllParticipants: allParticipants, TrackPermissions: perms})
}

// Token returns the most recent access token (updated by refresh_token).
func (r *Room) Token() string { return r.currentToken() }

func (r *Room) currentToken() string {
	r.connMu.RLock()
	defer r.connMu.RUnlock()
	return r.token
}

// SetSubscribed manually (un)subscribes tracks.
func (r *Room) SetSubscribed(trackSIDs []string, subscribe bool) error {
	return r.send(protocol.ClientSubscription, &protocol.SubscriptionRequest{TrackSIDs: trackSIDs, Subscribe: subscribe})
}

// Done is closed when the room disconnects.
func (r *Room) Done() <-chan struct{} { return r.done }

// Disconnect leaves the room.
func (r *Room) Disconnect() {
	r.closing.Store(true)
	_ = r.send(protocol.ClientLeave, &protocol.LeaveRequest{Reason: protocol.ReasonClientInitiated})
	r.close(protocol.ReasonClientInitiated)
}

func (r *Room) close(reason protocol.DisconnectReason) {
	r.closeOnce.Do(func() {
		r.closing.Store(true)
		close(r.done)
		r.cancel()
		_ = r.currentConn().Close(websocket.StatusNormalClosure, "")
		if r.publisher != nil {
			_ = r.publisher.Close()
		}
		if r.subscriber != nil {
			_ = r.subscriber.Close()
		}
		if cb := r.opts.Callbacks.OnDisconnected; cb != nil {
			cb(reason)
		}
	})
}
