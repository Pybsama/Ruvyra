package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/agents"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeOpenAI implements the two Realtime endpoints the bridge uses. Its peer
// echoes the audio it receives and, once audio flows, sends one user and one
// assistant transcript on oai-events.
type fakeOpenAI struct {
	t       *testing.T
	mu      sync.Mutex
	session map[string]any
	pcs     []*webrtc.PeerConnection
}

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/realtime/client_secrets":
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, `{"error":{"message":"bad key"}}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Session map[string]any `json:"session"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.session = body.Session
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"value": "ek_test", "expires_at": time.Now().Add(time.Minute).Unix()})
	case "/v1/realtime/calls":
		if r.Header.Get("Authorization") != "Bearer ek_test" || r.Header.Get("Content-Type") != "application/sdp" {
			http.Error(w, "bad call auth", http.StatusUnauthorized)
			return
		}
		offer, _ := io.ReadAll(r.Body)
		answer, err := f.answer(string(offer))
		if err != nil {
			f.t.Errorf("fake openai: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, answer)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeOpenAI) answer(offer string) (string, error) {
	api, err := newOpusAPI()
	if err != nil {
		return "", err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	f.pcs = append(f.pcs, pc)
	f.mu.Unlock()
	echo, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "model", "model")
	if err != nil {
		return "", err
	}
	dcOpen := make(chan *webrtc.DataChannel, 1)
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() == "oai-events" {
			dc.OnOpen(func() { dcOpen <- dc })
		}
	})
	audio := make(chan struct{})
	var audioOnce sync.Once
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			audioOnce.Do(func() { close(audio) })
			_ = echo.WriteRTP(pkt)
		}
	})
	go func() {
		dc := <-dcOpen
		<-audio
		for _, ev := range []map[string]any{
			{"type": "session.created"},
			{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_user", "content_index": 0, "transcript": "hello assistant"},
			{"type": "response.output_audio_transcript.done", "item_id": "item_bot", "response_id": "resp_1", "transcript": "hi there"},
		} {
			b, _ := json.Marshal(ev)
			_ = dc.SendText(string(b))
		}
	}()
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	if _, err := pc.AddTrack(echo); err != nil {
		return "", err
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(ans); err != nil {
		return "", err
	}
	<-done
	return pc.LocalDescription().SDP, nil
}

func (f *fakeOpenAI) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pc := range f.pcs {
		_ = pc.Close()
	}
}

func TestVoiceAssistantBridge(t *testing.T) {
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n" +
		"room: {auto_create: true, departure_timeout: 1, empty_timeout: 30}\n"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	defer func() {
		srv.Close()
		hs.Close()
	}()
	fake := &fakeOpenAI{t: t}
	oai := httptest.NewServer(fake)
	defer oai.Close()
	defer fake.close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := &Assistant{Log: quietLog(), Realtime: RealtimeConfig{BaseURL: oai.URL + "/v1", APIKey: "sk-test", Voice: "verse"}}
	a.Realtime.defaults()
	w := agents.NewWorker(agents.WorkerOptions{URL: hs.URL, APIKey: config.DevAPIKey, APISecret: config.DevAPISecret,
		AgentName: "voice-assistant", MaxJobs: 2, Entrypoint: a.Entrypoint, Logger: quietLog()})
	wctx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = w.Run(wctx)
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()
	select {
	case <-w.Registered():
	case <-ctx.Done():
		t.Fatal("worker did not register")
	}

	// Alice asks for the assistant through her token's room_config.
	tok, err := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity("alice").SetName("Alice").
		SetGrants(&auth.Grants{RoomJoin: true, Room: "support"}).
		SetRoomConfig(&auth.RoomConfiguration{Agents: []auth.RoomAgentDispatch{{AgentName: "voice-assistant"}}}).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte{0xf8, 0xff, 0xfe, 0x42, 0x42}
	echoed := make(chan *protocol.ParticipantInfo, 1)
	transcripts := make(chan Transcript, 4)
	var echoOnce sync.Once
	alice, err := client.Connect(ctx, hs.URL, tok, client.ConnectOptions{AutoSubscribe: true, Logger: quietLog(), Callbacks: client.Callbacks{
		OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *protocol.TrackInfo, p *protocol.ParticipantInfo) {
			go func() {
				for {
					pkt, _, err := tr.ReadRTP()
					if err != nil {
						return
					}
					if bytes.Equal(pkt.Payload, marker) {
						echoOnce.Do(func() { echoed <- p })
					}
				}
			}()
		},
		OnDataReceived: func(pkt *protocol.DataPacket) {
			if pkt.Kind != protocol.DataKindTranscription {
				return
			}
			var tr Transcript
			if err := json.Unmarshal(pkt.Payload, &tr); err != nil {
				t.Errorf("transcript payload %q: %v", pkt.Payload, err)
				return
			}
			transcripts <- tr
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mic, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := alice.PublishTrack(ctx, mic, client.PublishOptions{Name: "mic", Source: protocol.SourceMicrophone}); err != nil {
		t.Fatal(err)
	}
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			_ = mic.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: uint16(i), Timestamp: uint32(i) * 960}, Payload: marker})
		}
	}()

	// Alice's own Opus frames come back as the assistant's voice: RTP was
	// copied both ways, never decoded.
	select {
	case p := <-echoed:
		if p.Kind != protocol.KindAgent || p.Identity == "alice" {
			t.Fatalf("echo from %+v", p)
		}
	case <-ctx.Done():
		t.Fatal("no audio back from the assistant")
	}
	got := map[string]Transcript{}
	for len(got) < 2 {
		select {
		case tr := <-transcripts:
			got[tr.Text] = tr
		case <-ctx.Done():
			t.Fatalf("transcripts: %+v", got)
		}
	}
	if u := got["hello assistant"]; u.ParticipantIdentity != "alice" || u.SegmentID != "item_user" || !u.Final {
		t.Fatalf("user transcript %+v", u)
	}
	if b := got["hi there"]; b.ParticipantIdentity == "alice" || b.ParticipantIdentity == "" || b.SegmentID != "item_bot" {
		t.Fatalf("assistant transcript %+v", b)
	}

	// The session config reached OpenAI through the client secret.
	fake.mu.Lock()
	sess := fake.session
	fake.mu.Unlock()
	audio, _ := sess["audio"].(map[string]any)
	in, _ := audio["input"].(map[string]any)
	out, _ := audio["output"].(map[string]any)
	td, _ := in["turn_detection"].(map[string]any)
	if sess["model"] != "gpt-realtime-2.1" || sess["type"] != "realtime" || td["type"] != "server_vad" || out["voice"] != "verse" || in["transcription"] == nil {
		t.Fatalf("session config %+v", sess)
	}

	// The linked participant leaves: the job ends.
	alice.Disconnect()
	deadline := time.Now().Add(10 * time.Second)
	for w.ActiveJobs() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("job still running after alice left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRealtimeErrorsDontLeakKey(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"Incorrect API key provided"}}`, http.StatusUnauthorized)
	}))
	defer fake.Close()
	cfg := &RealtimeConfig{BaseURL: fake.URL, APIKey: "sk-secret-value"}
	cfg.defaults()
	_, err := cfg.clientSecret(context.Background())
	if err == nil || bytes.Contains([]byte(err.Error()), []byte("sk-secret-value")) {
		t.Fatalf("err %v", err)
	}
}
