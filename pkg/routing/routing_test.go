package routing

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func node(id string, state NodeState, sysload float64, rooms int, region string, age time.Duration) *NodeInfo {
	return &NodeInfo{
		ID: id, State: state, Region: region,
		UpdatedAt: time.Now().Add(-age).UnixMilli(),
		Stats:     NodeStats{Sysload: sysload, NumRooms: rooms},
	}
}

func TestSelector(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name  string
		sel   Selector
		nodes []*NodeInfo
		want  string
	}{
		{"lowest sysload", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateServing, 0.5, 0, "", 0), node("b", StateServing, 0.2, 9, "", 0)}, "b"},
		{"tie broken by rooms", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateServing, 0.2, 3, "", 0), node("b", StateServing, 0.2, 1, "", 0)}, "b"},
		{"sort by rooms", Selector{SysloadLimit: 0.9, SortBy: "rooms"},
			[]*NodeInfo{node("a", StateServing, 0.1, 5, "", 0), node("b", StateServing, 0.5, 1, "", 0)}, "b"},
		{"skips draining", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateDraining, 0, 0, "", 0), node("b", StateServing, 0.8, 9, "", 0)}, "b"},
		{"skips stale", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateServing, 0, 0, "", 11*time.Second), node("b", StateServing, 0.8, 9, "", 0)}, "b"},
		{"skips over limit", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateServing, 0.95, 0, "", 0), node("b", StateServing, 0.85, 9, "", 0)}, "b"},
		{"all over limit falls back to least loaded", Selector{SysloadLimit: 0.9},
			[]*NodeInfo{node("a", StateServing, 1.5, 0, "", 0), node("b", StateServing, 1.2, 0, "", 0)}, "b"},
		{"region preferred", Selector{SysloadLimit: 0.9, Region: "eu"},
			[]*NodeInfo{node("a", StateServing, 0.1, 0, "us", 0), node("b", StateServing, 0.7, 0, "eu", 0)}, "b"},
		{"region falls back", Selector{SysloadLimit: 0.9, Region: "ap"},
			[]*NodeInfo{node("a", StateServing, 0.6, 0, "us", 0), node("b", StateServing, 0.3, 0, "eu", 0)}, "b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.sel.Select(c.nodes, now)
			if err != nil || got.ID != c.want {
				t.Fatalf("got %v, %v; want %s", got, err, c.want)
			}
		})
	}
	if _, err := (Selector{}).Select([]*NodeInfo{node("a", StateDraining, 0, 0, "", 0)}, now); err != ErrNoAvailableNodes {
		t.Fatalf("err = %v, want ErrNoAvailableNodes", err)
	}
}

func TestLocalRouter(t *testing.T) {
	ctx := context.Background()
	r := NewLocalRouter(Options{NodeID: "ND_local", Stats: func() NodeStats { return NodeStats{NumRooms: 2} }})
	n, err := AssignRoom(ctx, r, "room", Selector{SysloadLimit: 0.9})
	if err != nil || n.ID != "ND_local" {
		t.Fatalf("assign: %v %v", n, err)
	}
	if nodes, _ := r.ListNodes(ctx); len(nodes) != 1 || nodes[0].Stats.NumRooms != 2 || nodes[0].Stats.NumCPUs == 0 {
		t.Fatalf("nodes = %+v", nodes)
	}
	_ = r.StoreRoom(ctx, &protocol.Room{Name: "room"})
	if rooms, _ := r.ListRooms(ctx); len(rooms) != 1 {
		t.Fatalf("rooms = %v", rooms)
	}
	_ = r.ClearRoomState(ctx, "room")
	if n, _ := r.GetNodeForRoom(ctx, "room"); n != nil {
		t.Fatalf("room still assigned to %v", n)
	}
	if rooms, _ := r.ListRooms(ctx); len(rooms) != 0 {
		t.Fatalf("rooms = %v", rooms)
	}
}

type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.off) }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

func newRedisRouter(t *testing.T, mr *miniredis.Miniredis, id string, rooms int) (*RedisRouter, *clock) {
	t.Helper()
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := NewRedisRouter(rc, Options{NodeID: id, IP: "10.0.0.1", Port: 7880,
		Stats: func() NodeStats { return NodeStats{NumRooms: rooms} }},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	c := &clock{}
	r.now = c.now
	if err := r.RegisterNode(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.stopHeartbeat(); _ = rc.Close() })
	return r, c
}

func TestRedisRouterAssignRace(t *testing.T) {
	mr := miniredis.RunT(t)
	a, _ := newRedisRouter(t, mr, "ND_a", 0)
	b, _ := newRedisRouter(t, mr, "ND_b", 5)
	ctx := context.Background()

	if nodes, err := a.ListNodes(ctx); err != nil || len(nodes) != 2 {
		t.Fatalf("nodes = %v, %v", nodes, err)
	}
	// Both nodes race to claim the same rooms for themselves; each room must
	// end up with exactly one owner that both agree on.
	for i := range 20 {
		room := "room-" + string(rune('a'+i))
		var wg sync.WaitGroup
		got := make([]string, 2)
		for j, r := range []*RedisRouter{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := r.SetNodeForRoom(ctx, room, r.node.id()); err != nil {
					t.Error(err)
					return
				}
				n, err := r.GetNodeForRoom(ctx, room)
				if err != nil || n == nil {
					t.Error("no owner", err)
					return
				}
				got[j] = n.ID
			}()
		}
		wg.Wait()
		if got[0] != got[1] || got[0] == "" {
			t.Fatalf("%s: owners disagree: %v", room, got)
		}
	}
	// With fewer rooms, a is preferred by the default selector.
	if n, _ := AssignRoom(ctx, b, "fresh", Selector{SysloadLimit: 0.9, SortBy: "rooms"}); n.ID != "ND_a" {
		t.Fatalf("fresh room on %s, want ND_a", n.ID)
	}
}

func TestRedisRouterStaleOwnerAndDrain(t *testing.T) {
	mr := miniredis.RunT(t)
	a, _ := newRedisRouter(t, mr, "ND_a", 0)
	b, bc := newRedisRouter(t, mr, "ND_b", 9)
	ctx := context.Background()
	sel := Selector{SysloadLimit: 0.9, SortBy: "rooms"}

	n, err := AssignRoom(ctx, b, "r1", sel)
	if err != nil || n.ID != "ND_a" {
		t.Fatalf("r1 on %v (%v), want ND_a", n, err)
	}
	_ = a.StoreRoom(ctx, &protocol.Room{Name: "r1"})
	if rooms, _ := b.ListRooms(ctx); len(rooms) != 1 {
		t.Fatalf("cluster rooms = %v", rooms)
	}

	// Draining: a keeps r1 but gets no new rooms.
	if err := a.SetNodeState(ctx, StateDraining); err != nil {
		t.Fatal(err)
	}
	if n, _ := b.GetNodeForRoom(ctx, "r1"); n == nil || n.ID != "ND_a" || n.State != StateDraining {
		t.Fatalf("r1 owner = %+v", n)
	}
	if n, _ := AssignRoom(ctx, b, "r2", sel); n.ID != "ND_b" {
		t.Fatalf("r2 on %s, want ND_b", n.ID)
	}

	// a crashes: no heartbeat. Once its stats are stale, r1 is released.
	a.stopHeartbeat()
	bc.advance(StaleAfter + time.Second)
	if rooms, _ := b.ListRooms(ctx); len(rooms) != 0 {
		t.Fatalf("rooms of dead node listed: %v", rooms)
	}
	if n, _ := b.GetNodeForRoom(ctx, "r1"); n != nil {
		t.Fatalf("r1 still owned by %v", n)
	}
	if mr.HGet(KeyRooms, "r1") != "" || mr.HGet(KeyRoomNode, "r1") != "" {
		t.Fatal("stale room state not removed")
	}
	if n, _ := AssignRoom(ctx, b, "r1", sel); n.ID != "ND_b" {
		t.Fatalf("r1 reassigned to %s", n.ID)
	}
}

func TestRedisRouterClearAndUnregister(t *testing.T) {
	mr := miniredis.RunT(t)
	a, _ := newRedisRouter(t, mr, "ND_a", 0)
	b, _ := newRedisRouter(t, mr, "ND_b", 9)
	ctx := context.Background()

	_ = a.SetNodeForRoom(ctx, "mine", "ND_a")
	_ = a.SetNodeForRoom(ctx, "kept", "ND_a")
	_ = b.SetNodeForRoom(ctx, "theirs", "ND_b")
	// Clearing a room another node owns must not touch it.
	_ = a.ClearRoomState(ctx, "theirs")
	if mr.HGet(KeyRoomNode, "theirs") != "ND_b" {
		t.Fatal("cleared another node's room")
	}
	_ = a.ClearRoomState(ctx, "mine")
	if mr.HGet(KeyRoomNode, "mine") != "" {
		t.Fatal("own room not cleared")
	}
	if err := a.UnregisterNode(ctx); err != nil {
		t.Fatal(err)
	}
	if mr.HGet(KeyNodes, "ND_a") != "" || mr.HGet(KeyRoomNode, "kept") != "" {
		t.Fatal("unregister left node state behind")
	}
	if nodes, _ := b.ListNodes(ctx); len(nodes) != 1 || nodes[0].ID != "ND_b" {
		t.Fatalf("nodes = %v", nodes)
	}
}
