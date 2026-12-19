package rtc

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// discardSink drops everything; fuzzing must not grow memory per input.
type discardSink struct{}

func (discardSink) Send(protocol.MessageType, any) error { return nil }
func (discardSink) Close()                               {}

// fuzzRoom is one room shared by every input of a fuzz process. alice gets the
// fuzzed messages; bob is there so broadcasts, subscriptions and data relay
// have a second participant to reach.
type fuzzRoom struct {
	mu   sync.Mutex
	room *Room
	rm   *RoomManager
	wc   *WebRTCConfig
	cfg  *config.Config
}

var (
	fuzzOnce  sync.Once
	fuzzState *fuzzRoom
)

func sharedFuzzRoom(t testing.TB) *fuzzRoom {
	fuzzOnce.Do(func() {
		cfg := config.Default()
		cfg.RTC.UDPPort, cfg.RTC.TCPPort = 0, 0
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		wc, err := NewWebRTCConfig(cfg, log)
		if err != nil {
			t.Fatalf("webrtc config: %v", err)
		}
		fuzzState = &fuzzRoom{rm: NewRoomManager(cfg, wc, "fuzz-node", NopRoomListener{}, log), wc: wc, cfg: cfg}
	})
	return fuzzState
}

// participant returns a live participant with this identity, joining (and
// re-creating the room) when a previous input made it leave.
func (f *fuzzRoom) participant(t testing.TB, identity string) *Participant {
	if f.room == nil || f.room.IsClosed() {
		r, err := f.rm.GetOrCreateRoom("fuzz", true, nil)
		if err != nil {
			t.Fatalf("room: %v", err)
		}
		f.room = r
	}
	if p := f.room.GetParticipant(identity); p != nil && !p.IsClosed() {
		return p
	}
	yes := true
	p, err := f.room.Join(ParticipantParams{
		Identity: identity,
		Grants: &auth.Grants{RoomJoin: true, Room: "fuzz", CanPublish: &yes, CanSubscribe: &yes,
			CanPublishData: &yes, CanUpdateOwnMetadata: true},
		Sink:          discardSink{},
		WebRTC:        f.wc,
		Config:        f.cfg,
		AutoSubscribe: true,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("join %s: %v", identity, err)
	}
	return p
}

// addFixtureSeeds adds every client message fixture as a seed input.
func addFixtureSeeds(f *testing.F) {
	files, _ := filepath.Glob("../protocol/testdata/client/*.json")
	for _, name := range files {
		if b, err := os.ReadFile(name); err == nil {
			f.Add(b)
		}
	}
}

// FuzzHandleClientMessage sends arbitrary signaling frames through the same
// path as the WebSocket read loop: decode, then Participant.HandleMessage on
// a joined participant in a room with another participant. Any panic or race
// here would take down every room on the node.
func FuzzHandleClientMessage(f *testing.F) {
	addFixtureSeeds(f)
	f.Add([]byte(`{"type":"add_track","payload":{"cid":"c1","type":"video","source":"camera","simulcast_layers":[{"quality":"high","width":1280,"height":720},{"quality":"low","width":-1,"height":0}]}}`))
	f.Add([]byte(`{"type":"subscription","payload":{"track_sids":["TR_x","","TR_x"],"subscribe":true}}`))
	f.Add([]byte(`{"type":"subscription_permission","payload":{"all_participants":false,"track_permissions":[{"participant_identity":"bob","track_sids":["TR_x"]}]}}`))
	f.Add([]byte(`{"type":"track_setting","payload":{"track_sids":["TR_x"],"disabled":false,"quality":"high","width":99999,"height":-5,"fps":0}}`))
	f.Add([]byte(`{"type":"update_metadata","payload":{"metadata":"m","name":"n","attributes":{"a":"b","":""}}}`))
	f.Add([]byte(`{"type":"trickle","payload":{"target":"subscriber","candidate":"{\"candidate\":\"candidate:1 1 udp 1 1.2.3.4 9 typ host\"}"}}`))
	f.Add([]byte(`{"type":"offer","payload":{"type":"offer","sdp":"v=0\r\no=- 0 0 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"}}`))
	f.Add([]byte(`{"type":"leave","payload":{}}`))
	f.Add([]byte(`{"type":"mute","payload":null}`))

	fr := sharedFuzzRoom(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		alice := fr.participant(t, "alice")
		fr.participant(t, "bob")
		mt, payload, err := protocol.DecodeClientMessage(data)
		if err != nil {
			return
		}
		alice.HandleMessage(mt, payload)
	})
}

// FuzzRoomData relays arbitrary data channel frames from alice to bob, as the
// server does for every packet a client sends on _reliable/_lossy.
func FuzzRoomData(f *testing.F) {
	b, _ := protocol.MarshalDataPacket(&protocol.DataPacket{Kind: protocol.DataKindChat,
		Header: protocol.DataHeader{Topic: "chat", DestinationIdentities: []string{"bob", "nobody"}}, Payload: []byte("hi")})
	f.Add(b, true)
	f.Add([]byte{1, 4, 0, 2, '{', '}'}, false)
	fr := sharedFuzzRoom(f)
	f.Fuzz(func(t *testing.T, data []byte, reliable bool) {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		alice := fr.participant(t, "alice")
		fr.participant(t, "bob")
		fr.room.handleData(alice, reliable, data)
	})
}
