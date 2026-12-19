package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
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

func startServer(t *testing.T) string {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n"})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := service.NewServer(cfg, log)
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

// runCLI runs the CLI in-process and returns exit code, stdout, stderr.
func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestTokenCreate(t *testing.T) {
	code, out, errs := runCLI(t, "token", "create", "-room", "demo", "-identity", "alice", "-name", "Alice", "-can-publish=false", "-ttl", "1h")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	v := auth.NewVerifier(auth.MapKeyProvider{config.DevAPIKey: config.DevAPISecret}, 24*time.Hour, time.Second)
	_, c, err := v.Verify(strings.TrimSpace(out))
	if err != nil {
		t.Fatal(err)
	}
	if c.Identity != "alice" || c.Name != "Alice" || !c.CanJoinRoom("demo") || c.Grants.GetCanPublish() || !c.Grants.GetCanSubscribe() {
		t.Fatalf("claims %+v grants %+v", c, c.Grants)
	}
	if ttl := time.Until(c.Expiry); ttl < 59*time.Minute || ttl > time.Hour {
		t.Fatalf("ttl %v", ttl)
	}
	// Admin token, flags after the subcommand in any order.
	code, out, _ = runCLI(t, "token", "create", "-admin", "-room", "demo")
	if _, c, err = v.Verify(strings.TrimSpace(out)); code != 0 || err != nil || !c.CanAdminRoom("demo") || c.Grants.RoomJoin {
		t.Fatalf("admin token: %d %v %+v", code, err, c)
	}
	// room_config agents.
	code, out, _ = runCLI(t, "token", "create", "-room", "demo", "-identity", "bob", "-agent", "voice-assistant, helper")
	if _, c, err = v.Verify(strings.TrimSpace(out)); code != 0 || err != nil || c.RoomConfig == nil || len(c.RoomConfig.Agents) != 2 ||
		c.RoomConfig.Agents[0].AgentName != "voice-assistant" || c.RoomConfig.Agents[1].AgentName != "helper" {
		t.Fatalf("agent token: %d %v %+v", code, err, c)
	}
	if code, _, errs := runCLI(t, "token", "create"); code != 2 || !strings.Contains(errs, "nothing to grant") {
		t.Fatalf("empty grants: %d %q", code, errs)
	}
}

func TestUsage(t *testing.T) {
	if code, _, _ := runCLI(t); code != 2 {
		t.Fatalf("no args: %d", code)
	}
	if code, _, errs := runCLI(t, "room", "explode"); code != 2 || !strings.Contains(errs, `unknown command "room explode"`) {
		t.Fatalf("unknown: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, "room", "create", "-url", "http://127.0.0.1:1"); code != 2 {
		t.Fatalf("missing name: %d", code)
	}
	if code, out, _ := runCLI(t, "help"); code != 0 || !strings.Contains(out, "participant mute") {
		t.Fatalf("help: %d", code)
	}
	if code, _, _ := runCLI(t, "room", "list", "-h"); code != 0 {
		t.Fatalf("-h: %d", code)
	}
}

func TestRoomAndParticipantCommands(t *testing.T) {
	url := startServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	code, out, errs := runCLI(t, "room", "create", "demo", "-url", url, "-metadata", "m1", "-max-participants", "5", "-json")
	if code != 0 {
		t.Fatalf("room create: %d %s", code, errs)
	}
	var room protocol.Room
	if err := json.Unmarshal([]byte(out), &room); err != nil || room.Name != "demo" || room.Metadata != "m1" || room.MaxParticipants != 5 {
		t.Fatalf("room create output %q: %v", out, err)
	}
	if code, out, _ := runCLI(t, "room", "list", "-url", url); code != 0 || !strings.Contains(out, "NAME") || !strings.Contains(out, "demo") {
		t.Fatalf("room list: %d %q", code, out)
	}

	// Alice joins with a CLI token and publishes audio.
	_, tok, _ := runCLI(t, "token", "create", "-room", "demo", "-identity", "alice")
	alice, err := client.Connect(ctx, url, strings.TrimSpace(tok), client.ConnectOptions{AutoSubscribe: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "alice")
	tr, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{Name: "mic"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111}, Payload: []byte{0xfc}}
		for ctx.Err() == nil {
			pkt.SequenceNumber++
			pkt.Timestamp += 960
			_ = audio.WriteRTP(pkt)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, out, _ = runCLI(t, "participant", "list", "-url", url, "-room", "demo")
		if strings.Contains(out, tr.SID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("participant list never showed the track: %q", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(out, "alice") || !strings.Contains(out, "microphone") {
		t.Fatalf("participant list: %q", out)
	}

	if code, out, errs := runCLI(t, "participant", "mute", "-url", url, "-room", "demo", "-identity", "alice", "-track", tr.SID); code != 0 || !strings.Contains(out, ": muted") {
		t.Fatalf("mute: %d %q %q", code, out, errs)
	}
	if code, out, _ := runCLI(t, "participant", "mute", "-url", url, "-room", "demo", "-identity", "alice", "-track", tr.SID, "-unmute"); code != 0 || !strings.Contains(out, "unmute requested") {
		t.Fatalf("unmute: %d %q", code, out)
	}
	if code, _, errs := runCLI(t, "participant", "remove", "-url", url, "-room", "demo", "-identity", "nobody"); code != 1 || !strings.Contains(errs, "not_found") {
		t.Fatalf("remove unknown: %d %q", code, errs)
	}
	if code, out, _ := runCLI(t, "participant", "remove", "-url", url, "-room", "demo", "-identity", "alice"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove: %d %q", code, out)
	}
	select {
	case <-alice.Done():
	case <-ctx.Done():
		t.Fatal("alice not disconnected")
	}

	// Agent dispatch: accepted without a worker (it waits for one), listed, deleted.
	code, out, errs = runCLI(t, "dispatch", "create", "-room", "demo", "-agent", "voice-assistant", "-metadata", "m", "-url", url, "-json")
	var d protocol.AgentDispatch
	if code != 0 || json.Unmarshal([]byte(out), &d) != nil || !strings.HasPrefix(d.ID, "AD_") || d.AgentName != "voice-assistant" {
		t.Fatalf("dispatch create: %d %q %q", code, out, errs)
	}
	if code, out, _ := runCLI(t, "dispatch", "list", "-room", "demo", "-url", url); code != 0 || !strings.Contains(out, d.ID) || !strings.Contains(out, "voice-assistant") {
		t.Fatalf("dispatch list: %d %q", code, out)
	}
	if code, out, _ := runCLI(t, "dispatch", "delete", d.ID, "-room", "demo", "-url", url); code != 0 || !strings.Contains(out, "deleted") {
		t.Fatalf("dispatch delete: %d %q", code, out)
	}
	if code, _, errs := runCLI(t, "dispatch", "delete", d.ID, "-room", "demo", "-url", url); code != 1 || !strings.Contains(errs, "not_found") {
		t.Fatalf("dispatch delete again: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, "dispatch", "create", "-url", url); code != 2 {
		t.Fatalf("dispatch create without room: %d", code)
	}
	if code, _, errs := runCLI(t, "room", "delete", "demo", "-url", url); code != 0 {
		t.Fatalf("room delete: %d %s", code, errs)
	}
	if code, out, _ := runCLI(t, "room", "list", "-url", url, "-json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("room list after delete: %d %q", code, out)
	}
	if code, _, errs := runCLI(t, "room", "list", "-url", url, "-api-secret", "wrong"); code != 1 || !strings.Contains(errs, "unauthenticated") {
		t.Fatalf("wrong secret: %d %q", code, errs)
	}
	// The egress service exists; no worker is connected, so starting fails.
	if code, out, errs := runCLI(t, "egress", "list", "-url", url, "-json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("egress list: %d %q %q", code, out, errs)
	}
	if code, _, _ := runCLI(t, "egress", "start", "-url", url, "-room", "demo"); code != 2 {
		t.Fatalf("egress start without outputs: %d", code)
	}
	if code, _, errs := runCLI(t, "egress", "start", "-url", url, "-room", "demo", "-file", "x.mp4"); code != 1 || errs == "" {
		t.Fatalf("egress start without worker: %d %q", code, errs)
	}
}
