package egress

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/sonambharti/Ruvyra/pkg/agent"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func TestRedactStreamURL(t *testing.T) {
	cases := map[string]string{
		"rtmp://a.rtmp.youtube.com/live2/abcd-efgh":    "rtmp://a.rtmp.youtube.com/live2/{redacted}",
		"rtmps://user:pw@live.example.com:443/app/key": "rtmps://{redacted}@live.example.com:443/app/{redacted}",
		"rtmp://host/onlysegment":                      "rtmp://host/{redacted}",
		"rtmp://host/app/key?token=secret":             "rtmp://host/app/{redacted}",
		"not a url":                                    Redacted,
	}
	for in, want := range cases {
		if got := RedactStreamURL(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func TestRedactRequest(t *testing.T) {
	req := &protocol.RoomCompositeEgressRequest{
		RoomName:      "demo",
		FileOutputs:   []*protocol.EncodedFileOutput{{Filepath: "a.mp4", S3: &protocol.S3Upload{Bucket: "b", AccessKey: "AKIA", Secret: "s3cr3t"}}},
		StreamOutputs: []*protocol.StreamOutput{{URLs: []string{"rtmp://x.example.com/live/streamkey"}}},
	}
	out := string(RedactRequest(req))
	for _, secret := range []string{"AKIA", "s3cr3t", "streamkey"} {
		if strings.Contains(out, secret) {
			t.Fatalf("%q leaked: %s", secret, out)
		}
	}
	if !strings.Contains(out, `"bucket":"b"`) || !strings.Contains(out, "x.example.com/live/{redacted}") {
		t.Fatalf("redacted too much: %s", out)
	}
}

func TestResolvePath(t *testing.T) {
	ts := time.Date(2026, 12, 10, 9, 30, 5, 0, time.UTC)
	v := PathVars{RoomName: "demo", RoomID: "RM_1", Time: ts, TrackID: "TR_1", TrackType: "audio"}
	cases := []struct{ tmpl, ext, want string }{
		{"recordings/{room_name}-{time}.mp4", ".mp4", "recordings/demo-2026-12-10T093005.mp4"},
		{"", ".ogg", "demo-TR_1-2026-12-10T093005.ogg"},
		{"out/", ".ogg", "out/demo-TR_1-2026-12-10T093005.ogg"},
		{"/abs/{track_type}/{room_id}", ".ogg", "abs/audio/RM_1.ogg"},
	}
	for _, c := range cases {
		got, err := ResolvePath(c.tmpl, v, c.ext)
		if err != nil || got != c.want {
			t.Errorf("%q → %q, %v; want %q", c.tmpl, got, err, c.want)
		}
	}
	for _, bad := range []string{"../etc/passwd", "a/../../b", "x/.."} {
		if _, err := ResolvePath(bad, v, ".mp4"); !errors.Is(err, ErrBadPath) {
			t.Errorf("%q accepted", bad)
		}
	}
	// Template values can't add path segments.
	got, _ := ResolvePath("{room_name}", PathVars{RoomName: "../x/y", Time: ts}, ".mp4")
	if strings.Count(got, "/") != 0 {
		t.Errorf("room name escaped its segment: %q", got)
	}
}

func testStores(t *testing.T) map[string]Store {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	return map[string]Store{"memory": NewMemoryStore(), "redis": NewRedisStore(rc)}
}

func TestStores(t *testing.T) {
	ctx := context.Background()
	for name, s := range testStores(t) {
		t.Run(name, func(t *testing.T) {
			old := time.Now().Add(-2 * Retention).UnixMilli()
			_ = s.Put(ctx, Record{Info: &protocol.EgressInfo{EgressID: "EG_old", Status: protocol.EgressComplete, EndedAt: old}, NodeID: "ND_1"})
			_ = s.Put(ctx, Record{Info: &protocol.EgressInfo{EgressID: "EG_a", RoomName: "r", Status: protocol.EgressActive}, NodeID: "ND_1"})
			_ = s.Put(ctx, Record{Info: &protocol.EgressInfo{EgressID: "EG_b", RoomName: "r", Status: protocol.EgressComplete, EndedAt: time.Now().UnixMilli()}, NodeID: "ND_2"})
			rec, err := s.Get(ctx, "EG_a")
			if err != nil || rec == nil || rec.NodeID != "ND_1" || rec.Info.Status != protocol.EgressActive {
				t.Fatalf("get: %+v %v", rec, err)
			}
			rec.Info.Status = protocol.EgressFailed // copies, not shared
			if again, _ := s.Get(ctx, "EG_a"); again.Info.Status != protocol.EgressActive {
				t.Fatal("store returned a shared record")
			}
			if rec, _ := s.Get(ctx, "EG_none"); rec != nil {
				t.Fatal("unknown id found")
			}
			list, _ := s.List(ctx)
			if len(list) != 2 {
				t.Fatalf("list has %d records, want 2 (expired one dropped)", len(list))
			}
		})
	}
}

// fakeEgressWorker accepts every job and records messages.
type fakeEgressWorker struct {
	reg  *agent.Registry
	w    *agent.Worker
	mu   sync.Mutex
	msgs []any
}

func (f *fakeEgressWorker) send(t protocol.MessageType, payload any) error {
	f.mu.Lock()
	f.msgs = append(f.msgs, payload)
	f.mu.Unlock()
	if m, ok := payload.(*protocol.AvailabilityRequest); ok {
		go f.reg.Handle(f.w, protocol.WorkerAvailabilityResponse, &protocol.AvailabilityResponse{JobID: m.Job.ID, Available: true})
	}
	return nil
}

func (f *fakeEgressWorker) last() any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.msgs[len(f.msgs)-1]
}

func newTestManager(t *testing.T) (*Manager, *agent.Registry, *[]Event, *sync.Mutex) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := agent.NewRegistry(agent.Hooks{}, log)
	m := NewManager(reg, NewMemoryStore(), "ND_local", log)
	reg.SetHooks(agent.Hooks{OnJobUpdate: m.HandleJobUpdate, OnJobLost: m.HandleJobLost})
	var mu sync.Mutex
	var events []Event
	m.OnEvent = func(e Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	return m, reg, &events, &mu
}

func TestManagerLifecycle(t *testing.T) {
	ctx := context.Background()
	m, reg, events, mu := newTestManager(t)
	room := &protocol.Room{SID: "RM_1", Name: "demo"}
	assign := func(_ *agent.Worker, id string) (string, string, error) { return "ws://srv", "tok-" + id, nil }
	req := &protocol.RoomCompositeEgressRequest{RoomName: "demo", StreamOutputs: []*protocol.StreamOutput{{URLs: []string{"rtmp://h/app/key"}}}}

	if _, err := m.Start(ctx, StartParams{Kind: protocol.EgressRoomComposite, Room: room, Request: req, Assign: assign}); !errors.Is(err, agent.ErrNoWorkers) {
		t.Fatalf("start without workers: %v", err)
	}
	if list, _ := m.List(ctx, "", false); len(list) != 0 {
		t.Fatal("failed start was stored")
	}

	f := &fakeEgressWorker{reg: reg}
	f.w = reg.Register(&protocol.RegisterWorkerRequest{WorkerType: protocol.WorkerTypeEgress, MaxJobs: 4}, "ws://srv", f.send)
	info, err := m.Start(ctx, StartParams{Kind: protocol.EgressRoomComposite, Room: room, Request: req, Assign: assign})
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != protocol.EgressStarting || !m.Active("demo") || strings.Contains(string(info.Request), "key\"") {
		t.Fatalf("bad start info: %+v", info)
	}
	a := f.last().(*protocol.JobAssignment)
	if a.Token != "tok-"+info.EgressID || a.Job.Egress.EgressID != info.EgressID || !strings.Contains(string(a.Job.Egress.Request), "app/key") {
		t.Fatalf("worker didn't get the full request: %+v", a.Job.Egress)
	}
	job := a.Job

	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: job.ID, Status: protocol.JobRunning,
		EgressInfo: &protocol.EgressInfo{Status: protocol.EgressActive, StreamResults: []*protocol.StreamInfo{{URL: "rtmp://h/app/key", Status: "active"}}}})
	got, _ := m.List(ctx, "demo", true)
	if len(got) != 1 || got[0].Status != protocol.EgressActive || got[0].StartedAt == 0 || got[0].StreamResults[0].URL != "rtmp://h/app/{redacted}" {
		t.Fatalf("after running: %+v", got[0])
	}

	if _, err := m.UpdateStream(ctx, &protocol.UpdateStreamRequest{EgressID: info.EgressID, AddOutputURLs: []string{"http://nope"}}); err == nil {
		t.Fatal("non-rtmp url accepted")
	}
	if _, err := m.UpdateStream(ctx, &protocol.UpdateStreamRequest{EgressID: info.EgressID, AddOutputURLs: []string{"rtmp://b/live/k2"}}); err != nil {
		t.Fatal(err)
	}
	if us := f.last().(*protocol.UpdateStreamJob); us.JobID != job.ID || us.AddOutputURLs[0] != "rtmp://b/live/k2" {
		t.Fatalf("update_stream: %+v", us)
	}

	stopped, err := m.Stop(ctx, info.EgressID)
	if err != nil || stopped.Status != protocol.EgressEnding {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	if term := f.last().(*protocol.JobTermination); term.JobID != job.ID {
		t.Fatalf("terminate: %+v", term)
	}
	// A late "running" report doesn't undo the stop.
	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: job.ID, Status: protocol.JobRunning, EgressInfo: &protocol.EgressInfo{Status: protocol.EgressActive}})
	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: job.ID, Status: protocol.JobSuccess,
		EgressInfo: &protocol.EgressInfo{Status: protocol.EgressComplete, FileResults: []*protocol.FileInfo{{Filename: "demo.mp4", Size: 10}}}})
	final, _ := m.List(ctx, "", false)
	if final[0].Status != protocol.EgressComplete || final[0].EndedAt == 0 || len(final[0].FileResults) != 1 || m.Active("demo") {
		t.Fatalf("final: %+v", final[0])
	}
	if _, err := m.Stop(ctx, info.EgressID); !errors.Is(err, ErrEnded) {
		t.Fatalf("stop after end: %v", err)
	}
	if _, err := m.Stop(ctx, "EG_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop unknown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	var names []string
	for _, e := range *events {
		names = append(names, e.Name+":"+string(e.Info.Status))
	}
	want := "egress_started:starting egress_updated:active egress_updated:ending egress_updated:ending egress_ended:complete"
	if strings.Join(names, " ") != want {
		t.Fatalf("events:\n got %s\nwant %s", strings.Join(names, " "), want)
	}
}

func TestManagerWorkerLostAndRemote(t *testing.T) {
	ctx := context.Background()
	m, reg, _, _ := newTestManager(t)
	f := &fakeEgressWorker{reg: reg}
	f.w = reg.Register(&protocol.RegisterWorkerRequest{WorkerType: protocol.WorkerTypeEgress}, "ws://srv", f.send)
	info, err := m.Start(ctx, StartParams{Kind: protocol.EgressTrack, Room: &protocol.Room{Name: "r"}, Request: &protocol.TrackEgressRequest{RoomName: "r", TrackID: "TR_1"},
		Assign: func(*agent.Worker, string) (string, string, error) { return "u", "t", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateStream(ctx, &protocol.UpdateStreamRequest{EgressID: info.EgressID}); !errors.Is(err, ErrNoStreams) {
		t.Fatalf("update_stream on track egress: %v", err)
	}
	reg.Unregister(f.w)
	list, _ := m.List(ctx, "", false)
	if list[0].Status != protocol.EgressFailed || !strings.Contains(list[0].Error, "disconnected") {
		t.Fatalf("after worker loss: %+v", list[0])
	}

	// An active egress stored by another node is forwarded there.
	_ = m.store.Put(ctx, Record{Info: &protocol.EgressInfo{EgressID: "EG_far", Status: protocol.EgressActive}, NodeID: "ND_other"})
	var re *RemoteError
	if _, err := m.Stop(ctx, "EG_far"); !errors.As(err, &re) || re.NodeID != "ND_other" {
		t.Fatalf("remote stop: %v", err)
	}
	// One stored as running on this node without a live job was lost in a restart.
	_ = m.store.Put(ctx, Record{Info: &protocol.EgressInfo{EgressID: "EG_orphan", Status: protocol.EgressActive}, NodeID: "ND_local"})
	if got, err := m.Stop(ctx, "EG_orphan"); err != nil || got.Status != protocol.EgressAborted {
		t.Fatalf("orphan stop: %+v %v", got, err)
	}
}
