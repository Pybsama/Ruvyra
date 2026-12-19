package test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// apiToken mints a server-API token with the given grants.
func apiToken(t *testing.T, g *auth.Grants) string {
	t.Helper()
	tok, err := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity("api").SetGrants(g).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// call POSTs req to /api/<method>; on 200 the body is decoded into resp.
// It returns the HTTP status and, on error, the API error code.
func call(t *testing.T, base, method, tok string, req, resp any) (int, string) {
	t.Helper()
	var body []byte
	switch v := req.(type) {
	case nil:
	case []byte:
		body = v
	default:
		body, _ = json.Marshal(req)
	}
	hr, _ := http.NewRequest(http.MethodPost, base+"/api/"+method, bytes.NewReader(body))
	hr.Header.Set("Content-Type", "application/json")
	if tok != "" {
		hr.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e protocol.APIError
		_ = json.NewDecoder(res.Body).Decode(&e)
		return res.StatusCode, e.Code
	}
	if resp != nil {
		if err := json.NewDecoder(res.Body).Decode(resp); err != nil {
			t.Fatalf("%s: decode: %v", method, err)
		}
	}
	return res.StatusCode, ""
}

func TestAPIAuth(t *testing.T) {
	url, _ := newTestServer(t)
	admin := apiToken(t, &auth.Grants{RoomAdmin: true, Room: "a"})
	cases := []struct {
		name, method, tok string
		req               any
		status            int
		code              string
	}{
		{"no token", "RoomService/ListRooms", "", nil, 401, "unauthenticated"},
		{"garbage token", "RoomService/ListRooms", "x.y.z", nil, 401, "unauthenticated"},
		{"join token cannot list", "RoomService/ListRooms", token(t, "a", "alice", nil), nil, 403, "permission_denied"},
		{"join token cannot admin", "RoomService/ListParticipants", token(t, "a", "alice", nil), &protocol.RoomRequest{Room: "a"}, 403, "permission_denied"},
		{"admin of other room", "RoomService/ListParticipants", admin, &protocol.RoomRequest{Room: "b"}, 403, "permission_denied"},
		{"admin, missing room", "RoomService/ListParticipants", admin, &protocol.RoomRequest{Room: "a"}, 404, "not_found"},
		{"bad json", "RoomService/ListParticipants", admin, []byte("{"), 400, "invalid_argument"},
		{"unknown method", "RoomService/Nope", admin, nil, 404, "not_found"},
		{"create needs grant", "RoomService/CreateRoom", admin, &protocol.CreateRoomRequest{Name: "a"}, 403, "permission_denied"},
		{"invalid room name", "RoomService/CreateRoom", apiToken(t, &auth.Grants{RoomCreate: true}), &protocol.CreateRoomRequest{Name: "bad name!"}, 400, "invalid_argument"},
	}
	for _, c := range cases {
		status, code := call(t, url, c.method, c.tok, c.req, nil)
		if status != c.status || code != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, status, code, c.status, c.code)
		}
	}
	// GET is rejected.
	res, err := http.Get(url + "/api/RoomService/ListRooms")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: got %d", res.StatusCode)
	}
}

func TestRoomServiceModeration(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const room = "mod"
	creator := apiToken(t, &auth.Grants{RoomCreate: true, RoomList: true})
	admin := apiToken(t, &auth.Grants{RoomAdmin: true, Room: room})

	var created protocol.Room
	if s, code := call(t, url, "RoomService/CreateRoom", creator, &protocol.CreateRoomRequest{Name: room, Metadata: "m1", MaxParticipants: 5}, &created); s != 200 {
		t.Fatalf("CreateRoom: %d %s", s, code)
	}
	if created.Name != room || created.Metadata != "m1" || created.MaxParticipants != 5 || created.SID == "" {
		t.Fatalf("bad room %+v", created)
	}
	var again protocol.Room
	call(t, url, "RoomService/CreateRoom", creator, &protocol.CreateRoomRequest{Name: room}, &again)
	if again.SID != created.SID {
		t.Fatal("CreateRoom must be idempotent")
	}
	var rooms protocol.ListRoomsResponse
	call(t, url, "RoomService/ListRooms", creator, &protocol.ListRoomsRequest{Names: []string{room, "other"}}, &rooms)
	if len(rooms.Rooms) != 1 || rooms.Rooms[0].SID != created.SID {
		t.Fatalf("ListRooms: %+v", rooms.Rooms)
	}

	muteReq := make(chan bool, 4)
	aliceGone := make(chan protocol.DisconnectReason, 1)
	alice, err := client.Connect(ctx, url, token(t, room, "alice", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnMuteRequested: func(_ string, muted bool) { muteReq <- muted },
			OnDisconnected:  func(r protocol.DisconnectReason) { aliceGone <- r },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	updates := make(chan *protocol.ParticipantInfo, 64)
	data := make(chan *protocol.DataPacket, 4)
	roomUpd := make(chan *protocol.Room, 4)
	bobGone := make(chan protocol.DisconnectReason, 1)
	bob, err := client.Connect(ctx, url, token(t, room, "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnParticipantUpdate: func(p *protocol.ParticipantInfo) { updates <- p },
			OnDataReceived:      func(p *protocol.DataPacket) { data <- p },
			OnRoomUpdate:        func(r *protocol.Room) { roomUpd <- r },
			OnDisconnected:      func(r protocol.DisconnectReason) { bobGone <- r },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()
	if err := bob.WaitDataReady(ctx); err != nil {
		t.Fatal(err)
	}

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	info, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// waitUpdate waits for bob to see an update about alice that satisfies ok.
	waitUpdate := func(what string, ok func(*protocol.ParticipantInfo) bool) {
		t.Helper()
		for {
			select {
			case p := <-updates:
				if p.Identity == "alice" && ok(p) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timeout waiting for %s", what)
			}
		}
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	waitUpdate("track published", func(p *protocol.ParticipantInfo) bool { return len(p.Tracks) == 1 })

	var parts protocol.ListParticipantsResponse
	call(t, url, "RoomService/ListParticipants", admin, &protocol.RoomRequest{Room: room}, &parts)
	if len(parts.Participants) != 2 || parts.Participants[0].Identity != "alice" || parts.Participants[1].Identity != "bob" {
		t.Fatalf("ListParticipants: %+v", parts.Participants)
	}
	var pi protocol.ParticipantInfo
	if s, _ := call(t, url, "RoomService/GetParticipant", admin, &protocol.ParticipantRequest{Room: room, Identity: "alice"}, &pi); s != 200 || len(pi.Tracks) != 1 {
		t.Fatalf("GetParticipant: %d %+v", s, pi)
	}
	if s, code := call(t, url, "RoomService/GetParticipant", admin, &protocol.ParticipantRequest{Room: room, Identity: "nobody"}, nil); s != 404 || code != "not_found" {
		t.Fatalf("GetParticipant unknown: %d %s", s, code)
	}

	// Metadata and attributes.
	md := "vip"
	call(t, url, "RoomService/UpdateParticipant", admin, &protocol.UpdateParticipantRequest{Room: room, Identity: "alice", Metadata: &md, Attributes: map[string]string{"role": "host"}}, &pi)
	if pi.Metadata != "vip" || pi.Attributes["role"] != "host" {
		t.Fatalf("UpdateParticipant: %+v", pi)
	}
	waitUpdate("metadata", func(p *protocol.ParticipantInfo) bool { return p.Metadata == "vip" })

	// Mute: the publisher is told and others see it.
	var mr protocol.MuteTrackResponse
	if s, code := call(t, url, "RoomService/MutePublishedTrack", admin, &protocol.MuteTrackRequest{Room: room, Identity: "alice", TrackSID: info.SID, Muted: true}, &mr); s != 200 || !mr.Track.Muted {
		t.Fatalf("MutePublishedTrack: %d %s %+v", s, code, mr.Track)
	}
	select {
	case m := <-muteReq:
		if !m {
			t.Fatal("expected mute request")
		}
	case <-ctx.Done():
		t.Fatal("alice not told about mute")
	}
	waitUpdate("muted track", func(p *protocol.ParticipantInfo) bool { return len(p.Tracks) == 1 && p.Tracks[0].Muted })
	// Unmute only asks: the track stays muted until the client agrees.
	call(t, url, "RoomService/MutePublishedTrack", admin, &protocol.MuteTrackRequest{Room: room, Identity: "alice", TrackSID: info.SID, Muted: false}, &mr)
	if !mr.Track.Muted {
		t.Fatal("server unmute must need client consent")
	}
	if m := <-muteReq; m {
		t.Fatal("expected unmute request")
	}

	// Server data: no sender identity, topic preserved, only to bob.
	if s, code := call(t, url, "RoomService/SendData", admin, &protocol.SendDataRequest{Room: room, Data: []byte("hi"), Topic: "sys", DestinationIdentities: []string{"bob"}}, nil); s != 200 {
		t.Fatalf("SendData: %d %s", s, code)
	}
	select {
	case p := <-data:
		if string(p.Payload) != "hi" || p.Header.Topic != "sys" || p.Header.ParticipantIdentity != "" {
			t.Fatalf("bad server data %+v", p.Header)
		}
	case <-ctx.Done():
		t.Fatal("no server data")
	}

	// Room metadata.
	var ru protocol.Room
	call(t, url, "RoomService/UpdateRoomMetadata", admin, &protocol.UpdateRoomMetadataRequest{Room: room, Metadata: "m2"}, &ru)
	if ru.Metadata != "m2" {
		t.Fatalf("UpdateRoomMetadata: %+v", ru)
	}
	select {
	case r := <-roomUpd:
		if r.Metadata != "m2" {
			t.Fatalf("room_update: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("no room_update")
	}

	// Revoking can_publish unpublishes immediately (Security.md §2.4).
	call(t, url, "RoomService/UpdateParticipant", admin, &protocol.UpdateParticipantRequest{Room: room, Identity: "alice",
		Permission: &protocol.ParticipantPermission{CanSubscribe: true, CanPublish: false, CanPublishData: true}}, &pi)
	if len(pi.Tracks) != 0 || pi.Permission == nil || pi.Permission.CanPublish {
		t.Fatalf("permission revoke: %+v", pi)
	}
	waitUpdate("track removed", func(p *protocol.ParticipantInfo) bool { return len(p.Tracks) == 0 })

	// Remove bob.
	call(t, url, "RoomService/RemoveParticipant", admin, &protocol.ParticipantRequest{Room: room, Identity: "bob"}, nil)
	select {
	case r := <-bobGone:
		if r != protocol.ReasonRemoved {
			t.Fatalf("bob leave reason %q", r)
		}
	case <-ctx.Done():
		t.Fatal("bob not removed")
	}

	// Delete the room: alice is disconnected, and the room is gone.
	call(t, url, "RoomService/DeleteRoom", creator, &protocol.DeleteRoomRequest{Room: room}, nil)
	select {
	case r := <-aliceGone:
		if r != protocol.ReasonRoomDeleted {
			t.Fatalf("alice leave reason %q", r)
		}
	case <-ctx.Done():
		t.Fatal("alice not disconnected")
	}
	call(t, url, "RoomService/ListRooms", creator, &protocol.ListRoomsRequest{}, &rooms)
	if len(rooms.Rooms) != 0 {
		t.Fatalf("room still listed: %+v", rooms.Rooms)
	}
}

func TestWebhooks(t *testing.T) {
	v := auth.NewVerifier(auth.MapKeyProvider{config.DevAPIKey: config.DevAPISecret}, 0, time.Minute)
	events := make(chan *protocol.WebhookEvent, 32)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if _, err := v.VerifyWebhook(r.Header.Get("Authorization"), body); err != nil {
			t.Errorf("webhook signature: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var ev protocol.WebhookEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Errorf("webhook body: %v", err)
		}
		events <- &ev
	}))
	defer hook.Close()

	url := newTestServerWithConfig(t, "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\nwebhook: {api_key: "+config.DevAPIKey+", urls: ["+strconv.Quote(hook.URL)+"]}\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	next := func(want string) *protocol.WebhookEvent {
		t.Helper()
		select {
		case ev := <-events:
			if ev.Event != want {
				t.Fatalf("got event %q, want %q", ev.Event, want)
			}
			if ev.Room == nil || ev.Room.Name != "hooks" {
				t.Fatalf("%s: bad room %+v", want, ev.Room)
			}
			return ev
		case <-ctx.Done():
			t.Fatalf("no %s webhook", want)
		}
		return nil
	}

	alice, err := client.Connect(ctx, url, token(t, "hooks", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	next(protocol.EventRoomStarted)
	if ev := next(protocol.EventParticipantJoined); ev.Participant == nil || ev.Participant.Identity != "alice" {
		t.Fatalf("participant_joined: %+v", ev.Participant)
	}

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	info, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	if ev := next(protocol.EventTrackPublished); ev.Track == nil || ev.Track.SID != info.SID || ev.Participant.Identity != "alice" {
		t.Fatalf("track_published: %+v", ev.Track)
	}

	// Deleting the room ends everything: track_unpublished, participant_left, room_finished.
	creator := apiToken(t, &auth.Grants{RoomCreate: true})
	if s, code := call(t, url, "RoomService/DeleteRoom", creator, &protocol.DeleteRoomRequest{Room: "hooks"}, nil); s != 200 {
		t.Fatalf("DeleteRoom: %d %s", s, code)
	}
	seen := map[string]bool{}
	for len(seen) < 3 {
		select {
		case ev := <-events:
			seen[ev.Event] = true
			if ev.Event == protocol.EventRoomFinished && !(seen[protocol.EventParticipantLeft]) {
				t.Fatal("room_finished before participant_left")
			}
		case <-ctx.Done():
			t.Fatalf("missing final events, got %v", seen)
		}
	}
	for _, e := range []string{protocol.EventTrackUnpublished, protocol.EventParticipantLeft, protocol.EventRoomFinished} {
		if !seen[e] {
			t.Fatalf("missing %s (got %v)", e, seen)
		}
	}
	alice.Disconnect()
}

// metricValue returns the value of the first sample line starting with prefix.
func metricValue(t *testing.T, text, prefix string) float64 {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix+" ") {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, prefix)), 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return v
		}
	}
	return -1
}

func TestMetrics(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "metrics", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	var got atomic.Int64
	bob, err := client.Connect(ctx, url, token(t, "metrics", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnTrackSubscribed: func(track *webrtc.TrackRemote, _ *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
			for {
				if _, _, err := track.ReadRTP(); err != nil {
					return
				}
				got.Add(1)
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()
	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	if _, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{}); err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc, 1, 2, 3}, 960)
	for got.Load() < 10 {
		select {
		case <-ctx.Done():
			t.Fatal("no media")
		case <-time.After(20 * time.Millisecond):
		}
	}

	res, err := http.Get(url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	text := string(body)
	checks := map[string]func(float64) bool{
		`ruvyra_rooms_total`:                                        func(v float64) bool { return v == 1 },
		`ruvyra_participants_total{kind="standard"}`:                func(v float64) bool { return v == 2 },
		`ruvyra_tracks_published_total{kind="audio"}`:               func(v float64) bool { return v == 1 },
		`ruvyra_tracks_subscribed_total{kind="audio"}`:              func(v float64) bool { return v == 1 },
		`ruvyra_packets_total{direction="in",kind="audio"}`:         func(v float64) bool { return v >= 10 },
		`ruvyra_packets_total{direction="out",kind="audio"}`:        func(v float64) bool { return v >= 10 },
		`ruvyra_bytes_total{direction="out",kind="audio"}`:          func(v float64) bool { return v >= 40 },
		`ruvyra_signal_messages_total{direction="in",type="offer"}`: func(v float64) bool { return v >= 1 },
		`ruvyra_signal_messages_total{direction="out",type="join"}`: func(v float64) bool { return v >= 2 },
	}
	for name, ok := range checks {
		if v := metricValue(t, text, name); !ok(v) {
			t.Errorf("%s = %v", name, v)
		}
	}
	if !strings.Contains(text, "go_goroutines") {
		t.Error("missing Go runtime metrics")
	}
}
