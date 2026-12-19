package test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

// TestServerSDK drives every RoomService method through the Go server SDK
// against a real server, joins with a token from the SDK, and receives the
// server's webhooks with the SDK's WebhookReceiver (Task 5.1).
func TestServerSDK(t *testing.T) {
	events := make(chan *ruvyra.WebhookEvent, 64)
	recv := ruvyra.NewWebhookReceiver(map[string]string{config.DevAPIKey: config.DevAPISecret})
	hook := httptest.NewServer(recv.Handler(func(ev *ruvyra.WebhookEvent) { events <- ev }))
	defer hook.Close()
	url := newTestServerWithConfig(t, "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\nwebhook: {api_key: "+config.DevAPIKey+", urls: ["+strconv.Quote(hook.URL)+"]}\n")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rooms := ruvyra.NewRoomServiceClient(url, config.DevAPIKey, config.DevAPISecret)

	room, err := rooms.CreateRoom(ctx, &ruvyra.CreateRoomRequest{Name: "sdk", Metadata: "v1", MaxParticipants: 10})
	if err != nil || room.Name != "sdk" || room.Metadata != "v1" || room.SID == "" {
		t.Fatalf("CreateRoom: %v %+v", err, room)
	}
	if list, err := rooms.ListRooms(ctx); err != nil || len(list) != 1 || list[0].Name != "sdk" {
		t.Fatalf("ListRooms: %v %+v", err, list)
	}
	if list, err := rooms.ListRooms(ctx, "other"); err != nil || len(list) != 0 {
		t.Fatalf("ListRooms(other): %v %+v", err, list)
	}

	// Join with SDK-minted tokens.
	tok, err := ruvyra.JoinToken(config.DevAPIKey, config.DevAPISecret, "sdk", "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	data := make(chan *protocol.DataPacket, 4)
	roomUpdates := make(chan *protocol.Room, 4)
	alice, err := client.Connect(ctx, url, tok, client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: client.Callbacks{
		OnDataReceived: func(p *protocol.DataPacket) { data <- p },
		OnRoomUpdate:   func(r *protocol.Room) { roomUpdates <- r },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	tokBob, _ := ruvyra.JoinToken(config.DevAPIKey, config.DevAPISecret, "sdk", "bob", time.Hour)
	bob, err := client.Connect(ctx, url, tokBob, client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "alice")
	tr, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{Name: "mic"})
	if err != nil {
		t.Fatal(err)
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	eventually(t, "track on server", func() bool {
		p, err := rooms.GetParticipant(ctx, "sdk", "alice")
		return err == nil && len(p.Tracks) == 1
	})

	ps, err := rooms.ListParticipants(ctx, "sdk")
	if err != nil || len(ps) != 2 {
		t.Fatalf("ListParticipants: %v %d", err, len(ps))
	}
	p, err := rooms.GetParticipant(ctx, "sdk", "alice")
	if err != nil || p.Identity != "alice" || len(p.Tracks) != 1 {
		t.Fatalf("GetParticipant: %v %+v", err, p)
	}
	md := "speaker"
	if p, err := rooms.UpdateParticipant(ctx, &ruvyra.UpdateParticipantRequest{Room: "sdk", Identity: "alice", Metadata: &md}); err != nil || p.Metadata != "speaker" {
		t.Fatalf("UpdateParticipant: %v %+v", err, p)
	}
	if info, err := rooms.MutePublishedTrack(ctx, "sdk", "alice", tr.SID, true); err != nil || !info.Muted {
		t.Fatalf("MutePublishedTrack: %v %+v", err, info)
	}
	if err := rooms.UpdateSubscriptions(ctx, "sdk", "bob", []string{tr.SID}, false); err != nil {
		t.Fatalf("UpdateSubscriptions: %v", err)
	}
	if err := alice.WaitDataReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rooms.SendData(ctx, &ruvyra.SendDataRequest{Room: "sdk", Data: []byte("hi from backend"), Topic: "news", DestinationIdentities: []string{"alice"}}); err != nil {
		t.Fatalf("SendData: %v", err)
	}
	select {
	case pkt := <-data:
		if string(pkt.Payload) != "hi from backend" || pkt.Header.Topic != "news" {
			t.Fatalf("data %+v", pkt)
		}
	case <-ctx.Done():
		t.Fatal("alice got no data")
	}
	if r, err := rooms.UpdateRoomMetadata(ctx, "sdk", "v2"); err != nil || r.Metadata != "v2" {
		t.Fatalf("UpdateRoomMetadata: %v %+v", err, r)
	}
	select {
	case r := <-roomUpdates:
		if r.Metadata != "v2" {
			t.Fatalf("room update %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("no room update")
	}
	if err := rooms.RemoveParticipant(ctx, "sdk", "bob"); err != nil {
		t.Fatalf("RemoveParticipant: %v", err)
	}
	if _, err := rooms.GetParticipant(ctx, "sdk", "bob"); !ruvyra.IsNotFound(err) {
		t.Fatalf("removed bob: want not_found, got %v", err)
	}
	if err := rooms.DeleteRoom(ctx, "sdk"); err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}
	if _, err := rooms.ListParticipants(ctx, "sdk"); !ruvyra.IsNotFound(err) {
		t.Fatalf("deleted room: want not_found, got %v", err)
	}
	// A wrong secret is rejected.
	bad := ruvyra.NewRoomServiceClient(url, config.DevAPIKey, "not-the-secret")
	var ae *ruvyra.Error
	if _, err := bad.ListRooms(ctx); !errors.As(err, &ae) || ae.Code != protocol.APIErrUnauthenticated {
		t.Fatalf("wrong secret: want unauthenticated, got %v", err)
	}

	// Webhooks arrive verified, from room_started to room_finished.
	seen := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for !seen[protocol.EventRoomFinished] {
		select {
		case ev := <-events:
			seen[ev.Event] = true
		case <-deadline:
			t.Fatalf("webhooks seen %v, want room_finished", seen)
		}
	}
	for _, want := range []string{protocol.EventRoomStarted, protocol.EventParticipantJoined, protocol.EventTrackPublished, protocol.EventParticipantLeft} {
		if !seen[want] {
			t.Errorf("no %s webhook (seen %v)", want, seen)
		}
	}
}
