package rtc

import (
	"context"
	"errors"
	"github.com/pion/webrtc/v4"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Errors returned by RoomManager.
var (
	ErrRoomNotFound    = errors.New("rtc: room not found")
	ErrInvalidRoomName = errors.New("rtc: invalid room name")
	ErrDraining        = errors.New("rtc: node is draining")
)

var roomNameRe = regexp.MustCompile(`^[A-Za-z0-9_\-.:@]{1,256}$`)

// ValidRoomName checks the room name format (Security.md §4).
func ValidRoomName(n string) bool { return roomNameRe.MatchString(n) }

// RoomManager owns the rooms hosted on this node.
type RoomManager struct {
	cfg      *config.Config
	webrtc   *WebRTCConfig
	nodeID   string
	listener RoomListener
	logger   *slog.Logger

	mu       sync.RWMutex
	rooms    map[string]*Room
	draining bool
}

// NewRoomManager creates a manager.
func NewRoomManager(cfg *config.Config, wc *WebRTCConfig, nodeID string, l RoomListener, logger *slog.Logger) *RoomManager {
	if l == nil {
		l = NopRoomListener{}
	}
	return &RoomManager{cfg: cfg, webrtc: wc, nodeID: nodeID, listener: l, logger: logger, rooms: map[string]*Room{}}
}

// SetListener replaces the room listener. Call before serving.
func (m *RoomManager) SetListener(l RoomListener) { m.listener = l }

// NodeID returns this node's ID.
func (m *RoomManager) NodeID() string { return m.nodeID }

func (m *RoomManager) defaultOptions() RoomOptions {
	return RoomOptions{
		EmptyTimeout:     m.cfg.Room.EmptyTimeout,
		DepartureTimeout: m.cfg.Room.DepartureTimeout,
		MaxParticipants:  m.cfg.Room.MaxParticipants,
	}
}

// ApplyRoomConfig merges token/API room configuration over defaults.
func (m *RoomManager) ApplyRoomConfig(rc *auth.RoomConfiguration) RoomOptions {
	o := m.defaultOptions()
	if rc != nil {
		if rc.EmptyTimeout > 0 {
			o.EmptyTimeout = rc.EmptyTimeout
		}
		if rc.DepartureTimeout > 0 {
			o.DepartureTimeout = rc.DepartureTimeout
		}
		if rc.MaxParticipants > 0 {
			o.MaxParticipants = rc.MaxParticipants
		}
		for _, a := range rc.Agents {
			o.Agents = append(o.Agents, &protocol.RoomAgentDispatch{AgentName: a.AgentName, Metadata: a.Metadata})
		}
	}
	return o
}

// GetRoom returns a room or nil.
func (m *RoomManager) GetRoom(name string) *Room {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rooms[name]
}

// CreateRoom returns an existing room or creates one with opts. created reports creation.
func (m *RoomManager) CreateRoom(name string, opts *RoomOptions) (r *Room, created bool, err error) {
	if !ValidRoomName(name) {
		return nil, false, ErrInvalidRoomName
	}
	m.mu.Lock()
	if r = m.rooms[name]; r != nil && !r.IsClosed() {
		m.mu.Unlock()
		return r, false, nil
	}
	if m.draining {
		m.mu.Unlock()
		return nil, false, ErrDraining
	}
	o := m.defaultOptions()
	if opts != nil {
		o = *opts
	}
	r = newRoom(name, o, m.cfg, m.webrtc, m.nodeID, m.listener, m.logger)
	m.rooms[name] = r
	go r.runSpeakerLoop()
	go r.runQualityLoop()
	m.mu.Unlock()
	r.logger.Info("room created")
	m.listener.OnRoomStarted(r)
	return r, true, nil
}

// GetOrCreateRoom returns the room, creating it if create is true.
func (m *RoomManager) GetOrCreateRoom(name string, create bool, rc *auth.RoomConfiguration) (*Room, error) {
	if r := m.GetRoom(name); r != nil && !r.IsClosed() {
		return r, nil
	}
	if !create {
		return nil, ErrRoomNotFound
	}
	opts := m.ApplyRoomConfig(rc)
	r, _, err := m.CreateRoom(name, &opts)
	return r, err
}

// ListRooms returns all open rooms.
func (m *RoomManager) ListRooms() []*Room {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Room, 0, len(m.rooms))
	for _, r := range m.rooms {
		if !r.IsClosed() {
			out = append(out, r)
		}
	}
	return out
}

// DeleteRoom closes and removes a room.
func (m *RoomManager) DeleteRoom(name string, reason protocol.DisconnectReason) error {
	m.mu.Lock()
	r := m.rooms[name]
	delete(m.rooms, name)
	m.mu.Unlock()
	if r == nil {
		return ErrRoomNotFound
	}
	r.Close(reason)
	return nil
}

// Stats reports node state for metrics (Architecture §13).
func (m *RoomManager) Stats() telemetry.Snapshot {
	s := telemetry.Snapshot{
		Participants:     map[string]int{},
		TracksPublished:  map[string]int{},
		TracksSubscribed: map[string]int{},
	}
	for _, r := range m.ListRooms() {
		s.Rooms++
		for _, p := range r.Participants() {
			s.Participants[string(p.Kind())]++
			p.mu.RLock()
			for _, t := range p.published {
				s.TracksPublished[string(t.info.Type)]++
			}
			for _, st := range p.subscribed {
				if st.downTrack.Receiver().Kind() == webrtc.RTPCodecTypeVideo {
					s.TracksSubscribed[telemetry.KindVideo]++
				} else {
					s.TracksSubscribed[telemetry.KindAudio]++
				}
			}
			p.mu.RUnlock()
		}
	}
	return s
}

// NumRooms returns the number of open rooms.
func (m *RoomManager) NumRooms() int { return len(m.ListRooms()) }

// SetDraining stops new rooms from being created.
func (m *RoomManager) SetDraining() {
	m.mu.Lock()
	m.draining = true
	m.mu.Unlock()
}

// Run closes idle rooms and stale participants until ctx is done.
func (m *RoomManager) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for _, r := range m.ListRooms() {
				if r.ShouldClose(now) {
					_ = m.DeleteRoom(r.Name(), protocol.ReasonRoomDeleted)
				}
			}
		}
	}
}

// Close closes every room (server shutdown); participants get
// leave{reason: server_shutdown, action: reconnect}. New rooms are refused
// from here on. release, if not nil, runs for each room after it left the
// manager and before its participants are told to leave, so the cluster can
// forget the room before clients reconnect elsewhere.
func (m *RoomManager) Close(release func(name string)) {
	m.mu.Lock()
	m.draining = true
	rooms := make([]*Room, 0, len(m.rooms))
	for _, r := range m.rooms {
		rooms = append(rooms, r)
	}
	m.rooms = map[string]*Room{}
	m.mu.Unlock()
	for _, r := range rooms {
		if release != nil {
			release(r.Name())
		}
		r.Close(protocol.ReasonServerShutdown)
	}
}
