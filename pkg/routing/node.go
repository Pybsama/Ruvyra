// Package routing tracks the nodes of a Ruvyra cluster and which node owns
// each room (Architecture §4). Without Redis everything is local.
package routing

import (
	"context"
	"errors"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// NodeState is the lifecycle state a node advertises.
type NodeState string

const (
	// StateServing nodes accept new rooms.
	StateServing NodeState = "serving"
	// StateDraining nodes keep their rooms but take no new ones.
	StateDraining NodeState = "draining"
)

const (
	// StatsInterval is how often a node refreshes its NodeInfo.
	StatsInterval = 2 * time.Second
	// StaleAfter is the age after which a node is considered gone.
	StaleAfter = 10 * time.Second
	// pruneAfter removes long-dead nodes from the registry.
	pruneAfter = time.Minute
)

var (
	// ErrNoAvailableNodes means no serving node with fresh stats exists.
	ErrNoAvailableNodes = errors.New("routing: no available nodes")
	// ErrNotRegistered is returned when the local node is used before RegisterNode.
	ErrNotRegistered = errors.New("routing: local node not registered")
)

// NodeStats is the load a node reports with every refresh.
type NodeStats struct {
	NumRooms   int     `json:"num_rooms"`
	NumClients int     `json:"num_clients"`
	NumTracks  int     `json:"num_tracks"` // published tracks
	NumCPUs    int     `json:"num_cpus"`
	LoadAvg    float64 `json:"load_avg"` // 1-minute load average
	Sysload    float64 `json:"sysload"`  // LoadAvg / NumCPUs
}

// NodeInfo describes one server node.
type NodeInfo struct {
	ID        string    `json:"id"`
	IP        string    `json:"ip"`   // private address other nodes dial
	Port      int       `json:"port"` // HTTP port (signal proxy, internal API)
	Region    string    `json:"region,omitempty"`
	Version   string    `json:"version,omitempty"`
	State     NodeState `json:"state"`
	StartedAt int64     `json:"started_at"` // unix ms
	UpdatedAt int64     `json:"updated_at"` // unix ms
	Stats     NodeStats `json:"stats"`
}

// Fresh reports whether the node refreshed its stats within StaleAfter.
func (n *NodeInfo) Fresh(now time.Time) bool {
	return now.Sub(time.UnixMilli(n.UpdatedAt)) <= StaleAfter
}

// Available reports whether the node can take a new room.
func (n *NodeInfo) Available(now time.Time) bool {
	return n.State == StateServing && n.Fresh(now)
}

func (n *NodeInfo) clone() *NodeInfo {
	c := *n
	return &c
}

// StatsFunc returns the local node's current load.
type StatsFunc func() NodeStats

// Router is the cluster view used by the service layer (Architecture §4).
type Router interface {
	// RegisterNode publishes the local node and keeps its stats fresh until
	// UnregisterNode.
	RegisterNode(ctx context.Context) error
	UnregisterNode(ctx context.Context) error
	// SetNodeState changes the advertised state (drain) and publishes it.
	SetNodeState(ctx context.Context, s NodeState) error

	// GetNodeForRoom returns the room's live owner, or nil if the room has no
	// owner or its owner is gone (the stale assignment is removed).
	GetNodeForRoom(ctx context.Context, room string) (*NodeInfo, error)
	// SetNodeForRoom assigns the room if it is unassigned. The first writer
	// wins; read the result with GetNodeForRoom.
	SetNodeForRoom(ctx context.Context, room, nodeID string) error
	// ClearRoomState drops the room's assignment (if this node owns it) and
	// its cluster-wide room record.
	ClearRoomState(ctx context.Context, room string) error

	// ListNodes returns nodes with fresh stats.
	ListNodes(ctx context.Context) ([]*NodeInfo, error)
	LocalNode() *NodeInfo

	// StoreRoom publishes a room record for cluster-wide ListRooms.
	StoreRoom(ctx context.Context, r *protocol.Room) error
	// ListRooms returns every room record in the cluster.
	ListRooms(ctx context.Context) ([]*protocol.Room, error)
}

// AssignRoom returns the room's owner, choosing one with sel if the room has
// none. Racing nodes agree because SetNodeForRoom only writes when unset.
func AssignRoom(ctx context.Context, r Router, room string, sel Selector) (*NodeInfo, error) {
	if n, err := r.GetNodeForRoom(ctx, room); err != nil || n != nil {
		return n, err
	}
	nodes, err := r.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	pick, err := sel.Select(nodes, time.Now())
	if err != nil {
		return nil, err
	}
	if err := r.SetNodeForRoom(ctx, room, pick.ID); err != nil {
		return nil, err
	}
	n, err := r.GetNodeForRoom(ctx, room)
	if err == nil && n == nil {
		err = ErrNoAvailableNodes // winner vanished between the two calls
	}
	return n, err
}
