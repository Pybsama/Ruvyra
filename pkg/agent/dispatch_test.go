package agent

import (
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func newDispatcher(t *testing.T) (*Registry, *Dispatcher, *atomic.Bool) {
	t.Helper()
	reg := newReg(Hooks{})
	open := &atomic.Bool{}
	open.Store(true)
	d := NewDispatcher(reg, func(w *Worker, job *protocol.Job, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error) {
		return &protocol.JobAssignment{Job: job, URL: w.JoinURL, Token: "tok-" + resp.ParticipantIdentity}, nil
	}, func(name string) *protocol.Room {
		if !open.Load() {
			return nil
		}
		return &protocol.Room{Name: name, SID: "RM_test"}
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	reg.SetHooks(Hooks{
		OnJobUpdate:        d.HandleJobUpdate,
		OnJobLost:          d.HandleJobLost,
		OnWorkerRegistered: d.WorkerRegistered,
	})
	return reg, d, open
}

func accept(*protocol.Job) *bool { return ptr(true) }

func waitAssign(t *testing.T, f *fakeWorker) *protocol.JobAssignment {
	t.Helper()
	select {
	case a := <-f.assign:
		return a
	case <-time.After(3 * time.Second):
		t.Fatal("no assignment")
		return nil
	}
}

func noAssign(t *testing.T, f *fakeWorker) {
	t.Helper()
	select {
	case a := <-f.assign:
		t.Fatalf("unexpected assignment %s", a.Job.ID)
	case <-time.After(300 * time.Millisecond):
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDispatchAssignsAndFinishes(t *testing.T) {
	reg, d, _ := newDispatcher(t)
	other := addWorker(t, reg, protocol.WorkerTypeAgent, "other-agent", 4, accept)
	f := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 4, accept)

	ds := d.Create("demo", "voice", `{"lang":"en"}`)
	if ds.ID == "" || ds.Room != "demo" || ds.AgentName != "voice" || ds.CreatedAt == 0 {
		t.Fatalf("dispatch %+v", ds)
	}
	a := waitAssign(t, f)
	if a.Job.Type != protocol.JobTypeRoom || a.Job.DispatchID != ds.ID || a.Job.Metadata != `{"lang":"en"}` || a.Job.Room.Name != "demo" || a.URL != "ws://srv" {
		t.Fatalf("assignment %+v job %+v", a, a.Job)
	}
	noAssign(t, other)
	waitFor(t, "job linked", func() bool { return d.JobOf("demo", ds.ID) == a.Job.ID })
	if l := d.List("demo"); len(l) != 1 || l[0].ID != ds.ID {
		t.Fatalf("list %+v", l)
	}

	// The agent finishes: the dispatch stays listed but isn't offered again.
	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: a.Job.ID, Status: protocol.JobSuccess})
	waitFor(t, "job cleared", func() bool { return d.JobOf("demo", ds.ID) == "" })
	noAssign(t, f)
	if l := d.List("demo"); len(l) != 1 {
		t.Fatalf("list after finish %+v", l)
	}
}

func TestDispatchWaitsForWorker(t *testing.T) {
	reg, d, _ := newDispatcher(t)
	ds := d.Create("demo", "voice", "")
	time.Sleep(100 * time.Millisecond) // the first offer finds nobody

	// A worker registering later picks the waiting dispatch up.
	f := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 1, accept)
	reg.Registered(f.w)
	a := waitAssign(t, f)
	if a.Job.DispatchID != ds.ID {
		t.Fatalf("job %+v", a.Job)
	}
}

func TestDispatchRetriesWhenWorkerLost(t *testing.T) {
	reg, d, _ := newDispatcher(t)
	f1 := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 1, accept)
	ds := d.Create("demo", "voice", "")
	a1 := waitAssign(t, f1)
	waitFor(t, "job linked", func() bool { return d.JobOf("demo", ds.ID) == a1.Job.ID })

	f2 := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 1, accept)
	reg.Unregister(f1.w)
	a2 := waitAssign(t, f2)
	if a2.Job.DispatchID != ds.ID || a2.Job.ID == a1.Job.ID {
		t.Fatalf("redispatch %+v (first %s)", a2.Job, a1.Job.ID)
	}
	waitFor(t, "new job linked", func() bool { return d.JobOf("demo", ds.ID) == a2.Job.ID })
}

func TestDispatchFailedJobNotRetried(t *testing.T) {
	reg, d, _ := newDispatcher(t)
	f := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 4, accept)
	ds := d.Create("demo", "voice", "")
	a := waitAssign(t, f)
	waitFor(t, "job linked", func() bool { return d.JobOf("demo", ds.ID) == a.Job.ID })
	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: a.Job.ID, Status: protocol.JobFailed, Error: "boom"})
	noAssign(t, f)
}

func TestDispatchDeleteAndRoomClose(t *testing.T) {
	reg, d, open := newDispatcher(t)
	f := addWorker(t, reg, protocol.WorkerTypeAgent, "voice", 4, accept)
	one := d.Create("demo", "voice", "")
	a1 := waitAssign(t, f)
	two := d.Create("demo", "voice", "")
	waitAssign(t, f)
	waitFor(t, "jobs linked", func() bool { return d.JobOf("demo", one.ID) != "" && d.JobOf("demo", two.ID) != "" })

	got, err := d.Delete("demo", one.ID)
	if err != nil || got.ID != one.ID {
		t.Fatalf("delete: %v %+v", err, got)
	}
	if _, err := d.Delete("demo", one.ID); err != ErrDispatchNotFound {
		t.Fatalf("second delete: %v", err)
	}
	if l := d.List("demo"); len(l) != 1 || l[0].ID != two.ID {
		t.Fatalf("list after delete %+v", l)
	}
	terminates := func() int {
		n := 0
		for _, m := range f.messages() {
			if m == protocol.WorkerTerminate {
				n++
			}
		}
		return n
	}
	if terminates() != 1 {
		t.Fatalf("terminate after delete: %v", f.messages())
	}
	// The deleted job's worker loses it later: no re-dispatch.
	reg.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: a1.Job.ID, Status: protocol.JobSuccess})

	open.Store(false)
	d.RoomFinished("demo")
	if terminates() != 2 {
		t.Fatalf("terminate after room close: %v", f.messages())
	}
	if l := d.List("demo"); len(l) != 0 {
		t.Fatalf("list after close %+v", l)
	}
	// A closed room is never offered.
	d.Create("demo", "voice", "")
	noAssign(t, f)
	if slices.Contains(f.messages(), protocol.WorkerUpdateStream) {
		t.Fatal("unexpected message")
	}
}
