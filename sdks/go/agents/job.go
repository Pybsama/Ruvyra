package agents

import (
	"context"
	"errors"
	"sync"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// AutoSubscribe chooses which remote tracks Connect subscribes to.
type AutoSubscribe int

const (
	AutoSubscribeAll AutoSubscribe = iota
	AutoSubscribeAudioOnly
	AutoSubscribeVideoOnly
	AutoSubscribeNone
)

// ErrNotConnected is returned by methods that need Connect first.
var ErrNotConnected = errors.New("agents: job is not connected to its room")

// JobContext is one running job.
type JobContext struct {
	// Job is what the server dispatched: room, agent name, dispatch metadata.
	Job *protocol.Job

	w        *Worker
	url      string
	token    string
	assigned bool

	ctx    context.Context
	cancel context.CancelCauseFunc

	mu        sync.Mutex
	room      *client.Room
	changed   chan struct{} // closed and replaced on participant changes
	requested map[string]bool
	onStop    []func()
}

func newJobContext(w *Worker, job *protocol.Job) *JobContext {
	return &JobContext{Job: job, w: w, changed: make(chan struct{}), requested: map[string]bool{}}
}

type shutdownCause struct{ reason string }

func (s shutdownCause) Error() string { return "job shut down: " + s.reason }

// run executes the entrypoint and waits for the job to end.
func (j *JobContext) run(parent context.Context) (err error) {
	j.mu.Lock()
	j.ctx, j.cancel = context.WithCancelCause(parent)
	j.mu.Unlock()
	defer j.finish()
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("agents: entrypoint panicked")
			j.w.log.Error("entrypoint panicked", "job", j.Job.ID, "panic", r)
		}
	}()
	if err := j.w.opts.Entrypoint(j.ctx, j); err != nil {
		if errors.As(context.Cause(j.ctx), new(shutdownCause)) {
			return nil // stopped on request
		}
		return err
	}
	room := j.Room()
	if room == nil {
		return nil
	}
	select {
	case <-room.Done():
	case <-j.ctx.Done():
	}
	return nil
}

// finish disconnects and runs the shutdown callbacks (newest first).
func (j *JobContext) finish() {
	j.cancel(shutdownCause{"job ended"})
	j.mu.Lock()
	room, cbs := j.room, j.onStop
	j.onStop = nil
	j.mu.Unlock()
	for i := len(cbs) - 1; i >= 0; i-- {
		cbs[i]()
	}
	if room != nil {
		room.Disconnect()
	}
}

// Context is cancelled when the job ends.
func (j *JobContext) Context() context.Context {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.ctx
}

// Shutdown ends the job: the entrypoint's context is cancelled, the room is
// left and shutdown callbacks run.
func (j *JobContext) Shutdown(reason string) {
	j.mu.Lock()
	cancel := j.cancel
	j.mu.Unlock()
	if cancel != nil {
		cancel(shutdownCause{reason})
	}
}

// AddShutdownCallback registers f to run when the job ends, before the room
// is left (callbacks run newest first).
func (j *JobContext) AddShutdownCallback(f func()) {
	j.mu.Lock()
	j.onStop = append(j.onStop, f)
	j.mu.Unlock()
}

// Connect joins the job's room as the agent participant.
func (j *JobContext) Connect(ctx context.Context, sub AutoSubscribe) (*client.Room, error) {
	return j.ConnectWith(ctx, sub, j.w.opts.RoomOptions)
}

// ConnectWith is Connect with explicit room options (callbacks, Pion API).
// The job keeps its own participant tracking on top of opts' callbacks.
func (j *JobContext) ConnectWith(ctx context.Context, sub AutoSubscribe, opts client.ConnectOptions) (*client.Room, error) {
	j.mu.Lock()
	if j.room != nil {
		r := j.room
		j.mu.Unlock()
		return r, nil
	}
	j.mu.Unlock()
	opts.AutoSubscribe = sub == AutoSubscribeAll
	if opts.Logger == nil {
		opts.Logger = j.w.log.With("job", j.Job.ID)
	}
	userUpdate, userLeft := opts.Callbacks.OnParticipantUpdate, opts.Callbacks.OnParticipantLeft
	// Callbacks run on the client's read loop, which Connect may still need:
	// never block them. Updates before Connect returns are covered by the
	// RemoteParticipants pass below.
	opts.Callbacks.OnParticipantUpdate = func(p *protocol.ParticipantInfo) {
		if r := j.Room(); r != nil {
			j.subscribe(r, sub, p)
		}
		j.notify()
		if userUpdate != nil {
			userUpdate(p)
		}
	}
	opts.Callbacks.OnParticipantLeft = func(p *protocol.ParticipantInfo) {
		j.notify()
		if userLeft != nil {
			userLeft(p)
		}
	}
	room, err := client.Connect(ctx, j.url, j.token, opts)
	if err != nil {
		return nil, err
	}
	j.mu.Lock()
	j.room = room
	j.mu.Unlock()
	for _, p := range room.RemoteParticipants() {
		j.subscribe(room, sub, p)
	}
	j.notify()
	return room, nil
}

// subscribe asks for p's tracks that match the auto-subscribe mode. The
// server remembers requests for tracks whose media hasn't arrived yet.
func (j *JobContext) subscribe(room *client.Room, sub AutoSubscribe, p *protocol.ParticipantInfo) {
	if sub != AutoSubscribeAudioOnly && sub != AutoSubscribeVideoOnly {
		return
	}
	want := protocol.TrackTypeAudio
	if sub == AutoSubscribeVideoOnly {
		want = protocol.TrackTypeVideo
	}
	var sids []string
	j.mu.Lock()
	for _, t := range p.Tracks {
		if t.Type == want && !j.requested[t.SID] {
			j.requested[t.SID] = true
			sids = append(sids, t.SID)
		}
	}
	j.mu.Unlock()
	if len(sids) > 0 {
		if err := room.SetSubscribed(sids, true); err != nil {
			j.w.log.Debug("subscribe failed", "job", j.Job.ID, "err", err)
		}
	}
}

func (j *JobContext) notify() {
	j.mu.Lock()
	close(j.changed)
	j.changed = make(chan struct{})
	j.mu.Unlock()
}

// Room returns the connected room, or nil before Connect.
func (j *JobContext) Room() *client.Room {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.room
}

// WaitForParticipant waits until a participant is in the room: the one with
// this identity, or (identity "") the first standard participant, i.e. a
// person rather than another agent or a recorder.
func (j *JobContext) WaitForParticipant(ctx context.Context, identity string) (*protocol.ParticipantInfo, error) {
	for {
		j.mu.Lock()
		room, changed := j.room, j.changed
		j.mu.Unlock()
		if room == nil {
			return nil, ErrNotConnected
		}
		for _, p := range room.RemoteParticipants() {
			if identity != "" && p.Identity == identity {
				return p, nil
			}
			if identity == "" && (p.Kind == "" || p.Kind == protocol.KindStandard) {
				return p, nil
			}
		}
		select {
		case <-changed:
		case <-room.Done():
			return nil, errors.New("agents: room disconnected")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
