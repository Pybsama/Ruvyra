package test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/routing"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// leaveSeen records the leave a client receives and the room's cluster owner
// at that moment.
type leaveSeen struct {
	leave *protocol.LeaveRequest
	owner string
}

func leaveCatcher(mr *miniredis.Miniredis, room string, ch chan leaveSeen) client.Callbacks {
	return client.Callbacks{OnMessage: func(t protocol.MessageType, payload any) {
		if l, ok := payload.(*protocol.LeaveRequest); ok && t == protocol.ServerLeave {
			ch <- leaveSeen{leave: l, owner: mr.HGet(routing.KeyRoomNode, room)}
		}
	}}
}

// TestDrainClosesRoomsAtDeadline checks Task 4.7 on a two-node cluster: a
// draining node keeps its rooms running (new participants can still join
// them) but takes no new rooms; at shutdown_timeout it releases each room in
// the cluster *before* telling clients leave{server_shutdown, reconnect}, so
// they can rejoin on the other node right away.
func TestDrainClosesRoomsAtDeadline(t *testing.T) {
	mr := miniredis.RunT(t)
	const timeout = 3 * time.Second
	url1, n1 := newClusterNode(t, mr.Addr(), "shutdown_timeout: 3s")
	url2, n2 := newClusterNode(t, mr.Addr(), "shutdown_timeout: 3s")
	admin := apiToken(t, &auth.Grants{RoomCreate: true, RoomAdmin: true, Room: "r1"})
	if st, code := call(t, url1, "RoomService/CreateRoom", admin, &protocol.CreateRoomRequest{Name: "r1"}, nil); st != 200 {
		t.Fatalf("create: %d %s", st, code)
	}
	urlA, a, urlB, b := url1, n1, url2, n2
	if mr.HGet(routing.KeyRoomNode, "r1") == n2.RoomManager().NodeID() {
		urlA, a, urlB, b = url2, n2, url1, n1
	}
	idA, idB := a.RoomManager().NodeID(), b.RoomManager().NodeID()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	leaves := make(chan leaveSeen, 4)
	alice, err := client.Connect(ctx, urlA, token(t, "r1", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: leaveCatcher(mr, "r1", leaves)})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	bob, err := client.Connect(ctx, urlB, token(t, "r1", "bob", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: leaveCatcher(mr, "r1", leaves)})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	start := time.Now()
	stopped := make(chan struct{})
	go func() {
		a.Stop(context.Background())
		close(stopped)
	}()
	eventually(t, "node A draining", func() bool {
		return strings.Contains(mr.HGet(routing.KeyNodes, idA), `"state":"draining"`)
	})

	// New rooms go to B, even when asked through A.
	admin2 := apiToken(t, &auth.Grants{RoomCreate: true, Room: "r2"})
	if st, code := call(t, urlA, "RoomService/CreateRoom", admin2, &protocol.CreateRoomRequest{Name: "r2"}, nil); st != 200 {
		t.Fatalf("create r2 via draining A: %d %s", st, code)
	}
	if got := mr.HGet(routing.KeyRoomNode, "r2"); got != idB {
		t.Fatalf("r2 owner = %q, want B (%s)", got, idB)
	}
	// The existing room keeps running and accepts participants.
	carol, err := client.Connect(ctx, urlA, token(t, "r1", "carol", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: leaveCatcher(mr, "r1", leaves)})
	if err != nil {
		t.Fatal("join existing room during drain:", err)
	}
	defer carol.Disconnect()
	if n := len(carol.RemoteParticipants()); n != 2 {
		t.Fatalf("carol sees %d participants, want 2", n)
	}

	// At the deadline every client is told to reconnect, after the room was
	// released (alice directly, bob through B's proxy, carol directly).
	for range 3 {
		select {
		case l := <-leaves:
			if l.leave.Reason != protocol.ReasonServerShutdown || l.leave.Action != protocol.ActionReconnect {
				t.Fatalf("leave = %+v, want server_shutdown/reconnect", l.leave)
			}
			if l.owner != "" {
				t.Fatalf("r1 still owned by %s when clients were told to reconnect", l.owner)
			}
		case <-ctx.Done():
			t.Fatal("clients were not told to leave")
		}
	}
	if el := time.Since(start); el < timeout-500*time.Millisecond {
		t.Fatalf("rooms closed after %v, before shutdown_timeout %v", el, timeout)
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
	if mr.HGet(routing.KeyNodes, idA) != "" {
		t.Fatal("A still registered after Stop")
	}

	// Reconnecting lands on B.
	again, err := client.Connect(ctx, urlB, token(t, "r1", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal("rejoin on B:", err)
	}
	defer again.Disconnect()
	if got := mr.HGet(routing.KeyRoomNode, "r1"); got != idB {
		t.Fatalf("r1 owner after rejoin = %q, want B", got)
	}
}

// TestDrainEndsWhenRoomsClose checks that Stop returns as soon as the last
// room closes on its own, without waiting for shutdown_timeout and without
// sending anyone a server leave.
func TestDrainEndsWhenRoomsClose(t *testing.T) {
	mr := miniredis.RunT(t)
	url, srv := newClusterNode(t, mr.Addr(), "shutdown_timeout: 30s", "room: {departure_timeout: 1}")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	leaves := make(chan leaveSeen, 1)
	alice, err := client.Connect(ctx, url, token(t, "r1", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: leaveCatcher(mr, "r1", leaves)})
	if err != nil {
		t.Fatal(err)
	}

	stopped := make(chan struct{})
	go func() {
		srv.Stop(context.Background())
		close(stopped)
	}()
	time.Sleep(500 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("Stop returned while a room was open")
	default:
	}
	alice.Disconnect() // room closes after departure_timeout (1 s)
	select {
	case <-stopped:
	case <-time.After(8 * time.Second):
		t.Fatal("Stop kept waiting after the last room closed")
	}
	select {
	case l := <-leaves:
		t.Fatalf("unexpected server leave %+v", l.leave)
	default:
	}
}

// TestDrainCancel checks that cancelling Stop's context (a second signal)
// closes the rooms without waiting for shutdown_timeout.
func TestDrainCancel(t *testing.T) {
	mr := miniredis.RunT(t)
	url, srv := newClusterNode(t, mr.Addr(), "shutdown_timeout: 60s")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	leaves := make(chan leaveSeen, 1)
	alice, err := client.Connect(ctx, url, token(t, "r1", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: leaveCatcher(mr, "r1", leaves)})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	sctx, force := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		srv.Stop(sctx)
		close(stopped)
	}()
	time.Sleep(300 * time.Millisecond)
	force()
	select {
	case l := <-leaves:
		if l.leave.Action != protocol.ActionReconnect {
			t.Fatalf("leave = %+v", l.leave)
		}
	case <-ctx.Done():
		t.Fatal("no leave after cancel")
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("Stop did not return after cancel")
	}
}
