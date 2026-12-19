//go:build live

package test

import (
	"context"
	"flag"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// liveURL points at a running dev server (keys devkey/secret), e.g.
//
//	scripts/dgo.sh test -tags live -run TestLive ./test/ -args -url=http://192.168.1.10:7880
var liveURL = flag.String("url", "http://localhost:7880", "running Ruvyra dev server")

// liveURL2 is a second node of the same cluster (deploy/docker-compose.cluster.yml).
var liveURL2 = flag.String("url2", "http://localhost:7890", "second node of a running Ruvyra dev cluster")

// TestLiveTwoParticipants joins two clients to a running server and checks
// that media and data flow between them through the real network path.
func TestLiveTwoParticipants(t *testing.T) {
	liveTwo(t, *liveURL, *liveURL, "live-check")
}

// TestLiveCluster joins one client per node of a running two-node cluster:
// whichever node does not own the room proxies its client's signaling.
func TestLiveCluster(t *testing.T) {
	room := fmt.Sprintf("live-cluster-%d", time.Now().UnixNano())
	liveTwo(t, *liveURL, *liveURL2, room)
	// The room must be listed (cluster-wide) by both nodes.
	tok := apiToken(t, &auth.Grants{RoomList: true})
	for _, u := range []string{*liveURL, *liveURL2} {
		var rooms protocol.ListRoomsResponse
		if st, code := call(t, u, "RoomService/ListRooms", tok, &protocol.ListRoomsRequest{Names: []string{room}}, &rooms); st != 200 || len(rooms.Rooms) != 1 {
			t.Fatalf("ListRooms on %s: %d %s, %d rooms (want 1)", u, st, code, len(rooms.Rooms))
		}
	}
}

func liveTwo(t *testing.T, urlAlice, urlBob, room string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, urlAlice, token(t, room, "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger()})
	if err != nil {
		t.Fatal("alice connect:", err)
	}
	defer alice.Disconnect()

	gotAudio := make(chan struct{})
	gotData := make(chan string, 1)
	var once atomic.Bool
	bob, err := client.Connect(ctx, urlBob, token(t, room, "bob", nil), client.ConnectOptions{
		AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
				for {
					if _, _, err := tr.ReadRTP(); err != nil {
						return
					}
					if once.CompareAndSwap(false, true) {
						close(gotAudio)
					}
				}
			},
			OnDataReceived: func(p *protocol.DataPacket) {
				select {
				case gotData <- string(p.Payload):
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatal("bob connect:", err)
	}
	defer bob.Disconnect()

	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "alice")
	if _, _, err := alice.PublishTrack(ctx, audio, client.PublishOptions{Name: "mic"}); err != nil {
		t.Fatal("publish:", err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go writeLoop(wctx, audio, []byte{0xfc, 0xff, 0xfe}, 960)

	select {
	case <-gotAudio:
		t.Log("bob receives alice's audio")
	case <-ctx.Done():
		t.Fatal("bob never received audio: media path (UDP 7882 / TCP 7881) is not reachable")
	}

	if err := alice.WaitDataReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := bob.WaitDataReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := alice.PublishData([]byte("hello bob"), client.DataOptions{Reliable: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-gotData:
		t.Log("bob receives data:", msg)
	case <-ctx.Done():
		t.Fatal("bob never received data")
	}
}

var (
	liveAgent       = flag.String("agent", "voice-assistant", "agent name for TestLiveAgentDispatch")
	liveExpectVoice = flag.Bool("expect-voice", false, "TestLiveAgentDispatch: also wait for the agent's audio (needs a working OpenAI key)")
)

// TestLiveAgentDispatch dispatches an agent into a fresh room of a running
// server (compose profile "agents") and waits for it to join; with
// -expect-voice it also waits for audio from the agent.
func TestLiveAgentDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	room := fmt.Sprintf("live-agent-%d", time.Now().UnixNano())
	joined := make(chan *protocol.ParticipantInfo, 4)
	voice := make(chan struct{})
	var voiceOnce atomic.Bool
	alice, err := client.Connect(ctx, *liveURL, token(t, room, "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{
			OnParticipantUpdate: func(p *protocol.ParticipantInfo) {
				if p.Kind == protocol.KindAgent {
					joined <- p
				}
			},
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *protocol.TrackInfo, p *protocol.ParticipantInfo) {
				if p.Kind != protocol.KindAgent {
					return
				}
				if _, _, err := tr.ReadRTP(); err == nil && voiceOnce.CompareAndSwap(false, true) {
					close(voice)
				}
			},
		}})
	if err != nil {
		t.Fatal("connect:", err)
	}
	defer alice.Disconnect()
	publishAudio(t, ctx, alice, "")

	var d protocol.AgentDispatch
	tok := apiToken(t, &auth.Grants{RoomAdmin: true, Room: room})
	if st, code := call(t, *liveURL, "AgentDispatchService/CreateDispatch", tok, &protocol.CreateAgentDispatchRequest{Room: room, AgentName: *liveAgent}, &d); st != 200 {
		t.Fatalf("CreateDispatch: %d %s", st, code)
	}
	select {
	case p := <-joined:
		t.Logf("agent %q joined (dispatch %s)", p.Identity, d.ID)
	case <-ctx.Done():
		t.Fatal("no agent joined: is a worker registered for " + *liveAgent + "?")
	}
	if *liveExpectVoice {
		select {
		case <-voice:
			t.Log("audio from the agent")
		case <-ctx.Done():
			t.Fatal("no audio from the agent")
		}
	}
}
