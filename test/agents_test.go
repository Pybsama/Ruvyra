package test

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/agents"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

func newAgentServer(t *testing.T) (string, *service.Server) {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n" +
		"room: {auto_create: true, departure_timeout: 1, empty_timeout: 30}\n"})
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
	return hs.URL, srv
}

// runAgentWorker starts an agents.Worker and waits for its registration. The
// returned stop function disconnects it (its jobs end).
func runAgentWorker(t *testing.T, ctx context.Context, opts agents.WorkerOptions) (*agents.Worker, func()) {
	t.Helper()
	opts.APIKey, opts.APISecret, opts.Logger = config.DevAPIKey, config.DevAPISecret, testLogger()
	w := agents.NewWorker(opts)
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(wctx); err != nil {
			t.Error(err)
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	t.Cleanup(stop)
	select {
	case <-w.Registered():
	case <-time.After(5 * time.Second):
		t.Fatal("agent worker did not register")
	}
	return w, stop
}

// agentEvents collects what an agent's entrypoint observed.
type agentEvents struct {
	jobs  chan *protocol.Job
	audio chan string // subscribed track SIDs
	ended chan string // job IDs whose shutdown callbacks ran
}

func newAgentEvents() *agentEvents {
	return &agentEvents{jobs: make(chan *protocol.Job, 8), audio: make(chan string, 8), ended: make(chan string, 8)}
}

// greeter connects audio-only, waits for a person and sends them a
// transcription packet, then stays until the job ends.
func (ev *agentEvents) greeter(ctx context.Context, job *agents.JobContext) error {
	ev.jobs <- job.Job
	job.AddShutdownCallback(func() { ev.ended <- job.Job.ID })
	room, err := job.ConnectWith(ctx, agents.AutoSubscribeAudioOnly, client.ConnectOptions{Logger: testLogger(),
		Callbacks: client.Callbacks{OnTrackSubscribed: func(_ *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
			ev.audio <- info.SID
		}}})
	if err != nil {
		return err
	}
	p, err := job.WaitForParticipant(ctx, "")
	if err != nil {
		return err
	}
	if err := room.WaitDataReady(ctx); err != nil {
		return err
	}
	return room.PublishData([]byte("hello "+p.Identity+" from "+job.Job.AgentName), client.DataOptions{
		Kind: protocol.DataKindTranscription, Reliable: true, DestinationIdentities: []string{p.Identity}})
}

func expect[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestAgentDispatch(t *testing.T) {
	url, srv := newAgentServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dc := ruvyra.NewAgentDispatchClient(url, config.DevAPIKey, config.DevAPISecret)

	voice := newAgentEvents()
	vw, _ := runAgentWorker(t, ctx, agents.WorkerOptions{URL: url, AgentName: "voice", MaxJobs: 2, Entrypoint: voice.greeter,
		Request: func(job *protocol.Job) (bool, agents.ParticipantOptions) {
			return true, agents.ParticipantOptions{Identity: "assistant-" + job.Room.Name, Name: "Assistant"}
		}})

	// 1. Token room_config: the room's creator asks for the voice agent.
	tok, err := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity("alice").SetName("alice").
		SetGrants(&auth.Grants{RoomJoin: true, Room: "support"}).
		SetRoomConfig(&auth.RoomConfiguration{Agents: []auth.RoomAgentDispatch{{AgentName: "voice", Metadata: `{"lang":"en"}`}}}).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	data := make(chan *protocol.DataPacket, 8)
	left := make(chan string, 8)
	alice, err := client.Connect(ctx, url, tok, client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(), Callbacks: client.Callbacks{
		OnDataReceived:    func(p *protocol.DataPacket) { data <- p },
		OnParticipantLeft: func(p *protocol.ParticipantInfo) { left <- p.Identity },
	}})
	if err != nil {
		t.Fatal(err)
	}
	mic := publishAudio(t, ctx, alice, "")

	job := expect(t, voice.jobs, "voice job")
	if job.Type != protocol.JobTypeRoom || job.Room.Name != "support" || job.AgentName != "voice" || job.Metadata != `{"lang":"en"}` || job.DispatchID == "" {
		t.Fatalf("job %+v", job)
	}
	pkt := expect(t, data, "transcription from the agent")
	if pkt.Kind != protocol.DataKindTranscription || string(pkt.Payload) != "hello alice from voice" || pkt.Header.ParticipantIdentity != "assistant-support" {
		t.Fatalf("packet kind %d from %q: %q", pkt.Kind, pkt.Header.ParticipantIdentity, pkt.Payload)
	}
	if sid := expect(t, voice.audio, "agent subscribed to alice's mic"); sid != mic.SID {
		t.Fatalf("agent subscribed %s, want %s", sid, mic.SID)
	}
	var agentInfo *protocol.ParticipantInfo
	for _, p := range alice.RemoteParticipants() {
		if p.Identity == "assistant-support" {
			agentInfo = p
		}
	}
	if agentInfo == nil || agentInfo.Kind != protocol.KindAgent || agentInfo.Name != "Assistant" {
		t.Fatalf("agent participant %+v", agentInfo)
	}
	list, err := dc.ListDispatch(ctx, "support")
	if err != nil || len(list) != 1 || list[0].ID != job.DispatchID || list[0].AgentName != "voice" {
		t.Fatalf("list: %v %+v", err, list)
	}

	// 2. API dispatch with metadata; deleting it ends the job and the agent leaves.
	helper := newAgentEvents()
	runAgentWorker(t, ctx, agents.WorkerOptions{URL: url, AgentName: "helper", MaxJobs: 1, Entrypoint: helper.greeter})
	d, err := dc.CreateDispatch(ctx, &ruvyra.CreateAgentDispatchRequest{Room: "support", AgentName: "helper", Metadata: "m2"})
	if err != nil || !strings.HasPrefix(d.ID, "AD_") || d.Room != "support" {
		t.Fatalf("create dispatch: %v %+v", err, d)
	}
	hjob := expect(t, helper.jobs, "helper job")
	if hjob.DispatchID != d.ID || hjob.Metadata != "m2" {
		t.Fatalf("helper job %+v", hjob)
	}
	if pkt := expect(t, data, "helper greeting"); string(pkt.Payload) != "hello alice from helper" || pkt.Header.ParticipantIdentity != "agent-"+hjob.ID {
		t.Fatalf("helper packet from %q: %q", pkt.Header.ParticipantIdentity, pkt.Payload)
	}
	if list, _ := dc.ListDispatch(ctx, "support"); len(list) != 2 {
		t.Fatalf("list after create: %+v", list)
	}
	if _, err := dc.DeleteDispatch(ctx, "support", d.ID); err != nil {
		t.Fatal(err)
	}
	if id := expect(t, helper.ended, "helper shutdown"); id != hjob.ID {
		t.Fatalf("ended %s", id)
	}
	if who := expect(t, left, "helper left"); who != "agent-"+hjob.ID {
		t.Fatalf("left: %s", who)
	}

	// 3. Validation and permissions.
	if _, err := dc.CreateDispatch(ctx, &ruvyra.CreateAgentDispatchRequest{Room: "nope", AgentName: "voice"}); apiCode(err) != protocol.APIErrNotFound {
		t.Fatalf("unknown room: %v", err)
	}
	if _, err := dc.DeleteDispatch(ctx, "support", "AD_missing"); apiCode(err) != protocol.APIErrNotFound {
		t.Fatalf("unknown dispatch: %v", err)
	}
	if _, err := dc.CreateDispatch(ctx, &ruvyra.CreateAgentDispatchRequest{AgentName: "voice"}); apiCode(err) != protocol.APIErrInvalidArgument {
		t.Fatalf("missing room: %v", err)
	}
	if code, _ := call(t, url, "AgentDispatchService/ListDispatch", token(t, "support", "mallory", nil), &protocol.ListAgentDispatchRequest{Room: "support"}, nil); code != 403 {
		t.Fatalf("join token: %d", code)
	}

	// 4. Alice leaves: a room left to agents closes, and the job ends.
	alice.Disconnect()
	if id := expect(t, voice.ended, "voice shutdown on room close"); id != job.ID {
		t.Fatalf("ended %s", id)
	}
	deadline := time.Now().Add(5 * time.Second)
	for vw.ActiveJobs() != 0 || srv.RoomManager().GetRoom("support") != nil {
		if time.Now().After(deadline) {
			t.Fatalf("jobs %d, room open %v", vw.ActiveJobs(), srv.RoomManager().GetRoom("support") != nil)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAgentAutomaticDispatchAndWorkerLoss(t *testing.T) {
	url, _ := newAgentServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// An unnamed worker gets every new room without configured agents.
	first := newAgentEvents()
	_, stopFirst := runAgentWorker(t, ctx, agents.WorkerOptions{URL: url, MaxJobs: 1, Entrypoint: first.greeter})
	data := make(chan *protocol.DataPacket, 8)
	bob, err := client.Connect(ctx, url, token(t, "lobby", "bob", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnDataReceived: func(p *protocol.DataPacket) { data <- p }}})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()
	job := expect(t, first.jobs, "automatic job")
	if job.AgentName != "" || job.Room.Name != "lobby" {
		t.Fatalf("job %+v", job)
	}
	expect(t, data, "greeting from the first worker")

	// The worker goes away: its job is dispatched again to another worker.
	second := newAgentEvents()
	runAgentWorker(t, ctx, agents.WorkerOptions{URL: url, MaxJobs: 1, Entrypoint: second.greeter})
	stopFirst()
	again := expect(t, second.jobs, "re-dispatched job")
	if again.DispatchID != job.DispatchID || again.ID == job.ID {
		t.Fatalf("re-dispatch %+v (first %+v)", again, job)
	}
	if pkt := expect(t, data, "greeting from the second worker"); pkt.Header.ParticipantIdentity != "agent-"+again.ID {
		t.Fatalf("greeting from %q", pkt.Header.ParticipantIdentity)
	}
}
