package test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/routing"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// newClusterNode starts a server sharing Redis at addr, with workers running.
// It listens on all interfaces at the port it registers, so other nodes can
// reach it at its advertised private IP (like a real deployment).
// extra lines are appended to the YAML config.
func newClusterNode(t *testing.T, addr string, extra ...string) (string, *service.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	body := fmt.Sprintf("port: %d\nrtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\nredis: {address: %q}\n", port, addr)
	for _, e := range extra {
		body += e + "\n"
	}
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.StartWorkers(); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewUnstartedServer(srv.Handler())
	hs.Listener.Close()
	hs.Listener = ln
	hs.Start()
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
	})
	return fmt.Sprintf("http://127.0.0.1:%d", port), srv
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestClusterRoomOwnership checks Tasks 4.5 and 4.6 with two nodes sharing
// Redis: a room has exactly one owner; signaling and API calls that reach the
// other node are proxied/forwarded to it (media flows, resume works, the
// other node never opens a copy); internal endpoints need the cluster
// signature; rooms are released when they close or their node stops.
func TestClusterRoomOwnership(t *testing.T) {
	mr := miniredis.RunT(t)
	url1, n1 := newClusterNode(t, mr.Addr())
	url2, n2 := newClusterNode(t, mr.Addr())
	if mr.HGet(routing.KeyNodes, n1.RoomManager().NodeID()) == "" || mr.HGet(routing.KeyNodes, n2.RoomManager().NodeID()) == "" {
		t.Fatal("nodes not registered")
	}

	admin := apiToken(t, &auth.Grants{RoomCreate: true, RoomAdmin: true, RoomList: true, Room: "r1"})
	// The selector may place r1 on either node (equal load, random IDs), and
	// the call is forwarded to it either way. Name the owner A from here on.
	var room protocol.Room
	if st, code := call(t, url1, "RoomService/CreateRoom", admin, &protocol.CreateRoomRequest{Name: "r1", Metadata: "m0"}, &room); st != 200 || room.Name != "r1" {
		t.Fatalf("create: %d %s %+v", st, code, room)
	}
	urlA, a, urlB, b := url1, n1, url2, n2
	if mr.HGet(routing.KeyRoomNode, "r1") == n2.RoomManager().NodeID() {
		urlA, a, urlB, b = url2, n2, url1, n1
	}
	idA, idB := a.RoomManager().NodeID(), b.RoomManager().NodeID()
	if a.RoomManager().GetRoom("r1") == nil {
		t.Fatal("owner did not open r1")
	}
	eventually(t, "room record", func() bool { return mr.HGet(routing.KeyRooms, "r1") != "" })

	// CreateRoom via B is forwarded (idempotent) and B opens no copy.
	if st, code := call(t, urlB, "RoomService/CreateRoom", admin, &protocol.CreateRoomRequest{Name: "r1"}, &room); st != 200 || room.Metadata != "m0" {
		t.Fatalf("create via B: %d %s %+v", st, code, room)
	}

	// Alice joins the owner directly, Bob through B's signal proxy.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	alice, err := client.Connect(ctx, urlA, token(t, "r1", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal("alice:", err)
	}
	defer alice.Disconnect()
	var received atomic.Int64
	disconnected := make(chan protocol.DisconnectReason, 1)
	bob, err := client.Connect(ctx, urlB, token(t, "r1", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
				for {
					if _, _, err := tr.ReadRTP(); err != nil {
						return
					}
					received.Add(1)
				}
			},
			OnDisconnected: func(r protocol.DisconnectReason) { disconnected <- r },
		},
	})
	if err != nil {
		t.Fatal("bob via proxy:", err)
	}
	defer bob.Disconnect()
	if ps := bob.RemoteParticipants(); len(ps) != 1 || ps[0].Identity != "alice" {
		t.Fatalf("bob should see alice, got %+v", ps)
	}
	if b.RoomManager().GetRoom("r1") != nil {
		t.Fatal("B opened r1")
	}

	// Browsers pass the token in the query (they can't set WebSocket
	// headers); the proxy moves it to a header and the owner accepts it.
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(urlB, "http")+"/rtc?access_token="+token(t, "r1", "carol", nil), nil)
	if err != nil {
		t.Fatal("query-token join via proxy:", err)
	}
	_, first, err := ws.Read(ctx)
	if mt, _, _ := protocol.DecodeServerMessage(first); err != nil || mt != protocol.ServerJoin {
		t.Fatalf("query-token join via proxy: first message %q, err %v", mt, err)
	}
	leave, _ := protocol.Encode(protocol.ClientLeave, &protocol.LeaveRequest{})
	_ = ws.Write(ctx, websocket.MessageText, leave)
	eventually(t, "carol left", func() bool { return a.RoomManager().GetRoom("r1").GetParticipant("carol") == nil })
	ws.CloseNow()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "alice")
	if _, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{Name: "mic"}); err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	eventually(t, "media via proxied signaling", func() bool { return received.Load() >= 10 })

	// A dropped proxied connection resumes through the proxy, keeping the SID.
	sid := bob.LocalParticipant().SID
	bob.SimulateSignalDrop()
	time.Sleep(time.Second)
	if got := bob.LocalParticipant().SID; got != sid {
		t.Fatalf("resume via proxy changed SID: %s -> %s", sid, got)
	}
	before := received.Load()
	eventually(t, "media after resume", func() bool { return received.Load() > before+5 })

	// Room-scoped API calls via B are forwarded to the owner.
	var parts protocol.ListParticipantsResponse
	if st, code := call(t, urlB, "RoomService/ListParticipants", admin, &protocol.RoomRequest{Room: "r1"}, &parts); st != 200 || len(parts.Participants) != 2 {
		t.Fatalf("list participants via B: %d %s %d", st, code, len(parts.Participants))
	}
	if st, code := call(t, urlB, "RoomService/UpdateRoomMetadata", admin, &protocol.UpdateRoomMetadataRequest{Room: "r1", Metadata: "m1"}, &room); st != 200 || room.Metadata != "m1" {
		t.Fatalf("update metadata via B: %d %s %+v", st, code, room)
	}
	// ListRooms via B is cluster-wide.
	var rooms protocol.ListRoomsResponse
	if st, code := call(t, urlB, "RoomService/ListRooms", admin, &protocol.ListRoomsRequest{}, &rooms); st != 200 || len(rooms.Rooms) != 1 || rooms.Rooms[0].Name != "r1" {
		t.Fatalf("list rooms via B: %d %s %+v", st, code, rooms.Rooms)
	}
	// Unknown rooms are still not found.
	if st, code := call(t, urlB, "RoomService/ListParticipants", apiToken(t, &auth.Grants{RoomAdmin: true, Room: "nope"}), &protocol.RoomRequest{Room: "nope"}, nil); st != 404 {
		t.Fatalf("unknown room via B: %d %s", st, code)
	}
	// Removing Bob via B reaches him through the proxy.
	if st, code := call(t, urlB, "RoomService/RemoveParticipant", admin, &protocol.ParticipantRequest{Room: "r1", Identity: "bob"}, nil); st != 200 {
		t.Fatalf("remove via B: %d %s", st, code)
	}
	select {
	case r := <-disconnected:
		if r != protocol.ReasonRemoved {
			t.Fatalf("bob disconnect reason %q, want %q", r, protocol.ReasonRemoved)
		}
	case <-ctx.Done():
		t.Fatal("bob was not disconnected")
	}

	// /internal/* refuses unsigned or forged requests.
	for _, req := range []*http.Request{
		mustReq(t, http.MethodGet, urlA+"/internal/rtc?access_token="+token(t, "r1", "eve", nil), ""),
		mustReq(t, http.MethodPost, urlA+"/internal/api/RoomService/DeleteRoom", ""),
		mustReq(t, http.MethodPost, urlA+"/internal/api/RoomService/DeleteRoom", auth.SignInternal("wrong", http.MethodPost, "/internal/api/RoomService/DeleteRoom", time.Now())),
	} {
		req.Header.Set("Authorization", "Bearer "+admin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s: %d, want 401", req.Method, req.URL.Path, resp.StatusCode)
		}
	}

	// DeleteRoom via B closes the room on A and releases it.
	if st, code := call(t, urlB, "RoomService/DeleteRoom", admin, &protocol.DeleteRoomRequest{Room: "r1"}, nil); st != 200 {
		t.Fatalf("delete via B: %d %s", st, code)
	}
	eventually(t, "room release", func() bool {
		return a.RoomManager().GetRoom("r1") == nil && mr.HGet(routing.KeyRoomNode, "r1") == "" && mr.HGet(routing.KeyRooms, "r1") == ""
	})

	// With A gone, B is the only candidate for the released room.
	a.Close()
	if mr.HGet(routing.KeyNodes, idA) != "" {
		t.Fatal("A still registered after Close")
	}
	if st, code := call(t, urlB, "RoomService/CreateRoom", admin, &protocol.CreateRoomRequest{Name: "r1"}, nil); st != 200 {
		t.Fatalf("create on B after release: %d %s", st, code)
	}
	if got := mr.HGet(routing.KeyRoomNode, "r1"); got != idB {
		t.Fatalf("r1 owner = %q, want %s", got, idB)
	}

	// Shutting a node down removes it and releases its rooms.
	b.Close()
	if mr.HGet(routing.KeyNodes, idB) != "" || mr.HGet(routing.KeyRoomNode, "r1") != "" {
		t.Fatal("closed node left state in redis")
	}
}

func mustReq(t *testing.T, method, url, internalSig string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if internalSig != "" {
		req.Header.Set(auth.InternalHeader, internalSig)
	}
	return req
}
