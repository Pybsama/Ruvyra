package routing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Redis keys (Architecture §4).
const (
	KeyNodes    = "ruvyra:nodes"     // nodeID → NodeInfo JSON
	KeyRoomNode = "ruvyra:room_node" // room → nodeID
	KeyRooms    = "ruvyra:rooms"     // room → Room JSON
)

// releaseRoom removes the room's assignment and record only if the room is
// still assigned to ARGV[2], so a new owner's state is never touched.
var releaseRoom = redis.NewScript(`
if redis.call('HGET', KEYS[1], ARGV[1]) == ARGV[2] then
  redis.call('HDEL', KEYS[1], ARGV[1])
  redis.call('HDEL', KEYS[2], ARGV[1])
  return 1
end
return 0`)

// NewRedisClient connects to Redis and checks the connection.
func NewRedisClient(c config.RedisConfig) (*redis.Client, error) {
	opts := &redis.Options{Addr: c.Address, Username: c.Username, Password: c.Password, DB: c.DB}
	if c.UseTLS {
		host, _, err := net.SplitHostPort(c.Address)
		if err != nil {
			host = c.Address
		}
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	}
	rc := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("routing: redis %s: %w", c.Address, err)
	}
	return rc, nil
}

// RedisRouter shares node and room state through Redis.
type RedisRouter struct {
	rc   *redis.Client
	node *localNode
	log  *slog.Logger
	now  func() time.Time // replaced in tests

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewRedisRouter returns a Router backed by rc. It owns rc and closes it in
// UnregisterNode.
func NewRedisRouter(rc *redis.Client, o Options, log *slog.Logger) *RedisRouter {
	return &RedisRouter{rc: rc, node: newLocalNode(o, time.Now()), log: log, now: time.Now}
}

func (r *RedisRouter) publish(ctx context.Context) error {
	b, err := json.Marshal(r.node.refresh(r.now()))
	if err != nil {
		return err
	}
	return r.rc.HSet(ctx, KeyNodes, r.node.id(), b).Err()
}

// RegisterNode publishes the node and refreshes it every StatsInterval.
func (r *RedisRouter) RegisterNode(ctx context.Context) error {
	if err := r.publish(ctx); err != nil {
		return fmt.Errorf("routing: register node: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		return nil
	}
	hbCtx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go r.heartbeat(hbCtx, r.done)
	return nil
}

func (r *RedisRouter) heartbeat(ctx context.Context, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(StatsInterval)
	defer t.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cctx, cancel := context.WithTimeout(ctx, StatsInterval)
		if err := r.publish(cctx); err != nil && ctx.Err() == nil {
			r.log.Warn("node stats refresh failed", "err", err)
		}
		if n%15 == 0 {
			r.prune(cctx)
		}
		cancel()
	}
}

// prune removes nodes that stopped refreshing long ago.
func (r *RedisRouter) prune(ctx context.Context) {
	all, err := r.rc.HGetAll(ctx, KeyNodes).Result()
	if err != nil {
		return
	}
	now := r.now()
	for id, v := range all {
		var n NodeInfo
		if json.Unmarshal([]byte(v), &n) != nil || now.Sub(time.UnixMilli(n.UpdatedAt)) > pruneAfter {
			r.rc.HDel(ctx, KeyNodes, id)
		}
	}
}

// stopHeartbeat ends the refresh loop; safe to call more than once.
func (r *RedisRouter) stopHeartbeat() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// UnregisterNode stops refreshing, removes the node and releases its rooms,
// then closes the Redis client.
func (r *RedisRouter) UnregisterNode(ctx context.Context) error {
	r.stopHeartbeat()
	id := r.node.id()
	err := r.rc.HDel(ctx, KeyNodes, id).Err()
	if owners, e := r.rc.HGetAll(ctx, KeyRoomNode).Result(); e == nil {
		for room, owner := range owners {
			if owner == id {
				releaseRoom.Run(ctx, r.rc, []string{KeyRoomNode, KeyRooms}, room, id)
			}
		}
	} else if err == nil {
		err = e
	}
	return errors.Join(err, r.rc.Close())
}

func (r *RedisRouter) SetNodeState(ctx context.Context, s NodeState) error {
	r.node.setState(s)
	return r.publish(ctx)
}

func (r *RedisRouter) GetNodeForRoom(ctx context.Context, room string) (*NodeInfo, error) {
	id, err := r.rc.HGet(ctx, KeyRoomNode, room).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if id == r.node.id() {
		return r.LocalNode(), nil
	}
	v, err := r.rc.HGet(ctx, KeyNodes, id).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	var n NodeInfo
	if err == nil && json.Unmarshal([]byte(v), &n) == nil && n.Fresh(r.now()) {
		return &n, nil
	}
	// The owner is gone: free the room so it can be reassigned.
	if err := releaseRoom.Run(ctx, r.rc, []string{KeyRoomNode, KeyRooms}, room, id).Err(); err != nil {
		return nil, err
	}
	r.log.Info("released room of stale node", "room", room, "owner", id)
	return nil, nil
}

func (r *RedisRouter) SetNodeForRoom(ctx context.Context, room, nodeID string) error {
	return r.rc.HSetNX(ctx, KeyRoomNode, room, nodeID).Err()
}

func (r *RedisRouter) ClearRoomState(ctx context.Context, room string) error {
	return releaseRoom.Run(ctx, r.rc, []string{KeyRoomNode, KeyRooms}, room, r.node.id()).Err()
}

func (r *RedisRouter) ListNodes(ctx context.Context) ([]*NodeInfo, error) {
	nodes, err := r.allNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n)
	}
	return out, nil
}

// allNodes returns fresh nodes by ID; the local node is always included.
func (r *RedisRouter) allNodes(ctx context.Context) (map[string]*NodeInfo, error) {
	all, err := r.rc.HGetAll(ctx, KeyNodes).Result()
	if err != nil {
		return nil, err
	}
	now := r.now()
	out := make(map[string]*NodeInfo, len(all))
	for id, v := range all {
		var n NodeInfo
		if json.Unmarshal([]byte(v), &n) == nil && n.Fresh(now) {
			out[id] = &n
		}
	}
	if _, registered := all[r.node.id()]; registered {
		out[r.node.id()] = r.LocalNode() // our own liveness is known locally
	}
	return out, nil
}

func (r *RedisRouter) LocalNode() *NodeInfo { return r.node.current(r.now()) }

func (r *RedisRouter) StoreRoom(ctx context.Context, rm *protocol.Room) error {
	b, err := json.Marshal(rm)
	if err != nil {
		return err
	}
	return r.rc.HSet(ctx, KeyRooms, rm.Name, b).Err()
}

// ListRooms returns room records whose owner is alive.
func (r *RedisRouter) ListRooms(ctx context.Context) ([]*protocol.Room, error) {
	nodes, err := r.allNodes(ctx)
	if err != nil {
		return nil, err
	}
	var records, owners *redis.MapStringStringCmd
	if _, err := r.rc.Pipelined(ctx, func(p redis.Pipeliner) error {
		records = p.HGetAll(ctx, KeyRooms)
		owners = p.HGetAll(ctx, KeyRoomNode)
		return nil
	}); err != nil {
		return nil, err
	}
	own := owners.Val()
	out := make([]*protocol.Room, 0, len(records.Val()))
	for name, v := range records.Val() {
		if _, alive := nodes[own[name]]; !alive {
			continue
		}
		var rm protocol.Room
		if json.Unmarshal([]byte(v), &rm) == nil {
			out = append(out, &rm)
		}
	}
	sortRooms(out)
	return out, nil
}
