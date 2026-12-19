package routing

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Options describe the local node.
type Options struct {
	NodeID  string
	IP      string // private address other nodes dial
	Port    int
	Region  string
	Version string
	Stats   StatsFunc // may be nil
}

// New returns a RedisRouter when Redis is configured, else a LocalRouter.
func New(cfg *config.Config, opts Options, log *slog.Logger) (Router, error) {
	if !cfg.Redis.IsConfigured() {
		return NewLocalRouter(opts), nil
	}
	rc, err := NewRedisClient(cfg.Redis)
	if err != nil {
		return nil, err
	}
	return NewRedisRouter(rc, opts, log), nil
}

// localNode holds the local NodeInfo and recomputes its stats.
type localNode struct {
	mu    sync.Mutex
	info  NodeInfo
	stats StatsFunc
}

func newLocalNode(o Options, now time.Time) *localNode {
	return &localNode{
		info: NodeInfo{
			ID: o.NodeID, IP: o.IP, Port: o.Port, Region: o.Region, Version: o.Version,
			State: StateServing, StartedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
		},
		stats: o.Stats,
	}
}

// refresh recomputes stats and stamps UpdatedAt.
func (l *localNode) refresh(now time.Time) *NodeInfo {
	var s NodeStats
	if l.stats != nil {
		s = l.stats()
	}
	s.NumCPUs = runtime.NumCPU()
	s.LoadAvg = loadAvg()
	s.Sysload = s.LoadAvg / float64(s.NumCPUs)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info.Stats = s
	l.info.UpdatedAt = now.UnixMilli()
	return l.info.clone()
}

// current returns the last computed info; the local node is alive by definition.
func (l *localNode) current(now time.Time) *NodeInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.info.clone()
	c.UpdatedAt = now.UnixMilli()
	return c
}

func (l *localNode) setState(s NodeState) {
	l.mu.Lock()
	l.info.State = s
	l.mu.Unlock()
}

func (l *localNode) id() string { return l.info.ID } // immutable

// LocalRouter is the single-node Router used without Redis.
type LocalRouter struct {
	node    *localNode
	mu      sync.Mutex
	owners  map[string]string
	records map[string]*protocol.Room
}

// NewLocalRouter returns a Router for a standalone node.
func NewLocalRouter(o Options) *LocalRouter {
	return &LocalRouter{
		node:    newLocalNode(o, time.Now()),
		owners:  map[string]string{},
		records: map[string]*protocol.Room{},
	}
}

func (r *LocalRouter) RegisterNode(context.Context) error   { return nil }
func (r *LocalRouter) UnregisterNode(context.Context) error { return nil }

func (r *LocalRouter) SetNodeState(_ context.Context, s NodeState) error {
	r.node.setState(s)
	return nil
}

func (r *LocalRouter) GetNodeForRoom(_ context.Context, room string) (*NodeInfo, error) {
	r.mu.Lock()
	id, ok := r.owners[room]
	r.mu.Unlock()
	if !ok || id != r.node.id() {
		return nil, nil
	}
	return r.LocalNode(), nil
}

func (r *LocalRouter) SetNodeForRoom(_ context.Context, room, nodeID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.owners[room]; !ok {
		r.owners[room] = nodeID
	}
	return nil
}

func (r *LocalRouter) ClearRoomState(_ context.Context, room string) error {
	r.mu.Lock()
	delete(r.owners, room)
	delete(r.records, room)
	r.mu.Unlock()
	return nil
}

func (r *LocalRouter) ListNodes(context.Context) ([]*NodeInfo, error) {
	return []*NodeInfo{r.node.refresh(time.Now())}, nil
}

func (r *LocalRouter) LocalNode() *NodeInfo { return r.node.current(time.Now()) }

func (r *LocalRouter) StoreRoom(_ context.Context, rm *protocol.Room) error {
	c := *rm
	r.mu.Lock()
	r.records[rm.Name] = &c
	r.mu.Unlock()
	return nil
}

func (r *LocalRouter) ListRooms(context.Context) ([]*protocol.Room, error) {
	r.mu.Lock()
	out := make([]*protocol.Room, 0, len(r.records))
	for _, rm := range r.records {
		c := *rm
		out = append(out, &c)
	}
	r.mu.Unlock()
	sortRooms(out)
	return out, nil
}

func sortRooms(rs []*protocol.Room) {
	slices.SortFunc(rs, func(a, b *protocol.Room) int { return strings.Compare(a.Name, b.Name) })
}
