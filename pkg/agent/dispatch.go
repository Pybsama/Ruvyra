package agent

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"github.com/sonambharti/Ruvyra/pkg/utils"
)

// ErrDispatchNotFound means the room has no dispatch with that ID.
var ErrDispatchNotFound = errors.New("dispatch not found")

// JobAssignFunc builds the assignment for an agent job: the join URL and a
// token for the agent participant (identity, name and metadata may come from
// the worker's availability answer).
type JobAssignFunc func(w *Worker, job *protocol.Job, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error)

// Dispatcher keeps the agent dispatches of the rooms on this node
// (Architecture §8). Each dispatch asks for one agent: it is offered to the
// registry's agent workers with that agent name, and its job is followed
// until the room closes or the dispatch is deleted.
//
//   - No worker available: the dispatch waits (pending) and is retried when a
//     matching worker registers or an agent job ends.
//   - The worker running the job disconnects: the job is dispatched again.
//   - The room closes: its jobs are terminated and its dispatches dropped.
type Dispatcher struct {
	reg    *Registry
	assign JobAssignFunc
	// room returns a room's current info, or nil once it has closed.
	room func(name string) *protocol.Room
	log  *slog.Logger

	mu    sync.Mutex
	rooms map[string]map[string]*dispatch // room → dispatch id → dispatch
	jobs  map[string]*dispatch            // running job id → dispatch
}

type dispatch struct {
	info   protocol.AgentDispatch
	ctx    context.Context
	cancel context.CancelFunc
	jobID  string // current job, "" when none runs
	busy   bool   // an offer is in flight
}

// NewDispatcher returns a dispatcher using reg's agent workers. room reports
// whether a room is still open (and its current info).
func NewDispatcher(reg *Registry, assign JobAssignFunc, room func(name string) *protocol.Room, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		reg: reg, assign: assign, room: room, log: log,
		rooms: map[string]map[string]*dispatch{},
		jobs:  map[string]*dispatch{},
	}
}

// Create records a dispatch and offers it to workers in the background.
func (d *Dispatcher) Create(room, agentName, metadata string) *protocol.AgentDispatch {
	ctx, cancel := context.WithCancel(context.Background())
	ds := &dispatch{
		info: protocol.AgentDispatch{
			ID: utils.NewGUID(utils.AgentDispatchPrefix), AgentName: agentName,
			Room: room, Metadata: metadata, CreatedAt: time.Now().UnixMilli(),
		},
		ctx: ctx, cancel: cancel,
	}
	d.mu.Lock()
	if d.rooms[room] == nil {
		d.rooms[room] = map[string]*dispatch{}
	}
	d.rooms[room][ds.info.ID] = ds
	d.mu.Unlock()
	d.log.Info("agent dispatch created", "room", room, "dispatch", ds.info.ID, "agent", agentName)
	d.offer(ds)
	info := ds.info
	return &info
}

// offer starts dispatching ds unless an offer is already running or a job
// is assigned.
func (d *Dispatcher) offer(ds *dispatch) {
	d.mu.Lock()
	if ds.busy || ds.jobID != "" || ds.ctx.Err() != nil {
		d.mu.Unlock()
		return
	}
	ds.busy = true
	d.mu.Unlock()
	go d.run(ds)
}

func (d *Dispatcher) run(ds *dispatch) {
	assigned := false
	defer func() {
		d.mu.Lock()
		ds.busy = false
		// The job was lost while this offer was finishing: offer again.
		again := assigned && ds.jobID == "" && ds.ctx.Err() == nil
		d.mu.Unlock()
		if again {
			d.offer(ds)
		}
	}()
	room := d.room(ds.info.Room)
	if room == nil {
		return
	}
	job := &protocol.Job{
		ID: utils.NewGUID(utils.AgentJobPrefix), Type: protocol.JobTypeRoom, Room: room,
		AgentName: ds.info.AgentName, DispatchID: ds.info.ID, Metadata: ds.info.Metadata,
	}
	// The job is linked to its dispatch before the assignment goes out, so an
	// update_job racing the Dispatch return finds it.
	_, err := d.reg.Dispatch(ds.ctx, protocol.WorkerTypeAgent, ds.info.AgentName, job,
		func(w *Worker, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error) {
			a, err := d.assign(w, job, resp)
			if err == nil {
				d.mu.Lock()
				ds.jobID = job.ID
				d.jobs[job.ID] = ds
				d.mu.Unlock()
			}
			return a, err
		})
	if err == nil {
		assigned = true
		return
	}
	d.mu.Lock()
	if d.jobs[job.ID] == ds {
		delete(d.jobs, job.ID)
		ds.jobID = ""
	}
	d.mu.Unlock()
	switch {
	case ds.ctx.Err() != nil:
	case errors.Is(err, ErrNoWorkers):
		d.log.Info("no agent worker took the job; waiting for one", "room", ds.info.Room, "dispatch", ds.info.ID, "agent", ds.info.AgentName)
	default:
		d.log.Warn("agent dispatch failed", "room", ds.info.Room, "dispatch", ds.info.ID, "err", err)
	}
}

// retryPending offers every waiting dispatch for agentName again.
func (d *Dispatcher) retryPending(agentName string) {
	d.mu.Lock()
	var pending []*dispatch
	for _, ds := range d.allLocked() {
		if ds.info.AgentName == agentName && ds.jobID == "" && !ds.busy {
			pending = append(pending, ds)
		}
	}
	d.mu.Unlock()
	for _, ds := range pending {
		d.offer(ds)
	}
}

func (d *Dispatcher) allLocked() []*dispatch {
	var out []*dispatch
	for _, m := range d.rooms {
		for _, ds := range m {
			out = append(out, ds)
		}
	}
	return out
}

// WorkerRegistered retries the dispatches waiting for this worker's agent.
func (d *Dispatcher) WorkerRegistered(w *Worker) {
	if w.Type == protocol.WorkerTypeAgent {
		d.retryPending(w.AgentName)
	}
}

// HandleJobUpdate follows an agent job's status. A finished job (success or
// failed) is not restarted; its capacity may let a waiting dispatch run.
func (d *Dispatcher) HandleJobUpdate(job *protocol.Job, u *protocol.UpdateJobStatus) {
	if u.Status != protocol.JobSuccess && u.Status != protocol.JobFailed {
		return
	}
	d.mu.Lock()
	ds := d.jobs[job.ID]
	delete(d.jobs, job.ID)
	if ds != nil && ds.jobID == job.ID {
		ds.jobID = ""
		// The agent is done with this room; the dispatch is fulfilled.
		ds.cancel()
	}
	d.mu.Unlock()
	telemetry.AgentJob(string(u.Status))
	if u.Status == protocol.JobFailed {
		d.log.Warn("agent job failed", "room", roomName(job), "job", job.ID, "err", u.Error)
	} else {
		d.log.Info("agent job finished", "room", roomName(job), "job", job.ID)
	}
	d.retryPending(job.AgentName)
}

// HandleJobLost dispatches a job again when its worker disconnected and the
// dispatch still stands.
func (d *Dispatcher) HandleJobLost(job *protocol.Job) {
	d.mu.Lock()
	ds := d.jobs[job.ID]
	delete(d.jobs, job.ID)
	if ds != nil && ds.jobID == job.ID {
		ds.jobID = ""
	}
	d.mu.Unlock()
	telemetry.AgentJob("lost")
	if ds == nil {
		return
	}
	d.log.Info("agent worker lost; dispatching the job again", "room", ds.info.Room, "job", job.ID)
	d.offer(ds)
}

// Delete removes a dispatch and terminates its job.
func (d *Dispatcher) Delete(room, id string) (*protocol.AgentDispatch, error) {
	d.mu.Lock()
	ds := d.rooms[room][id]
	if ds == nil {
		d.mu.Unlock()
		return nil, ErrDispatchNotFound
	}
	delete(d.rooms[room], id)
	if len(d.rooms[room]) == 0 {
		delete(d.rooms, room)
	}
	jobID := ds.jobID
	ds.cancel()
	d.mu.Unlock()
	if jobID != "" {
		_ = d.reg.Terminate(jobID, "dispatch deleted")
	}
	info := ds.info
	return &info, nil
}

// List returns a room's dispatches, oldest first.
func (d *Dispatcher) List(room string) []*protocol.AgentDispatch {
	d.mu.Lock()
	out := make([]*protocol.AgentDispatch, 0, len(d.rooms[room]))
	for _, ds := range d.rooms[room] {
		info := ds.info
		out = append(out, &info)
	}
	d.mu.Unlock()
	slices.SortFunc(out, func(a, b *protocol.AgentDispatch) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// RoomFinished drops a closed room's dispatches and terminates their jobs.
func (d *Dispatcher) RoomFinished(room string) {
	d.mu.Lock()
	m := d.rooms[room]
	delete(d.rooms, room)
	var jobs []string
	for _, ds := range m {
		ds.cancel()
		if ds.jobID != "" {
			jobs = append(jobs, ds.jobID)
		}
	}
	d.mu.Unlock()
	for _, id := range jobs {
		_ = d.reg.Terminate(id, "room closed")
	}
}

// JobOf returns the job running for a dispatch ("" if none). For tests.
func (d *Dispatcher) JobOf(room, id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ds := d.rooms[room][id]; ds != nil {
		return ds.jobID
	}
	return ""
}

func roomName(j *protocol.Job) string {
	if j.Room == nil {
		return ""
	}
	return j.Room.Name
}
