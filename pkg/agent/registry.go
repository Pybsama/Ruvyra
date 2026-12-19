// Package agent keeps track of the workers connected to /worker (agent and
// egress workers, Architecture §8) and dispatches jobs to them.
//
// The transport is not here: pkg/service reads worker messages and calls
// Register, Handle and Unregister; the registry answers through each worker's
// send function.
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
	"github.com/sonambharti/Ruvyra/pkg/utils"
)

// Dispatch defaults (Architecture §8).
const (
	DefaultAvailabilityTimeout = 5 * time.Second
	DefaultMaxAttempts         = 3
)

var (
	// ErrNoWorkers means no worker accepted the job.
	ErrNoWorkers = errors.New("no worker available")
	// ErrUnknownJob means the job isn't running on any connected worker.
	ErrUnknownJob = errors.New("job not found")
)

// SendFunc delivers one message to a worker. It must not block for long.
type SendFunc func(t protocol.MessageType, payload any) error

// Worker is one connected worker.
type Worker struct {
	ID        string
	Type      protocol.WorkerType
	AgentName string
	Namespace string
	Version   string
	MaxJobs   int
	// JoinURL is the server URL as this worker reached it; assignments
	// send it so the worker joins rooms through the same address.
	JoinURL string

	send SendFunc

	mu         sync.Mutex
	status     protocol.WorkerStatus
	load       float32
	activeJobs int
	jobs       map[string]*protocol.Job
	pending    map[string]chan *protocol.AvailabilityResponse // job id → answer
	gone       chan struct{}
}

// Info is a snapshot of a worker's state.
type Info struct {
	ID         string
	Type       protocol.WorkerType
	AgentName  string
	Status     protocol.WorkerStatus
	Load       float32
	ActiveJobs int
	MaxJobs    int
}

func (w *Worker) info() Info {
	w.mu.Lock()
	defer w.mu.Unlock()
	return Info{ID: w.ID, Type: w.Type, AgentName: w.AgentName, Status: w.status, Load: w.load, ActiveJobs: w.activeJobs, MaxJobs: w.MaxJobs}
}

// eligible reports whether the worker may be offered another job.
func (w *Worker) eligible() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status == protocol.WorkerAvailable && (w.MaxJobs <= 0 || w.activeJobs < w.MaxJobs)
}

// Hooks receive job events. They run on the caller's goroutine (the worker's
// read loop) and must not block.
type Hooks struct {
	// OnJobUpdate fires for every update_job from the worker running the job.
	OnJobUpdate func(job *protocol.Job, update *protocol.UpdateJobStatus)
	// OnJobLost fires for each unfinished job of a worker that disconnected.
	OnJobLost func(job *protocol.Job)
	// OnWorkerRegistered fires after a worker registered (pending dispatches
	// can be retried then).
	OnWorkerRegistered func(w *Worker)
}

// Registry is the set of connected workers.
type Registry struct {
	AvailabilityTimeout time.Duration
	MaxAttempts         int

	hooks  Hooks
	logger *slog.Logger

	mu      sync.Mutex
	workers map[string]*Worker
	jobs    map[string]*Worker // running job id → worker
}

// NewRegistry returns an empty registry.
func NewRegistry(hooks Hooks, logger *slog.Logger) *Registry {
	return &Registry{
		AvailabilityTimeout: DefaultAvailabilityTimeout,
		MaxAttempts:         DefaultMaxAttempts,
		hooks:               hooks,
		logger:              logger,
		workers:             map[string]*Worker{},
		jobs:                map[string]*Worker{},
	}
}

// SetHooks replaces the hooks (wiring order: the registry exists before its users).
func (r *Registry) SetHooks(h Hooks) {
	r.mu.Lock()
	r.hooks = h
	r.mu.Unlock()
}

func (r *Registry) getHooks() Hooks {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hooks
}

// Register adds a worker after its register message. joinURL is the server
// URL the worker connected to (see Worker.JoinURL).
func (r *Registry) Register(req *protocol.RegisterWorkerRequest, joinURL string, send SendFunc) *Worker {
	w := &Worker{
		ID:        utils.NewGUID(utils.AgentWorkerPrefix),
		Type:      req.WorkerType,
		AgentName: req.AgentName,
		Namespace: req.Namespace,
		Version:   req.Version,
		MaxJobs:   req.MaxJobs,
		JoinURL:   joinURL,
		send:      send,
		status:    protocol.WorkerAvailable,
		jobs:      map[string]*protocol.Job{},
		pending:   map[string]chan *protocol.AvailabilityResponse{},
		gone:      make(chan struct{}),
	}
	r.mu.Lock()
	r.workers[w.ID] = w
	r.mu.Unlock()
	r.logger.Info("worker registered", "worker", w.ID, "type", w.Type, "agent", w.AgentName, "max_jobs", w.MaxJobs)
	return w
}

// Registered runs the OnWorkerRegistered hook. The transport calls it once
// the registered reply is sent, so the worker is ready for availability
// requests.
func (r *Registry) Registered(w *Worker) {
	if h := r.getHooks().OnWorkerRegistered; h != nil {
		h(w)
	}
}

// HasWorker reports whether a worker of the type (and agent name, for agent
// workers) is connected.
func (r *Registry) HasWorker(wt protocol.WorkerType, agentName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.workers {
		if w.Type == wt && (wt != protocol.WorkerTypeAgent || w.AgentName == agentName) {
			return true
		}
	}
	return false
}

// Unregister removes a disconnected worker. Its unfinished jobs are reported
// through OnJobLost.
func (r *Registry) Unregister(w *Worker) {
	r.mu.Lock()
	if r.workers[w.ID] != w {
		r.mu.Unlock()
		return
	}
	delete(r.workers, w.ID)
	w.mu.Lock()
	lost := make([]*protocol.Job, 0, len(w.jobs))
	for id, j := range w.jobs {
		lost = append(lost, j)
		delete(r.jobs, id)
	}
	w.jobs = map[string]*protocol.Job{}
	w.mu.Unlock()
	hooks := r.hooks
	r.mu.Unlock()
	close(w.gone)
	r.logger.Info("worker unregistered", "worker", w.ID, "lost_jobs", len(lost))
	for _, j := range lost {
		if hooks.OnJobLost != nil {
			hooks.OnJobLost(j)
		}
	}
}

// Handle processes a worker message other than register and ping.
func (r *Registry) Handle(w *Worker, t protocol.MessageType, payload any) {
	switch m := payload.(type) {
	case *protocol.AvailabilityResponse:
		w.mu.Lock()
		ch := w.pending[m.JobID]
		delete(w.pending, m.JobID)
		w.mu.Unlock()
		if ch != nil {
			ch <- m // buffered
		}
	case *protocol.UpdateWorkerStatus:
		w.mu.Lock()
		if m.Status != "" {
			w.status = m.Status
		}
		w.load = m.Load
		w.activeJobs = m.ActiveJobs
		w.mu.Unlock()
	case *protocol.UpdateJobStatus:
		r.handleJobUpdate(w, m)
	default:
		r.logger.Debug("ignoring worker message", "worker", w.ID, "type", t)
	}
}

func (r *Registry) handleJobUpdate(w *Worker, m *protocol.UpdateJobStatus) {
	r.mu.Lock()
	if r.jobs[m.JobID] != w {
		r.mu.Unlock()
		r.logger.Warn("update for a job the worker doesn't run", "worker", w.ID, "job", m.JobID)
		return
	}
	w.mu.Lock()
	job := w.jobs[m.JobID]
	if m.Status == protocol.JobSuccess || m.Status == protocol.JobFailed {
		delete(w.jobs, m.JobID)
		delete(r.jobs, m.JobID)
		if w.activeJobs > 0 {
			w.activeJobs--
		}
	}
	w.mu.Unlock()
	hooks := r.hooks
	r.mu.Unlock()
	if hooks.OnJobUpdate != nil && job != nil {
		hooks.OnJobUpdate(job, m)
	}
}

// AssignFunc builds the assignment (join URL and token) once a worker has
// accepted the job.
type AssignFunc func(w *Worker, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error)

// Dispatch offers the job to eligible workers of the given type (and agent
// name, for agent workers), least loaded first. Each candidate gets an
// availability request; the first to accept is sent the assignment. At most
// MaxAttempts workers are asked, each for up to AvailabilityTimeout.
func (r *Registry) Dispatch(ctx context.Context, wt protocol.WorkerType, agentName string, job *protocol.Job, assign AssignFunc) (*Worker, error) {
	if job.ID == "" {
		job.ID = utils.NewGUID(utils.AgentJobPrefix)
	}
	tried := map[string]bool{}
	for attempt := 0; attempt < r.MaxAttempts; attempt++ {
		w := r.pick(wt, agentName, tried)
		if w == nil {
			break
		}
		tried[w.ID] = true
		resp, err := r.ask(ctx, w, job)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.logger.Info("worker did not take job", "worker", w.ID, "job", job.ID, "reason", err)
			continue
		}
		a, err := assign(w, resp)
		if err != nil {
			return nil, err
		}
		if !r.track(w, job) {
			continue // the worker left meanwhile
		}
		if err := w.send(protocol.WorkerAssignment, a); err != nil {
			r.untrack(w, job.ID)
			continue
		}
		r.logger.Info("job assigned", "worker", w.ID, "job", job.ID, "type", job.Type)
		return w, nil
	}
	return nil, ErrNoWorkers
}

// pick returns the least loaded eligible worker not yet tried.
func (r *Registry) pick(wt protocol.WorkerType, agentName string, tried map[string]bool) *Worker {
	r.mu.Lock()
	cands := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		if w.Type != wt || tried[w.ID] || (wt == protocol.WorkerTypeAgent && w.AgentName != agentName) {
			continue
		}
		cands = append(cands, w)
	}
	r.mu.Unlock()
	cands = slices.DeleteFunc(cands, func(w *Worker) bool { return !w.eligible() })
	if len(cands) == 0 {
		return nil
	}
	infos := make(map[*Worker]Info, len(cands))
	for _, w := range cands {
		infos[w] = w.info()
	}
	return slices.MinFunc(cands, func(a, b *Worker) int {
		ia, ib := infos[a], infos[b]
		return cmp.Or(cmp.Compare(ia.Load, ib.Load), cmp.Compare(ia.ActiveJobs, ib.ActiveJobs), cmp.Compare(a.ID, b.ID))
	})
}

var errRejected = errors.New("rejected")

// ask sends an availability request and waits for the answer.
func (r *Registry) ask(ctx context.Context, w *Worker, job *protocol.Job) (*protocol.AvailabilityResponse, error) {
	ch := make(chan *protocol.AvailabilityResponse, 1)
	w.mu.Lock()
	w.pending[job.ID] = ch
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.pending, job.ID)
		w.mu.Unlock()
	}()
	if err := w.send(protocol.WorkerAvailability, &protocol.AvailabilityRequest{Job: job}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(r.AvailabilityTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if !resp.Available {
			return nil, errRejected
		}
		return resp, nil
	case <-timer.C:
		return nil, errors.New("availability timeout")
	case <-w.gone:
		return nil, errors.New("worker disconnected")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Registry) track(w *Worker, job *protocol.Job) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers[w.ID] != w {
		return false
	}
	r.jobs[job.ID] = w
	w.mu.Lock()
	w.jobs[job.ID] = job
	w.activeJobs++ // until the worker's next update_worker
	w.mu.Unlock()
	return true
}

func (r *Registry) untrack(w *Worker, jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.jobs, jobID)
	w.mu.Lock()
	if _, ok := w.jobs[jobID]; ok {
		delete(w.jobs, jobID)
		w.activeJobs--
	}
	w.mu.Unlock()
}

// SendToJob sends a message to the worker running jobID.
func (r *Registry) SendToJob(jobID string, t protocol.MessageType, payload any) error {
	r.mu.Lock()
	w := r.jobs[jobID]
	r.mu.Unlock()
	if w == nil {
		return ErrUnknownJob
	}
	return w.send(t, payload)
}

// Terminate asks the worker running jobID to stop it. The job stays tracked
// until the worker reports it finished (or disconnects).
func (r *Registry) Terminate(jobID, reason string) error {
	return r.SendToJob(jobID, protocol.WorkerTerminate, &protocol.JobTermination{JobID: jobID, Reason: reason})
}

// Workers returns a snapshot of the connected workers of a type ("" = all).
func (r *Registry) Workers(wt protocol.WorkerType) []Info {
	r.mu.Lock()
	ws := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		if wt == "" || w.Type == wt {
			ws = append(ws, w)
		}
	}
	r.mu.Unlock()
	out := make([]Info, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.info())
	}
	slices.SortFunc(out, func(a, b Info) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
