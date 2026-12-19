// Package test contains end-to-end tests: an in-process Ruvyra server and Go
// clients (Pion) exchanging real media and data.
package test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// testLogger discards logs unless RUVYRA_TEST_LOG is set: "1" (or any
// non-level value) logs at debug, or a level name ("info", "warn", "error").
func testLogger() *slog.Logger {
	v := os.Getenv("RUVYRA_TEST_LOG")
	if v == "" {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	lvl := slog.LevelDebug
	_ = lvl.UnmarshalText([]byte(v))
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func newTestServer(t *testing.T) (string, *service.Server) {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
	})
	return hs.URL, srv
}

func newTestServerWithConfig(t *testing.T, body string) string {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
	})
	return hs.URL
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func token(t *testing.T, room, identity string, mutate func(g *auth.Grants)) string {
	t.Helper()
	g := &auth.Grants{RoomJoin: true, Room: room}
	if mutate != nil {
		mutate(g)
	}
	tok, err := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity(identity).SetName(identity).SetGrants(g).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func writeLoop(ctx context.Context, track *webrtc.TrackLocalStaticRTP, payload []byte, tsStep uint32) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var seq uint16
	var ts uint32
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			seq++
			ts += tsStep
			_ = track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts}, Payload: payload})
		}
	}
}

func TestPublishSubscribeAndData(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "it-room", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	gotVideo := make(chan struct{})
	gotAudio := make(chan struct{})
	gotData := make(chan *protocol.DataPacket, 1)
	gotLeft := make(chan string, 1)
	var videoOnce, audioOnce atomic.Bool

	bob, err := client.Connect(ctx, url, token(t, "it-room", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true,
		Logger:        testLogger(),
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(track *webrtc.TrackRemote, info *protocol.TrackInfo, p *protocol.ParticipantInfo) {
				if p.Identity != "alice" {
					t.Errorf("track from unexpected participant %s", p.Identity)
				}
				for {
					pkt, _, err := track.ReadRTP()
					if err != nil {
						return
					}
					if len(pkt.Payload) == 0 {
						continue
					}
					if info.Type == protocol.TrackTypeVideo && videoOnce.CompareAndSwap(false, true) {
						close(gotVideo)
					}
					if info.Type == protocol.TrackTypeAudio && audioOnce.CompareAndSwap(false, true) {
						close(gotAudio)
					}
				}
			},
			OnDataReceived: func(pkt *protocol.DataPacket) {
				select {
				case gotData <- pkt:
				default:
				}
			},
			OnParticipantLeft: func(p *protocol.ParticipantInfo) {
				gotLeft <- p.Identity
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	if n := len(bob.RemoteParticipants()); n != 1 {
		t.Fatalf("bob should see alice in join response, got %d participants", n)
	}

	video, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "alice-cam", "alice-stream")
	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "alice-mic", "alice-stream")

	vInfo, _, err := alice.PublishTrack(ctx, video, client.PublishOptions{Name: "camera"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(vInfo.SID, "TR_") || vInfo.Source != protocol.SourceCamera {
		t.Fatalf("bad track info: %+v", vInfo)
	}
	if _, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{Name: "mic"}); err != nil {
		t.Fatal(err)
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	// VP8 keyframe payload descriptor (S=1, PID=0) + payload header with P=0.
	go writeLoop(wctx, video, []byte{0x10, 0x00, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xf0, 0x00}, 3000)
	go writeLoop(wctx, audio, []byte{0xfc, 0xff, 0xfe}, 960)

	for name, ch := range map[string]chan struct{}{"video": gotVideo, "audio": gotAudio} {
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("bob never received %s RTP", name)
		}
	}

	// Data: retry until both sides' channels are open.
	if err := alice.WaitDataReady(ctx); err != nil {
		t.Fatal(err)
	}
	var pkt *protocol.DataPacket
	deadline := time.After(10 * time.Second)
	for pkt == nil {
		_ = alice.PublishData([]byte("hello"), client.DataOptions{Reliable: true, Topic: "chat", Kind: protocol.DataKindChat})
		select {
		case pkt = <-gotData:
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatal("bob never received data")
		}
	}
	if string(pkt.Payload) != "hello" || pkt.Header.Topic != "chat" || pkt.Kind != protocol.DataKindChat {
		t.Fatalf("bad data packet: %+v", pkt)
	}
	if pkt.Header.ParticipantIdentity != "alice" || pkt.Header.ParticipantSID != alice.LocalParticipant().SID {
		t.Fatalf("sender fields not set by server: %+v", pkt.Header)
	}

	alice.Disconnect()
	select {
	case id := <-gotLeft:
		if id != "alice" {
			t.Fatalf("unexpected leave from %s", id)
		}
	case <-ctx.Done():
		t.Fatal("bob never saw alice leave")
	}
}

func TestRejectsBadTokens(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Wrong secret.
	bad, _ := auth.NewAccessToken(config.DevAPIKey, "wrong-secret-wrong-secret-wrong-secret").SetIdentity("x").
		SetGrants(&auth.Grants{RoomJoin: true, Room: "r"}).ToJWT()
	if _, err := client.Connect(ctx, url, bad, client.DefaultConnectOptions()); err == nil {
		t.Fatal("expected rejection for bad signature")
	}
	// No room_join grant.
	noJoin := token(t, "r", "x", func(g *auth.Grants) { g.RoomJoin = false })
	if _, err := client.Connect(ctx, url, noJoin, client.DefaultConnectOptions()); err == nil {
		t.Fatal("expected rejection without room_join")
	}
	// Plain HTTP status check.
	resp, err := http.Get(url + "/rtc")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestDuplicateIdentityReplacesOld(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	reason := make(chan protocol.DisconnectReason, 1)
	first, err := client.Connect(ctx, url, token(t, "dup", "carol", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnDisconnected: func(r protocol.DisconnectReason) { reason <- r }},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Disconnect()
	second, err := client.Connect(ctx, url, token(t, "dup", "carol", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Disconnect()
	select {
	case r := <-reason:
		if r != protocol.ReasonDuplicateIdentity {
			t.Fatalf("reason = %s", r)
		}
	case <-ctx.Done():
		t.Fatal("first connection was not replaced")
	}
}

func TestMuteAndMetadataUpdates(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "meta", "alice", func(g *auth.Grants) { g.CanUpdateOwnMetadata = true }),
		client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	updates := make(chan *protocol.ParticipantInfo, 32)
	bob, err := client.Connect(ctx, url, token(t, "meta", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnParticipantUpdate: func(p *protocol.ParticipantInfo) {
			if p.Identity == "alice" {
				updates <- p
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	waitFor := func(desc string, pred func(*protocol.ParticipantInfo) bool) {
		t.Helper()
		for {
			select {
			case p := <-updates:
				if pred(p) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	name, meta := "Alice A.", `{"hand":true}`
	if err := alice.UpdateMetadata(&name, &meta, map[string]string{"role": "host"}); err != nil {
		t.Fatal(err)
	}
	waitFor("metadata update", func(p *protocol.ParticipantInfo) bool {
		return p.Name == name && p.Metadata == meta && p.Attributes["role"] == "host"
	})

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	info, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	waitFor("track published", func(p *protocol.ParticipantInfo) bool { return len(p.Tracks) == 1 && !p.Tracks[0].Muted })

	if err := alice.SetTrackMuted(info.SID, true); err != nil {
		t.Fatal(err)
	}
	waitFor("track muted", func(p *protocol.ParticipantInfo) bool { return len(p.Tracks) == 1 && p.Tracks[0].Muted })

	// Bob lacks can_update_own_metadata: his update is refused.
	refused := make(chan struct{}, 1)
	bob2, err := client.Connect(ctx, url, token(t, "meta", "bob2", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnMessage: func(mt protocol.MessageType, payload any) {
			if rr, ok := payload.(*protocol.RequestResponse); ok && rr.Reason == protocol.RequestNotAllowed {
				refused <- struct{}{}
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob2.Disconnect()
	if err := bob2.UpdateMetadata(nil, &meta, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refused:
	case <-ctx.Done():
		t.Fatal("metadata update without permission was not refused")
	}
}

func TestActiveSpeakerDetection(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "spk", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	speaking := make(chan *protocol.SpeakerInfo, 16)
	bob, err := client.Connect(ctx, url, token(t, "spk", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnSpeakersChanged: func(s []*protocol.SpeakerInfo) {
			for _, sp := range s {
				speaking <- sp
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	_, sender, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for negotiation to learn the audio-level extension ID.
	var extID uint8
	for extID == 0 {
		for _, e := range sender.GetParameters().HeaderExtensions {
			if e.URI == "urn:ietf:params:rtp-hdrext:ssrc-audio-level" {
				extID = uint8(e.ID)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("audio level extension never negotiated")
		case <-time.After(20 * time.Millisecond):
		}
	}
	ext, _ := (&rtp.AudioLevelExtension{Level: 10, Voice: true}).Marshal()
	go func() {
		var seq uint16
		var ts uint32
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				seq++
				ts += 960
				h := rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts}
				_ = h.SetExtension(extID, ext)
				_ = audio.WriteRTP(&rtp.Packet{Header: h, Payload: []byte{0xfc}})
			}
		}
	}()

	aliceSID := alice.LocalParticipant().SID
	for {
		select {
		case sp := <-speaking:
			if sp.SID == aliceSID && sp.Active && sp.Level > 0 {
				return
			}
		case <-ctx.Done():
			t.Fatal("alice was never reported as an active speaker")
		}
	}
}

func TestSimulcastLayerSwitchAndDynacast(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	qualityUpdates := make(chan *protocol.SubscribedQualityUpdate, 8)
	alice, err := client.Connect(ctx, url, token(t, "sim", "alice", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnQualityUpdate: func(u *protocol.SubscribedQualityUpdate) { qualityUpdates <- u }},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	type seen struct {
		layer byte
		sn    uint16
	}
	packets := make(chan seen, 1024)
	bob, err := client.Connect(ctx, url, token(t, "sim", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnTrackSubscribed: func(track *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				if len(pkt.Payload) >= 4 {
					select {
					case packets <- seen{layer: pkt.Payload[3], sn: pkt.SequenceNumber}:
					default:
					}
				}
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	rids := []string{"q", "h", "f"}
	var layers []*webrtc.TrackLocalStaticRTP
	for _, rid := range rids {
		l, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "sim-cam", "sim-stream", webrtc.WithRTPStreamID(rid))
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, l)
	}
	specs := []*protocol.SimulcastLayer{
		{Quality: protocol.QualityLow, Width: 320, Height: 180, RID: "q"},
		{Quality: protocol.QualityMedium, Width: 640, Height: 360, RID: "h"},
		{Quality: protocol.QualityHigh, Width: 1280, Height: 720, RID: "f"},
	}
	info, sender, err := alice.PublishSimulcastTrack(ctx, layers, specs, client.PublishOptions{Width: 1280, Height: 720})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mid              string
		midExtID, ridExt uint8
		ok               bool
	)
	for !ok {
		mid, midExtID, ridExt, ok = alice.SimulcastHeaderInfo(sender)
		select {
		case <-ctx.Done():
			t.Fatal("simulcast never negotiated")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !info.Simulcast || len(info.Layers) != 3 {
		t.Fatalf("track not marked simulcast: %+v", info)
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	for i, l := range layers {
		// Every packet is a VP8 keyframe; byte 3 tags the layer. mid/rid extensions
		// let the server map SSRCs to layers (browsers add them automatically).
		go func() {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			var seq uint16
			var ts uint32
			for {
				select {
				case <-wctx.Done():
					return
				case <-tick.C:
					seq++
					ts += 3000
					h := rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts}
					_ = h.SetExtension(midExtID, []byte(mid))
					_ = h.SetExtension(ridExt, []byte(l.RID()))
					_ = l.WriteRTP(&rtp.Packet{Header: h, Payload: []byte{0x10, 0x00, 0x9d, byte(i), 0x01}})
				}
			}
		}()
	}

	waitLayer := func(want byte) uint16 {
		t.Helper()
		var last *seen
		streak := 0
		hist := map[byte]int{}
		for {
			select {
			case s := <-packets:
				hist[s.layer]++
				if last != nil && s.sn != last.sn+1 {
					t.Fatalf("sequence gap at bob: %d -> %d", last.sn, s.sn)
				}
				cur := s
				last = &cur
				if s.layer == want {
					streak++
					if streak >= 10 {
						return s.sn
					}
				} else {
					streak = 0
				}
			case <-ctx.Done():
				t.Fatalf("never settled on layer %d; received layers histogram: %v", want, hist)
			}
		}
	}
	waitLayer(2) // best layer by default

	// Adaptive stream: a 300x170 tile only needs the low layer.
	if err := bob.SetTrackSettings(&protocol.TrackSettingRequest{TrackSIDs: []string{info.SID}, Width: 300, Height: 170}); err != nil {
		t.Fatal(err)
	}
	waitLayer(0)

	// Dynacast: after the downgrade delay alice is told only "low" is needed.
	for {
		select {
		case u := <-qualityUpdates:
			if u.TrackSID != info.SID {
				continue
			}
			enabled := map[protocol.VideoQuality]bool{}
			for _, q := range u.SubscribedQualities {
				enabled[q.Quality] = q.Enabled
			}
			if enabled[protocol.QualityLow] && !enabled[protocol.QualityMedium] && !enabled[protocol.QualityHigh] {
				return
			}
		case <-ctx.Done():
			t.Fatal("no dynacast quality update")
		}
	}
}

func TestMediaThroughTURNRelay(t *testing.T) {
	port := freeUDPPort(t)
	url := newTestServerWithConfig(t, fmt.Sprintf(
		"rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\nturn: {enabled: true, udp_port: %d, tls_port: 0, relay_range_start: 41000, relay_range_end: 41200}\n", port))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "turn", "alice", nil), client.ConnectOptions{AutoSubscribe: true, ForceRelay: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	ice := alice.JoinResponse().ICEServers
	if len(ice) != 1 || ice[0].Username == "" || !strings.HasPrefix(ice[0].URLs[0], "turn:") {
		t.Fatalf("join must carry TURN credentials, got %+v", ice)
	}

	got := make(chan struct{})
	var once atomic.Bool
	bob, err := client.Connect(ctx, url, token(t, "turn", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, ForceRelay: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnTrackSubscribed: func(track *webrtc.TrackRemote, _ *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
			if _, _, err := track.ReadRTP(); err == nil && once.CompareAndSwap(false, true) {
				close(got)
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
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	select {
	case <-got:
	case <-ctx.Done():
		t.Fatal("no media through TURN relay")
	}
}

func TestResumeAfterSignalDrop(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "resume", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	var received atomic.Int64
	left := make(chan struct{}, 1)
	updates := make(chan *protocol.ParticipantInfo, 32)
	bob, err := client.Connect(ctx, url, token(t, "resume", "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(track *webrtc.TrackRemote, _ *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
				for {
					if _, _, err := track.ReadRTP(); err != nil {
						return
					}
					received.Add(1)
				}
			},
			OnParticipantLeft:   func(*protocol.ParticipantInfo) { left <- struct{}{} },
			OnParticipantUpdate: func(p *protocol.ParticipantInfo) { updates <- p },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	info, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)
	for received.Load() < 10 {
		select {
		case <-ctx.Done():
			t.Fatal("no media before drop")
		case <-time.After(20 * time.Millisecond):
		}
	}

	sid := alice.LocalParticipant().SID
	alice.SimulateSignalDrop()
	time.Sleep(time.Second) // allow resume + ICE restart

	if got := alice.LocalParticipant().SID; got != sid {
		t.Fatalf("resume must keep the SID: %s -> %s", sid, got)
	}
	select {
	case <-alice.Done():
		t.Fatal("alice disconnected instead of resuming")
	default:
	}
	before := received.Load()
	time.Sleep(500 * time.Millisecond)
	if received.Load() <= before {
		t.Fatal("media stopped after resume")
	}
	// Signaling works on the new connection.
	if err := alice.SetTrackMuted(info.SID, true); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case p := <-updates:
			if p.SID == sid && len(p.Tracks) == 1 && p.Tracks[0].Muted {
				select {
				case <-left:
					t.Fatal("bob saw alice leave during resume")
				default:
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("no update after resume")
		}
	}
}

func TestSubscriptionPermission(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "perm", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	// Only carol may subscribe to alice's tracks.
	if err := alice.SetSubscriptionPermission(false, &protocol.TrackPermission{ParticipantIdentity: "carol", AllTracks: true}); err != nil {
		t.Fatal(err)
	}

	join := func(identity string, perms chan *protocol.SubscriptionPermissionUpdate, got chan string) *client.Room {
		r, err := client.Connect(ctx, url, token(t, "perm", identity, nil), client.ConnectOptions{
			AutoSubscribe: true, Logger: testLogger(),
			Callbacks: client.Callbacks{
				OnTrackSubscribed: func(track *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
					if _, _, err := track.ReadRTP(); err == nil {
						got <- info.SID
					}
				},
				OnSubscriptionPermission: func(u *protocol.SubscriptionPermissionUpdate) { perms <- u },
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	bobPerms, bobGot := make(chan *protocol.SubscriptionPermissionUpdate, 8), make(chan string, 8)
	carolPerms, carolGot := make(chan *protocol.SubscriptionPermissionUpdate, 8), make(chan string, 8)
	bob := join("bob", bobPerms, bobGot)
	defer bob.Disconnect()
	carol := join("carol", carolPerms, carolGot)
	defer carol.Disconnect()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "s")
	info, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc}, 960)

	expectPerm := func(ch chan *protocol.SubscriptionPermissionUpdate, allowed bool) {
		t.Helper()
		select {
		case u := <-ch:
			if u.TrackSID != info.SID || u.Allowed != allowed || u.ParticipantSID != alice.LocalParticipant().SID {
				t.Fatalf("unexpected permission update %+v (want allowed=%v)", u, allowed)
			}
		case <-ctx.Done():
			t.Fatalf("no permission update (want allowed=%v)", allowed)
		}
	}
	expectMedia := func(ch chan string) {
		t.Helper()
		select {
		case sid := <-ch:
			if sid != info.SID {
				t.Fatalf("got media for %s", sid)
			}
		case <-ctx.Done():
			t.Fatal("no media")
		}
	}

	expectMedia(carolGot)
	expectPerm(bobPerms, false)
	select {
	case <-bobGot:
		t.Fatal("bob received a denied track")
	case <-time.After(500 * time.Millisecond):
	}
	select {
	case u := <-carolPerms:
		t.Fatalf("carol should get no permission update, got %+v", u)
	default:
	}

	// Open to everyone: bob is subscribed automatically.
	if err := alice.SetSubscriptionPermission(true); err != nil {
		t.Fatal(err)
	}
	expectPerm(bobPerms, true)
	expectMedia(bobGot)

	// Restrict again: bob loses access, carol keeps it.
	if err := alice.SetSubscriptionPermission(false, &protocol.TrackPermission{ParticipantIdentity: "carol", TrackSIDs: []string{info.SID}}); err != nil {
		t.Fatal(err)
	}
	expectPerm(bobPerms, false)
	select {
	case u := <-carolPerms:
		t.Fatalf("carol should keep access, got %+v", u)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestTokenRefresh(t *testing.T) {
	// No clock-skew leeway, so the original 4 s token is truly expired at resume time.
	url := newTestServerWithConfig(t, "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\nauth: {clock_skew: 1ms}\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tok, err := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity("alice").
		SetGrants(&auth.Grants{RoomJoin: true, Room: "refresh"}).SetValidFor(4 * time.Second).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	refreshed := make(chan string, 4)
	room, err := client.Connect(ctx, url, tok, client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnTokenRefreshed: func(s string) { refreshed <- s }},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer room.Disconnect()

	var fresh string
	select {
	case fresh = <-refreshed:
	case <-ctx.Done():
		t.Fatal("no refresh_token")
	}
	v := auth.NewVerifier(auth.MapKeyProvider{config.DevAPIKey: config.DevAPISecret}, 0, 0)
	_, claims, err := v.Verify(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Identity != "alice" || claims.Grants == nil || claims.Grants.Room != "refresh" || !claims.Grants.RoomJoin {
		t.Fatalf("bad refreshed claims: %+v", claims)
	}
	if room.Token() != fresh {
		t.Fatal("client did not store the refreshed token")
	}
	// After the original token expires, a resume must still succeed using the fresh one.
	time.Sleep(3 * time.Second)
	sid := room.LocalParticipant().SID
	room.SimulateSignalDrop()
	time.Sleep(time.Second)
	select {
	case <-room.Done():
		t.Fatal("resume with refreshed token failed")
	default:
	}
	if room.LocalParticipant().SID != sid {
		t.Fatal("SID changed on resume")
	}
}

func TestConnectionQualityBroadcast(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	got := make(chan *protocol.ConnectionQualityUpdate, 4)
	alice, err := client.Connect(ctx, url, token(t, "cq", "alice", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnMessage: func(mt protocol.MessageType, payload any) {
			if u, ok := payload.(*protocol.ConnectionQualityUpdate); ok {
				got <- u
			}
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	select {
	case u := <-got:
		if len(u.Updates) != 1 || u.Updates[0].ParticipantSID != alice.LocalParticipant().SID ||
			u.Updates[0].Quality != protocol.QualityExcellent || u.Updates[0].Score != 5 {
			t.Fatalf("unexpected quality update %+v", u.Updates[0])
		}
	case <-ctx.Done():
		t.Fatal("no connection_quality broadcast")
	}
}

// A subscription to a track whose media hasn't arrived yet (add_track only;
// its SID is known to the publisher and the server API, e.g. egress) is
// remembered and applied when the media starts.
func TestSubscribeBeforeMedia(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	errs := make(chan string, 4)
	got := make(chan string, 4)
	sub, err := client.Connect(ctx, url, token(t, "early", "sub", nil), client.ConnectOptions{AutoSubscribe: false, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(_ *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) { got <- info.SID },
			OnMessage: func(mt protocol.MessageType, payload any) {
				if r, ok := payload.(*protocol.SubscriptionResponse); ok && r.Error != "" {
					errs <- r.Error
				}
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Disconnect()
	pub, err := client.Connect(ctx, url, token(t, "early", "pub", nil), client.DefaultConnectOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Disconnect()

	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "stream")
	if err != nil {
		t.Fatal(err)
	}
	info, _, err := pub.PublishTrack(ctx, track, client.PublishOptions{Name: "mic", Source: protocol.SourceMicrophone})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.SetSubscribed([]string{info.SID}, true); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-errs:
		t.Fatalf("subscription refused: %s", e)
	case sid := <-got:
		t.Fatalf("subscribed to %s before any media", sid)
	case <-time.After(500 * time.Millisecond):
	}
	go writeLoop(ctx, track, []byte{0xf8, 0xff, 0xfe}, 960)
	select {
	case sid := <-got:
		if sid != info.SID {
			t.Fatalf("got %s want %s", sid, info.SID)
		}
	case e := <-errs:
		t.Fatalf("subscription refused: %s", e)
	case <-ctx.Done():
		t.Fatal("never subscribed after media started")
	}
}
