// Package worker connects an egress worker to a Ruvyra server's /worker
// endpoint (Architecture §8, §9): it registers, accepts jobs within its
// capacity, runs them as pipelines and reports their status.
package worker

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

	"github.com/sonambharti/Ruvyra/egress/pipeline"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

const pingInterval = 10 * time.Second

// Config configures a worker.
type Config struct {
	ServerURL string // http(s):// or ws(s)://
	APIKey    string
	APISecret string
	// Capacity in cost units (composite 3, participant 2, track 1); default
	// is the number of CPUs.
	Capacity    float64
	NewPipeline pipeline.Factory
	Logger      *slog.Logger
}

// Worker is a connected egress worker.
type Worker struct {
	cfg Config
	log *slog.Logger

	writeMu sync.Mutex
	conn    *websocket.Conn

	mu   sync.Mutex
	used float64
	jobs map[string]*job // job id → running job
	wg   sync.WaitGroup
}

type job struct {
	id     string
	params *pipeline.Params
	cost   float64
	cancel context.CancelFunc
	pipe   pipeline.Pipeline
	info   *protocol.EgressInfo // what we report
	mu     sync.Mutex
}

// New returns a worker; call Run to connect.
func New(cfg Config) *Worker {
	if cfg.Capacity <= 0 {
		cfg.Capacity = float64(runtime.NumCPU())
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Worker{cfg: cfg, log: cfg.Logger, jobs: map[string]*job{}}
}

// Run connects and serves jobs until ctx is cancelled, reconnecting with
// backoff. Running jobs are stopped (and finalized) when the connection
// drops, because the server fails them then.
func (w *Worker) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		start := time.Now()
		err := w.session(ctx)
		w.stopAll()
		if ctx.Err() != nil {
			w.wg.Wait()
			return nil
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		w.log.Warn("worker connection lost, reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			w.wg.Wait()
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
		return "", fmt.Errorf("server url must be http(s):// or ws(s)://")
	}
	return u + "/worker", nil
}

func (w *Worker) token() (string, error) {
	host, _ := os.Hostname()
	g := &auth.Grants{RoomRecord: true}
	return auth.NewAccessToken(w.cfg.APIKey, w.cfg.APISecret).
		SetIdentity("egress-worker-" + host).SetGrants(g).SetValidFor(time.Hour).ToJWT()
}

// session is one connection.
func (w *Worker) session(ctx context.Context) error {
	u, err := workerURL(w.cfg.ServerURL)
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

	if err := w.send(protocol.WorkerRegister, &protocol.RegisterWorkerRequest{
		WorkerType: protocol.WorkerTypeEgress, Version: version.Version, MaxJobs: int(w.cfg.Capacity),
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
		return errors.New("not connected")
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
		w.log.Info("egress worker registered", "worker", m.WorkerID, "capacity", w.cfg.Capacity)
		w.reportLoad()
	case *protocol.AvailabilityRequest:
		ok := m.Job != nil && m.Job.Egress != nil && w.reserve(m.Job.ID, pipeline.Cost(m.Job.Egress.Type))
		_ = w.send(protocol.WorkerAvailabilityResponse, &protocol.AvailabilityResponse{JobID: jobID(m.Job), Available: ok})
	case *protocol.JobAssignment:
		w.start(ctx, m)
	case *protocol.JobTermination:
		w.mu.Lock()
		j := w.jobs[m.JobID]
		w.mu.Unlock()
		if j != nil && j.cancel != nil {
			w.log.Info("stopping egress", "egress", j.params.EgressID, "reason", m.Reason)
			j.cancel()
		}
	case *protocol.UpdateStreamJob:
		w.mu.Lock()
		j := w.jobs[m.JobID]
		w.mu.Unlock()
		if j != nil && j.pipe != nil {
			if err := j.pipe.UpdateStream(m.AddOutputURLs, m.RemoveOutputURLs); err != nil {
				w.log.Warn("update stream failed", "egress", j.params.EgressID, "err", err)
			}
		}
	case *protocol.WorkerPingMsg:
	default:
		w.log.Debug("ignoring server message", "type", mt)
	}
}

func jobID(j *protocol.Job) string {
	if j == nil {
		return ""
	}
	return j.ID
}

// reserve holds capacity for a job between availability and assignment.
func (w *Worker) reserve(id string, cost float64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, dup := w.jobs[id]; dup || w.used+cost > w.cfg.Capacity {
		return false
	}
	w.used += cost
	w.jobs[id] = &job{id: id, cost: cost}
	// An assignment normally follows at once; release the hold if not.
	go func() {
		time.Sleep(30 * time.Second)
		w.mu.Lock()
		if j := w.jobs[id]; j != nil && j.params == nil {
			delete(w.jobs, id)
			w.used -= cost
		}
		w.mu.Unlock()
	}()
	return true
}

func (w *Worker) start(ctx context.Context, a *protocol.JobAssignment) {
	params, err := pipeline.ParseJob(a)
	id := jobID(a.Job)
	if err != nil {
		w.finish(id, &protocol.EgressInfo{Status: protocol.EgressFailed, Error: err.Error()}, err)
		return
	}
	w.mu.Lock()
	j := w.jobs[id]
	if j == nil { // assignment without availability (shouldn't happen): reserve now
		j = &job{id: id, cost: pipeline.Cost(params.Kind)}
		w.jobs[id] = j
		w.used += j.cost
	}
	jctx, cancel := context.WithCancel(ctx)
	j.params, j.cancel = params, cancel
	j.info = &protocol.EgressInfo{EgressID: params.EgressID, RoomName: params.Room.Name, RoomID: params.Room.SID, Status: protocol.EgressStarting}
	w.mu.Unlock()
	w.reportLoad()

	pipe, err := w.cfg.NewPipeline(params)
	if err != nil {
		cancel()
		w.finish(id, &protocol.EgressInfo{Status: protocol.EgressFailed, Error: err.Error()}, err)
		return
	}
	j.mu.Lock()
	j.pipe = pipe
	j.mu.Unlock()
	w.log.Info("egress job started", "egress", params.EgressID, "kind", params.Kind, "room", params.Room.Name)
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer cancel()
		final, err := pipe.Run(jctx, func(info *protocol.EgressInfo) { w.progress(id, info) })
		if final == nil {
			final = &protocol.EgressInfo{}
		}
		w.finish(id, final, err)
	}()
}

// progress forwards a pipeline report as update_job running.
func (w *Worker) progress(id string, info *protocol.EgressInfo) {
	w.mu.Lock()
	j := w.jobs[id]
	w.mu.Unlock()
	if j == nil {
		return
	}
	j.mu.Lock()
	merge(j.info, info)
	snap := *j.info
	j.mu.Unlock()
	_ = w.send(protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: id, Status: protocol.JobRunning, EgressInfo: &snap})
}

func merge(dst, src *protocol.EgressInfo) {
	if src.Status != "" {
		dst.Status = src.Status
	}
	if src.StartedAt != 0 {
		dst.StartedAt = src.StartedAt
	}
	if src.EndedAt != 0 {
		dst.EndedAt = src.EndedAt
	}
	if src.Error != "" {
		dst.Error = src.Error
	}
	if src.FileResults != nil {
		dst.FileResults = src.FileResults
	}
	if src.StreamResults != nil {
		dst.StreamResults = src.StreamResults
	}
	if src.SegmentResults != nil {
		dst.SegmentResults = src.SegmentResults
	}
}

// finish reports the end of a job and frees its capacity.
func (w *Worker) finish(id string, final *protocol.EgressInfo, runErr error) {
	w.mu.Lock()
	j := w.jobs[id]
	delete(w.jobs, id)
	if j != nil {
		w.used -= j.cost
	}
	w.mu.Unlock()
	info := &protocol.EgressInfo{}
	if j != nil && j.info != nil {
		j.mu.Lock()
		*info = *j.info
		j.mu.Unlock()
	}
	merge(info, final)
	status := protocol.JobSuccess
	if runErr != nil {
		status = protocol.JobFailed
		info.Status = protocol.EgressFailed
		if info.Error == "" {
			info.Error = runErr.Error()
		}
	} else if info.Status != protocol.EgressFailed {
		info.Status = protocol.EgressComplete
	}
	if info.EndedAt == 0 {
		info.EndedAt = time.Now().UnixMilli()
	}
	if runErr != nil {
		w.log.Warn("egress job failed", "egress", info.EgressID, "err", runErr)
	} else {
		w.log.Info("egress job complete", "egress", info.EgressID)
	}
	_ = w.send(protocol.WorkerUpdateJob, &protocol.UpdateJobStatus{JobID: id, Status: status, Error: info.Error, EgressInfo: info})
	w.reportLoad()
}

func (w *Worker) reportLoad() {
	w.mu.Lock()
	used, n := w.used, 0
	for _, j := range w.jobs {
		if j.params != nil {
			n++
		}
	}
	w.mu.Unlock()
	st := protocol.WorkerAvailable
	if w.cfg.Capacity-used < 1 {
		st = protocol.WorkerFull
	}
	_ = w.send(protocol.WorkerUpdateWorker, &protocol.UpdateWorkerStatus{Status: st, Load: float32(used / w.cfg.Capacity), ActiveJobs: n})
}

// stopAll cancels running jobs (connection lost or shutting down) and waits
// for them to finalize.
func (w *Worker) stopAll() {
	w.mu.Lock()
	for _, j := range w.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
	w.mu.Unlock()
	w.wg.Wait()
}
