package test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/egress/pipeline"
	"github.com/sonambharti/Ruvyra/egress/worker"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

// fakePipeline stands in for ffmpeg/Chromium: it joins with the recorder
// token like a real pipeline, reports active and "records" until stopped or
// disconnected (the room closed).
type fakePipeline struct {
	p       *pipeline.Params
	joined  chan *client.Room
	updates chan []string
}

func (f *fakePipeline) Run(ctx context.Context, report pipeline.Reporter) (*protocol.EgressInfo, error) {
	room, err := client.Connect(ctx, f.p.URL, f.p.Token, client.ConnectOptions{AutoSubscribe: false, Logger: testLogger()})
	if err != nil {
		return nil, err
	}
	defer room.Disconnect()
	f.joined <- room
	report(&protocol.EgressInfo{Status: protocol.EgressActive, StartedAt: time.Now().UnixMilli(),
		StreamResults: []*protocol.StreamInfo{{URL: "rtmp://live.example.com/app/secretkey", Status: protocol.StreamOutputActive}}})
	select {
	case <-ctx.Done():
	case <-room.Done():
	}
	return &protocol.EgressInfo{FileResults: []*protocol.FileInfo{{Filename: f.p.EgressID + ".mp4", Size: 42, Duration: 1000}}}, nil
}

func (f *fakePipeline) UpdateStream(add, remove []string) error {
	f.updates <- append(append([]string{}, add...), remove...)
	return nil
}

type fakeFactory struct {
	pipes chan *fakePipeline
}

func (ff *fakeFactory) new(p *pipeline.Params) (pipeline.Pipeline, error) {
	f := &fakePipeline{p: p, joined: make(chan *client.Room, 1), updates: make(chan []string, 4)}
	ff.pipes <- f
	return f, nil
}

func startWorker(t *testing.T, ctx context.Context, url string, srv *service.Server, ff *fakeFactory) context.CancelFunc {
	t.Helper()
	wctx, cancel := context.WithCancel(ctx)
	w := worker.New(worker.Config{ServerURL: url, APIKey: config.DevAPIKey, APISecret: config.DevAPISecret, Capacity: 8,
		NewPipeline: ff.new, Logger: testLogger()})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(wctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(srv.Workers().Workers(protocol.WorkerTypeEgress)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("egress worker did not register")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cancel
}

func apiCode(err error) string {
	var ae *ruvyra.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return "?"
}

func waitEgress(t *testing.T, ctx context.Context, ec *ruvyra.EgressClient, id string, want protocol.EgressStatus) *protocol.EgressInfo {
	t.Helper()
	for {
		items, err := ec.ListEgress(ctx, &protocol.ListEgressRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.EgressID == id && it.Status == want {
				return it
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("egress %s never reached %s (have %+v)", id, want, items)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func publishAudio(t *testing.T, ctx context.Context, room *client.Room, enc protocol.Encryption) *protocol.TrackInfo {
	t.Helper()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "stream")
	if err != nil {
		t.Fatal(err)
	}
	info, _, err := room.PublishTrack(ctx, track, client.PublishOptions{Name: "mic", Source: protocol.SourceMicrophone, Encryption: enc})
	if err != nil {
		t.Fatal(err)
	}
	go writeLoop(ctx, track, []byte{0xf8, 0xff, 0xfe}, 960)
	return info
}

// waitMedia waits until the server has media for a track (its codec is known):
// until then the track is pending and track egress refuses it.
func waitMedia(t *testing.T, ctx context.Context, url, room, identity, sid string) {
	t.Helper()
	tok := apiToken(t, &auth.Grants{RoomAdmin: true, Room: room})
	for {
		var p protocol.ParticipantInfo
		if code, _ := call(t, url, "RoomService/GetParticipant", tok, &protocol.ParticipantRequest{Room: room, Identity: identity}, &p); code == http.StatusOK {
			for _, tr := range p.Tracks {
				if tr.SID == sid && tr.MimeType != "" {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("track %s never got media", sid)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestEgressService(t *testing.T) {
	hookEvents := make(chan *protocol.WebhookEvent, 64)
	v := auth.NewVerifier(auth.MapKeyProvider{config.DevAPIKey: config.DevAPISecret}, 0, time.Minute)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if _, err := v.VerifyWebhook(r.Header.Get("Authorization"), body); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var ev protocol.WebhookEvent
		_ = json.Unmarshal(body, &ev)
		if ev.EgressInfo != nil {
			hookEvents <- &ev
		}
	}))
	defer hook.Close()

	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n" +
		"room: {auto_create: true, departure_timeout: 1, empty_timeout: 30}\n" +
		"webhook: {api_key: " + config.DevAPIKey + ", urls: [" + strconv.Quote(hook.URL) + "]}\n"})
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
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
	})
	url := hs.URL
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ec := ruvyra.NewEgressClient(url, config.DevAPIKey, config.DevAPISecret)

	recording := make(chan bool, 16)
	alice, err := client.Connect(ctx, url, token(t, "rec", "alice", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnRoomUpdate: func(r *protocol.Room) { recording <- r.ActiveRecording }}})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()
	mic := publishAudio(t, ctx, alice, "")
	waitMedia(t, ctx, url, "rec", "alice", mic.SID)

	composite := &protocol.RoomCompositeEgressRequest{RoomName: "rec", FileOutputs: []*protocol.EncodedFileOutput{{Filepath: "{room_name}.mp4"}},
		StreamOutputs: []*protocol.StreamOutput{{URLs: []string{"rtmp://live.example.com/app/secretkey"}}}}

	// Without a worker the call is refused.
	if _, err := ec.StartRoomCompositeEgress(ctx, composite); apiCode(err) != protocol.APIErrUnavailable {
		t.Fatalf("start without worker: %v", err)
	}
	ff := &fakeFactory{pipes: make(chan *fakePipeline, 8)}
	stopWorker := startWorker(t, ctx, url, srv, ff)

	// Validation.
	for name, c := range map[string]struct {
		run  func() error
		code string
	}{
		"unknown room": {func() error {
			_, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "nope", FileOutputs: composite.FileOutputs})
			return err
		}, protocol.APIErrNotFound},
		"bad layout": {func() error {
			_, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "rec", Layout: "pip", FileOutputs: composite.FileOutputs})
			return err
		}, protocol.APIErrInvalidArgument},
		"no outputs": {func() error {
			_, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "rec"})
			return err
		}, protocol.APIErrInvalidArgument},
		"http stream": {func() error {
			_, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "rec", StreamOutputs: []*protocol.StreamOutput{{URLs: []string{"http://x/y"}}}})
			return err
		}, protocol.APIErrInvalidArgument},
		"path escape": {func() error {
			_, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "rec", FileOutputs: []*protocol.EncodedFileOutput{{Filepath: "../../etc/x.mp4"}}})
			return err
		}, protocol.APIErrInvalidArgument},
		"unknown track": {func() error {
			_, err := ec.StartTrackEgress(ctx, &protocol.TrackEgressRequest{RoomName: "rec", TrackID: "TR_nope"})
			return err
		}, protocol.APIErrNotFound},
		"wrong type": {func() error {
			_, err := ec.StartTrackEgress(ctx, &protocol.TrackEgressRequest{RoomName: "rec", TrackID: mic.SID, FileOutput: &protocol.EncodedFileOutput{FileType: "mp4"}})
			return err
		}, protocol.APIErrInvalidArgument},
		"no identity": {func() error {
			_, err := ec.StartParticipantEgress(ctx, &protocol.ParticipantEgressRequest{RoomName: "rec", Identity: "zed", FileOutputs: composite.FileOutputs})
			return err
		}, protocol.APIErrNotFound},
	} {
		if err := c.run(); apiCode(err) != c.code {
			t.Errorf("%s: got %v, want %s", name, err, c.code)
		}
	}
	// A join token can't use the egress API.
	if code, _ := call(t, url, "EgressService/ListEgress", token(t, "rec", "alice", nil), &protocol.ListEgressRequest{}, nil); code != http.StatusForbidden {
		t.Errorf("join token on egress API: %d", code)
	}

	// Composite egress: the recorder joins hidden and the room is marked recorded.
	info, err := ec.StartRoomCompositeEgress(ctx, composite)
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != protocol.EgressStarting || string(info.Request) == "" {
		t.Fatalf("start info: %+v", info)
	}
	var fp *fakePipeline
	select {
	case fp = <-ff.pipes:
	case <-ctx.Done():
		t.Fatal("no pipeline")
	}
	if fp.p.Kind != protocol.EgressRoomComposite || fp.p.Composite.Layout != protocol.LayoutGrid || fp.p.Composite.StreamOutputs[0].URLs[0] != "rtmp://live.example.com/app/secretkey" {
		t.Fatalf("worker got %+v", fp.p.Composite)
	}
	<-fp.joined
	active := waitEgress(t, ctx, ec, info.EgressID, protocol.EgressActive)
	if active.StreamResults[0].URL != "rtmp://live.example.com/app/{redacted}" {
		t.Fatalf("stream key not redacted: %+v", active.StreamResults[0])
	}
	if string(active.Request) == "" || strings.Contains(string(active.Request), "secretkey") {
		t.Fatalf("request leaks the stream key: %s", active.Request)
	}
	waitFlag(t, ctx, recording, true)
	for _, p := range alice.RemoteParticipants() {
		if p.Identity == info.EgressID {
			t.Fatal("recorder visible to participants")
		}
	}

	if _, err := ec.UpdateStream(ctx, &protocol.UpdateStreamRequest{EgressID: info.EgressID, AddOutputURLs: []string{"rtmp://b.example.com/live/k2"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-fp.updates:
		if len(u) != 1 || u[0] != "rtmp://b.example.com/live/k2" {
			t.Fatalf("update_stream: %v", u)
		}
	case <-ctx.Done():
		t.Fatal("update_stream not delivered")
	}

	stopped, err := ec.StopEgress(ctx, info.EgressID)
	if err != nil || stopped.Status != protocol.EgressEnding {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	done := waitEgress(t, ctx, ec, info.EgressID, protocol.EgressComplete)
	if len(done.FileResults) != 1 || done.FileResults[0].Size != 42 || done.EndedAt == 0 {
		t.Fatalf("complete info: %+v", done)
	}
	waitFlag(t, ctx, recording, false)
	if _, err := ec.StopEgress(ctx, info.EgressID); apiCode(err) != protocol.APIErrFailedPrecondition {
		t.Fatalf("stop twice: %v", err)
	}
	seen := map[string]bool{}
	for len(seen) < 3 {
		select {
		case ev := <-hookEvents:
			if ev.EgressInfo.EgressID == info.EgressID {
				seen[ev.Event] = true
			}
		case <-ctx.Done():
			t.Fatalf("egress webhooks: %v", seen)
		}
	}

	// Track egress ends by itself when the room closes: once alice leaves, only
	// the recorder is left, and recorders don't keep a room open.
	tinfo, err := ec.StartTrackEgress(ctx, &protocol.TrackEgressRequest{RoomName: "rec", TrackID: mic.SID})
	if err != nil {
		t.Fatal(err)
	}
	tp := <-ff.pipes
	if tp.p.Track.FileOutput.FileType != "ogg" {
		t.Fatalf("track file type: %+v", tp.p.Track.FileOutput)
	}
	<-tp.joined
	waitEgress(t, ctx, ec, tinfo.EgressID, protocol.EgressActive)
	alice.Disconnect()
	waitEgress(t, ctx, ec, tinfo.EgressID, protocol.EgressComplete)
	if srv.RoomManager().GetRoom("rec") != nil {
		t.Fatal("room kept open by the recorder")
	}

	// E2EE rooms can't be composited.
	carol, err := client.Connect(ctx, url, token(t, "secret", "carol", nil), client.ConnectOptions{Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer carol.Disconnect()
	publishAudio(t, ctx, carol, protocol.EncryptionGCM)
	if _, err := ec.StartRoomCompositeEgress(ctx, &protocol.RoomCompositeEgressRequest{RoomName: "secret", FileOutputs: composite.FileOutputs}); apiCode(err) != protocol.APIErrFailedPrecondition {
		t.Fatalf("composite of an E2EE room: %v", err)
	}

	// A worker that disconnects fails its jobs.
	pinfo, err := ec.StartParticipantEgress(ctx, &protocol.ParticipantEgressRequest{RoomName: "secret", Identity: "carol",
		StreamOutputs: []*protocol.StreamOutput{{URLs: []string{"rtmp://x.example.com/live/k"}}}})
	if apiCode(err) != protocol.APIErrFailedPrecondition {
		t.Fatalf("participant egress of encrypted tracks: %+v %v", pinfo, err)
	}
	dave, err := client.Connect(ctx, url, token(t, "secret", "dave", nil), client.ConnectOptions{Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer dave.Disconnect()
	publishAudio(t, ctx, dave, "")
	pinfo, err = ec.StartParticipantEgress(ctx, &protocol.ParticipantEgressRequest{RoomName: "secret", Identity: "dave",
		FileOutputs: []*protocol.EncodedFileOutput{{}}})
	if err != nil {
		t.Fatal(err)
	}
	<-(<-ff.pipes).joined
	waitEgress(t, ctx, ec, pinfo.EgressID, protocol.EgressActive)
	stopWorker()
	failed := waitEgress(t, ctx, ec, pinfo.EgressID, protocol.EgressFailed)
	if failed.Error == "" {
		t.Fatal("failed egress without error")
	}
}

func waitFlag(t *testing.T, ctx context.Context, ch <-chan bool, want bool) {
	t.Helper()
	for {
		select {
		case v := <-ch:
			if v == want {
				return
			}
		case <-ctx.Done():
			t.Fatalf("active_recording never became %v", want)
		}
	}
}
