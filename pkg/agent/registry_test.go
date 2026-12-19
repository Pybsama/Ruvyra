package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// fakeWorker answers availability requests with a fixed policy.
type fakeWorker struct {
	t      *testing.T
	reg    *Registry
	w      *Worker
	mu     sync.Mutex
	answer func(job *protocol.Job) *bool // nil = never answer
	got    []protocol.MessageType
	assign chan *protocol.JobAssignment
}

func (f *fakeWorker) send(t protocol.MessageType, payload any) error {
	f.mu.Lock()
	f.got = append(f.got, t)
	f.mu.Unlock()
	switch m := payload.(type) {
	case *protocol.AvailabilityRequest:
		if a := f.answer(m.Job); a != nil {
			go f.reg.Handle(f.w, protocol.WorkerAvailabilityResponse, &protocol.AvailabilityResponse{JobID: m.Job.ID, Available: *a})
		}
	case *protocol.JobAssignment:
		f.assign <- m
	}
	return nil
}

func (f *fakeWorker) messages() []protocol.MessageType {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.MessageType(nil), f.got...)
}

func ptr(b bool) *bool { return &b }

func newReg(h Hooks) *Registry {
	r := NewRegistry(h, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.AvailabilityTimeout = 200 * time.Millisecond
	return r
}

func addWorker(t *testing.T, r *Registry, wt protocol.WorkerType, name string, maxJobs int, answer func(*protocol.Job) *bool) *fakeWorker {
	f := &fakeWorker{t: t, reg: r, answer: answer, assign: make(chan *protocol.JobAssignment, 4)}
	f.w = r.Register(&protocol.RegisterWorkerRequest{WorkerType: wt, AgentName: name, MaxJobs: maxJobs}, "ws://srv", f.send)
	return f
}

func assignOK(w *Worker, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error) {
	return &protocol.JobAssignment{URL: "ws://x", Token: "t"}, nil
}

func TestDispatchPrefersLeastLoaded(t *testing.T) {
	r := newReg(Hooks{})
	busy := addWorker(t, r, protocol.WorkerTypeEgress, "", 4, func(*protocol.Job) *bool { return ptr(true) })
	idle := addWorker(t, r, protocol.WorkerTypeEgress, "", 4, func(*protocol.Job) *bool { return ptr(true) })
	r.Handle(busy.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerAvailable, Load: 0.7, ActiveJobs: 2})
	r.Handle(idle.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerAvailable, Load: 0.1})
	addWorker(t, r, protocol.WorkerTypeAgent, "", 4, func(*protocol.Job) *bool { t.Error("agent worker offered an egress job"); return nil })

	w, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", &protocol.Job{Type: protocol.JobTypeEgress}, assignOK)
	if err != nil {
		t.Fatal(err)
	}
	if w != idle.w {
		t.Fatalf("job went to %s, want the idle worker", w.ID)
	}
	if a := <-idle.assign; a.Job != nil || a.Token != "t" {
		t.Fatalf("unexpected assignment %+v", a)
	}
	if len(busy.messages()) != 0 {
		t.Fatalf("busy worker was asked: %v", busy.messages())
	}
}

func TestDispatchFallsThroughRejectAndTimeout(t *testing.T) {
	r := newReg(Hooks{})
	rejects := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return ptr(false) })
	silent := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return nil })
	accepts := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return ptr(true) })
	// Make the accepting worker the last choice.
	r.Handle(rejects.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerAvailable, Load: 0.1})
	r.Handle(silent.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerAvailable, Load: 0.2})
	r.Handle(accepts.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerAvailable, Load: 0.3})

	w, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", &protocol.Job{}, assignOK)
	if err != nil || w != accepts.w {
		t.Fatalf("got %v, %v; want the third worker", w, err)
	}
}

func TestDispatchGivesUpAfterMaxAttempts(t *testing.T) {
	r := newReg(Hooks{})
	var fs []*fakeWorker
	for range 4 {
		fs = append(fs, addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return ptr(false) }))
	}
	_, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", &protocol.Job{}, assignOK)
	if !errors.Is(err, ErrNoWorkers) {
		t.Fatalf("err = %v", err)
	}
	asked := 0
	for _, f := range fs {
		if len(f.messages()) > 0 {
			asked++
		}
	}
	if asked != DefaultMaxAttempts {
		t.Fatalf("%d workers asked, want %d", asked, DefaultMaxAttempts)
	}
}

func TestDispatchSkipsFullAndOtherAgents(t *testing.T) {
	r := newReg(Hooks{})
	full := addWorker(t, r, protocol.WorkerTypeEgress, "", 1, func(*protocol.Job) *bool { return ptr(true) })
	r.Handle(full.w, protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: protocol.WorkerFull, ActiveJobs: 1})
	if _, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", &protocol.Job{}, assignOK); !errors.Is(err, ErrNoWorkers) {
		t.Fatalf("full worker took a job: %v", err)
	}
	other := addWorker(t, r, protocol.WorkerTypeAgent, "translator", 0, func(*protocol.Job) *bool { return ptr(true) })
	if _, err := r.Dispatch(context.Background(), protocol.WorkerTypeAgent, "assistant", &protocol.Job{}, assignOK); !errors.Is(err, ErrNoWorkers) {
		t.Fatalf("agent with another name took the job: %v", err)
	}
	if len(other.messages()) != 0 {
		t.Fatal("other agent was asked")
	}
}

func TestJobUpdatesAndLostJobs(t *testing.T) {
	var mu sync.Mutex
	var updates []protocol.JobStatus
	var lost []string
	r := newReg(Hooks{
		OnJobUpdate: func(job *protocol.Job, u *protocol.UpdateJobStatus) {
			mu.Lock()
			updates = append(updates, u.Status)
			mu.Unlock()
		},
		OnJobLost: func(job *protocol.Job) {
			mu.Lock()
			lost = append(lost, job.ID)
			mu.Unlock()
		},
	})
	f := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return ptr(true) })
	j1, j2 := &protocol.Job{ID: "AJ_1"}, &protocol.Job{ID: "AJ_2"}
	for _, j := range []*protocol.Job{j1, j2} {
		if _, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", j, assignOK); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.Workers("")[0].ActiveJobs; got != 2 {
		t.Fatalf("active jobs = %d", got)
	}
	if err := r.Terminate("AJ_1", "stopped"); err != nil {
		t.Fatal(err)
	}
	r.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: "AJ_1", Status: protocol.JobRunning})
	r.Handle(f.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: "AJ_1", Status: protocol.JobSuccess})
	if err := r.Terminate("AJ_1", ""); !errors.Is(err, ErrUnknownJob) {
		t.Fatalf("finished job still tracked: %v", err)
	}
	// A worker can't update a job it doesn't run.
	stranger := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, nil)
	r.Handle(stranger.w, protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: "AJ_2", Status: protocol.JobFailed})

	r.Unregister(f.w)
	mu.Lock()
	defer mu.Unlock()
	if len(updates) != 2 || updates[0] != protocol.JobRunning || updates[1] != protocol.JobSuccess {
		t.Fatalf("updates = %v", updates)
	}
	if len(lost) != 1 || lost[0] != "AJ_2" {
		t.Fatalf("lost = %v", lost)
	}
	if got := f.messages(); got[len(got)-1] != protocol.WorkerTerminate {
		t.Fatalf("terminate not sent: %v", got)
	}
}

func TestDispatchStopsWhenWorkerLeaves(t *testing.T) {
	r := newReg(Hooks{})
	r.AvailabilityTimeout = 5 * time.Second
	f := addWorker(t, r, protocol.WorkerTypeEgress, "", 0, func(*protocol.Job) *bool { return nil })
	go func() {
		time.Sleep(100 * time.Millisecond)
		r.Unregister(f.w)
	}()
	start := time.Now()
	if _, err := r.Dispatch(context.Background(), protocol.WorkerTypeEgress, "", &protocol.Job{}, assignOK); !errors.Is(err, ErrNoWorkers) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("dispatch waited for the timeout after the worker left")
	}
}
