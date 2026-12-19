// Package agents runs AI agents (or any server-side participant) as jobs
// dispatched by a Ruvyra server (Architecture §8, §10).
//
// A Worker connects to the server's /worker endpoint, registers under an
// agent name and accepts jobs up to MaxJobs. Each job gets a JobContext and
// runs the Entrypoint, which usually connects to the room and does its work:
//
//	w := agents.NewWorker(agents.WorkerOptions{
//		URL: "ws://localhost:7880", APIKey: key, APISecret: secret,
//		AgentName: "voice-assistant",
//		Entrypoint: func(ctx context.Context, job *agents.JobContext) error {
//			room, err := job.Connect(ctx, agents.AutoSubscribeAudioOnly)
//			...
//		},
//	})
//	err := w.Run(ctx)
//
// A job lasts until its Entrypoint returns an error, or (after it returned
// nil) until the room disconnects, Shutdown is called or the server
// terminates the job. An Entrypoint that returns nil without connecting ends
// the job.
package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/version"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

const (
	pingInterval = 10 * time.Second
	// reserveHold is how long an accepted offer holds a slot without an assignment.
	reserveHold = 30 * time.Second
)

// ParticipantOptions sets the agent participant's identity, name and
// metadata for one job. Empty fields use the server defaults (identity
// "agent-<job id>", name = agent name).
type ParticipantOptions struct {
	Identity string
	Name     string
	Metadata string
}

// WorkerOptions configures a Worker.
type WorkerOptions struct {
	// URL of the server: http(s):// or ws(s)://.
	URL       string
	APIKey    string
	APISecret string
	// AgentName is what dispatches ask for. Empty registers for automatic
	// dispatch: every new room without configured agents.
	AgentName string
	Namespace string
	// MaxJobs is how many jobs run at once (default: CPU count).
	MaxJobs int
	// Entrypoint runs each job. Required.
	Entrypoint func(ctx context.Context, job *JobContext) error
	// Request decides whether to take an offered job; nil accepts every job
	// while there is capacity.
	Request func(job *protocol.Job) (accept bool, p ParticipantOptions)
	// RoomOptions is the base for JobContext.Connect (Pion API, logger,
	// callbacks). AutoSubscribe is set by Connect.
	RoomOptions client.ConnectOptions
	Logger      *slog.Logger
}

// Worker is a connection to the server that runs jobs.
type Worker struct {
	opts WorkerOptions
	log  *slog.Logger

	writeMu sync.Mutex
	conn    *websocket.Conn

	mu         sync.Mutex
	id         string
	registered chan struct{} // closed on the first registration
	slots      map[string]*JobContext
	wg         sync.WaitGroup
}

// NewWorker returns a worker; call Run to connect.
func NewWorker(opts WorkerOptions) *Worker {
	if opts.MaxJobs <= 0 {
		opts.MaxJobs = runtime.NumCPU()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Worker{
		opts: opts, log: opts.Logger.With("agent", opts.AgentName),
		registered: make(chan struct{}), slots: map[string]*JobContext{},
	}
}

// ID returns the worker ID assigned at the last registration ("" before).
func (w *Worker) ID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.id
}

// Registered is closed once the worker has registered for the first time.
func (w *Worker) Registered() <-chan struct{} { return w.registered }

// ActiveJobs returns the number of running jobs.
func (w *Worker) ActiveJobs() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, j := range w.slots {
		if j.assigned {
			n++
		}
	}
	return n
}

// Run connects and serves jobs until ctx is cancelled, reconnecting with
// backoff (1 s doubling to 30 s). When the connection drops, running jobs are
// stopped: the server dispatches them again elsewhere.
func (w *Worker) Run(ctx context.Context) error {
	if w.opts.Entrypoint == nil {
		return errors.New("agents: Entrypoint is required")
	}
	backoff := time.Second
	for {
		start := time.Now()
		err := w.session(ctx)
		w.stopAll("worker disconnected")
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		w.log.Warn("agent worker connection lost, reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func workerURL(server string) (string, error) {
	u := strings.TrimRight(server, "/")
	switch {
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "ws://"), strings.HasPrefix(u, "wss://"):
	default:
		return "", fmt.Errorf("agents: server url must be http(s):// or ws(s)://")
	}
	return u + "/worker", nil
}

func (w *Worker) token() (string, error) {
	host, _ := os.Hostname()
	return auth.NewAccessToken(w.opts.APIKey, w.opts.APISecret).
		SetIdentity("agent-worker-" + host).SetGrants(&auth.Grants{Agent: true}).
		SetValidFor(time.Hour).ToJWT()
}

func (w *Worker) session(ctx context.Context) error {
	u, err := workerURL(w.opts.URL)
	if err != nil {
		return err
	}
	tok, err := w.token()
	if err != nil {
		return err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, u, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	cancel()
	if err != nil {
		return err
	}
	conn.SetReadLimit(1 << 20)
	defer conn.CloseNow()
	w.writeMu.Lock()
	w.conn = conn
	w.writeMu.Unlock()
	defer func() {
		w.writeMu.Lock()
		w.conn = nil
		w.writeMu.Unlock()
	}()

	if err := w.send(protocol.WorkerRegister, &protocol.RegisterWorkerRequest{
		WorkerType: protocol.WorkerTypeAgent, AgentName: w.opts.AgentName, Namespace: w.opts.Namespace,
		Version: version.Version, MaxJobs: w.opts.MaxJobs,
	}); err != nil {
		return err
	}
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	go w.pingLoop(sctx)
	go func() {
		<-sctx.Done()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()
	for {
		_, data, err := conn.Read(sctx)
		if err != nil {
			return err
		}
		mt, payload, err := protocol.DecodeServerWorkerMessage(data)
		if err != nil {
			w.log.Debug("bad server message", "err", err)
			continue
		}
		w.handle(sctx, mt, payload)
	}
}

func (w *Worker) send(t protocol.MessageType, payload any) error {
	b, err := protocol.Encode(t, payload)
	if err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.conn == nil {
		return errors.New("agents: not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.conn.Write(ctx, websocket.MessageText, b)
}

func (w *Worker) pingLoop(ctx context.Context) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = w.send(protocol.WorkerPing, &protocol.WorkerPingMsg{Timestamp: time.Now().UnixMilli()})
		}
	}
}

func (w *Worker) handle(ctx context.Context, mt protocol.MessageType, payload any) {
	switch m := payload.(type) {
	case *protocol.RegisteredResponse:
		w.mu.Lock()
		w.id = m.WorkerID
		select {
		case <-w.registered:
		default:
			close(w.registered)
		}
		w.mu.Unlock()
		w.log.Info("agent worker registered", "worker", m.WorkerID, "max_jobs", w.opts.MaxJobs)
		w.reportLoad()
	case *protocol.AvailabilityRequest:
		w.answer(m.Job)
	case *protocol.JobAssignment:
		w.start(ctx, m)
	case *protocol.JobTermination:
		w.mu.Lock()
		j := w.slots[m.JobID]
		w.mu.Unlock()
		if j != nil {
			w.log.Info("job terminated by server", "job", m.JobID, "reason", m.Reason)
			j.Shutdown(m.Reason)
		}
	case *protocol.WorkerPingMsg:
	default:
		w.log.Debug("ignoring server message", "type", mt)
	}
}

// answer replies to an availability request, holding a slot if accepted.
func (w *Worker) answer(job *protocol.Job) {
	if job == nil {
		return
	}
	resp := &protocol.AvailabilityResponse{JobID: job.ID}
	accept, popts := true, ParticipantOptions{}
	if w.opts.Request != nil {
		accept, popts = w.opts.Request(job)
	}
	if accept && w.reserve(job) {
		resp.Available = true
		resp.ParticipantIdentity, resp.ParticipantName, resp.ParticipantMetadata = popts.Identity, popts.Name, popts.Metadata
	}
	_ = w.send(protocol.WorkerAvailabilityResponse, resp)
}

func (w *Worker) reserve(job *protocol.Job) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, dup := w.slots[job.ID]; dup || len(w.slots) >= w.opts.MaxJobs {
		return false
	}
	w.slots[job.ID] = newJobContext(w, job)
	go func() {
		time.Sleep(reserveHold)
		w.mu.Lock()
		if j := w.slots[job.ID]; j != nil && !j.assigned {
			delete(w.slots, job.ID)
		}
		w.mu.Unlock()
	}()
	return true
}

func (w *Worker) start(ctx context.Context, a *protocol.JobAssignment) {
	if a.Job == nil {
		return
	}
	w.mu.Lock()
	j := w.slots[a.Job.ID]
	if j == nil { // assignment without a held slot: take one if we can
		if len(w.slots) >= w.opts.MaxJobs {
			w.mu.Unlock()
			_ = w.send(protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: a.Job.ID, Status: protocol.JobFailed, Error: "worker full"})
			return
		}
		j = newJobContext(w, a.Job)
		w.slots[a.Job.ID] = j
	}
	j.Job, j.url, j.token, j.assigned = a.Job, a.URL, a.Token, true
	w.wg.Add(1)
	w.mu.Unlock()

	w.log.Info("job started", "job", a.Job.ID, "room", roomName(a.Job))
	_ = w.send(protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: a.Job.ID, Status: protocol.JobRunning})
	w.reportLoad()
	go func() {
		defer w.wg.Done()
		err := j.run(ctx)
		w.mu.Lock()
		delete(w.slots, a.Job.ID)
		w.mu.Unlock()
		st := &protocol.UpdateJobStatus{JobID: a.Job.ID, Status: protocol.JobSuccess}
		if err != nil {
			st.Status, st.Error = protocol.JobFailed, err.Error()
			w.log.Warn("job failed", "job", a.Job.ID, "err", err)
		} else {
			w.log.Info("job finished", "job", a.Job.ID)
		}
		_ = w.send(protocol.WorkerUpdateJob, st)
		w.reportLoad()
	}()
}

func (w *Worker) reportLoad() {
	n := w.ActiveJobs()
	st := protocol.WorkerAvailable
	if n >= w.opts.MaxJobs {
		st = protocol.WorkerFull
	}
	_ = w.send(protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{
		Status: st, Load: float32(n) / float32(w.opts.MaxJobs), ActiveJobs: n,
	})
}

// stopAll shuts down every running job and waits for them.
func (w *Worker) stopAll(reason string) {
	w.mu.Lock()
	jobs := make([]*JobContext, 0, len(w.slots))
	for id, j := range w.slots {
		if j.assigned {
			jobs = append(jobs, j)
		} else {
			delete(w.slots, id)
		}
	}
	w.mu.Unlock()
	for _, j := range jobs {
		j.Shutdown(reason)
	}
	w.wg.Wait()
}

func roomName(j *protocol.Job) string {
	if j == nil || j.Room == nil {
		return ""
	}
	return j.Room.Name
}
