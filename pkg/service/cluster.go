package service

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/routing"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

// remoteRoomError means another node owns the room. Client-facing handlers
// proxy (/rtc) or forward (/api) the request to that node; requests that
// already came over /internal answer 503 instead, so a stale owner record can
// never bounce a request between nodes.
type remoteRoomError struct{ node *routing.NodeInfo }

func (e *remoteRoomError) Error() string { return "room is hosted on another node" }

// asRemote returns the owning node if err is a remoteRoomError.
func asRemote(err error) *routing.NodeInfo {
	var re *remoteRoomError
	if errors.As(err, &re) {
		return re.node
	}
	return nil
}

// claimRoom makes this node the room's owner, or returns a remoteRoomError
// naming the node that owns it.
func (s *Server) claimRoom(ctx context.Context, room string) (*routing.NodeInfo, error) {
	if s.rooms.GetRoom(room) != nil {
		return s.router.LocalNode(), nil
	}
	n, err := routing.AssignRoom(ctx, s.router, room, s.selector)
	if err != nil {
		return nil, err
	}
	if n.ID != s.nodeID {
		return n, &remoteRoomError{node: n}
	}
	return n, nil
}

// remoteOwner reports whether a room that is not open here is owned by a
// live node elsewhere (remoteRoomError) or by nobody (nil).
func (s *Server) remoteOwner(ctx context.Context, room string) error {
	n, err := s.router.GetNodeForRoom(ctx, room)
	if err != nil {
		return err
	}
	if n != nil && n.ID != s.nodeID {
		return &remoteRoomError{node: n}
	}
	return nil
}

// nodeStats feeds the router's periodic stats refresh.
func (s *Server) nodeStats() routing.NodeStats {
	if s.rooms == nil {
		return routing.NodeStats{}
	}
	snap := s.rooms.Stats()
	st := routing.NodeStats{NumRooms: snap.Rooms}
	for _, n := range snap.Participants {
		st.NumClients += n
	}
	for _, n := range snap.TracksPublished {
		st.NumTracks += n
	}
	return st
}

// privateIP returns the first non-loopback IPv4 address, the address other
// nodes use to reach this one.
func privateIP() string {
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil {
				return ipn.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

// clusterSync mirrors local room lifecycle into the router: records are
// stored on start and refreshed every routing.StatsInterval, and room state
// is cleared on finish. Router calls do network I/O, so they run on one
// goroutine in order; room callbacks only enqueue.
type clusterSync struct {
	rtc.NopRoomListener
	router routing.Router
	rooms  *rtc.RoomManager
	log    *slog.Logger
	ops    chan func(context.Context)
	done   chan struct{}
}

func newClusterSync(r routing.Router, log *slog.Logger) *clusterSync {
	return &clusterSync{router: r, log: log, ops: make(chan func(context.Context), 1024), done: make(chan struct{})}
}

func (c *clusterSync) enqueue(op func(context.Context)) {
	select {
	case c.ops <- op:
	default:
		c.log.Warn("cluster sync queue full, dropping update")
	}
}

func (c *clusterSync) OnRoomStarted(r *rtc.Room) {
	info := r.ToProto()
	c.enqueue(func(ctx context.Context) { c.store(ctx, info) })
}

func (c *clusterSync) OnRoomFinished(r *rtc.Room) { c.release(r.Name()) }

// release clears the room's cluster state unless the room was reopened here
// in the meantime (we would still own it).
func (c *clusterSync) release(room string) {
	c.enqueue(func(ctx context.Context) {
		if c.rooms.GetRoom(room) != nil {
			return
		}
		if err := c.router.ClearRoomState(ctx, room); err != nil {
			c.log.Warn("clear room state failed", "room", room, "err", err)
		}
	})
}

func (c *clusterSync) store(ctx context.Context, info *protocol.Room) {
	if c.rooms.GetRoom(info.Name) == nil {
		return // closed before we got to it
	}
	if err := c.router.StoreRoom(ctx, info); err != nil {
		c.log.Warn("store room failed", "room", info.Name, "err", err)
	}
}

// run processes queued updates until ctx is done, then drains the queue.
func (c *clusterSync) run(ctx context.Context) {
	defer close(c.done)
	t := time.NewTicker(routing.StatsInterval)
	defer t.Stop()
	exec := func(op func(context.Context)) {
		octx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		op(octx)
		cancel()
	}
	for {
		select {
		case op := <-c.ops:
			exec(op)
		case <-t.C:
			for _, r := range c.rooms.ListRooms() {
				info := r.ToProto()
				exec(func(ctx context.Context) { c.store(ctx, info) })
			}
		case <-ctx.Done():
			for {
				select {
				case op := <-c.ops:
					exec(op)
				default:
					return
				}
			}
		}
	}
}

// multiListener fans room callbacks out to several listeners.
type multiListener []rtc.RoomListener

func (m multiListener) OnRoomStarted(r *rtc.Room) {
	for _, l := range m {
		l.OnRoomStarted(r)
	}
}

func (m multiListener) OnRoomFinished(r *rtc.Room) {
	for _, l := range m {
		l.OnRoomFinished(r)
	}
}

func (m multiListener) OnParticipantJoined(r *rtc.Room, p *rtc.Participant) {
	for _, l := range m {
		l.OnParticipantJoined(r, p)
	}
}

func (m multiListener) OnParticipantLeft(r *rtc.Room, p *rtc.Participant) {
	for _, l := range m {
		l.OnParticipantLeft(r, p)
	}
}

func (m multiListener) OnTrackPublished(r *rtc.Room, p *rtc.Participant, t *protocol.TrackInfo) {
	for _, l := range m {
		l.OnTrackPublished(r, p, t)
	}
}

func (m multiListener) OnTrackUnpublished(r *rtc.Room, p *rtc.Participant, t *protocol.TrackInfo) {
	for _, l := range m {
		l.OnTrackUnpublished(r, p, t)
	}
}
