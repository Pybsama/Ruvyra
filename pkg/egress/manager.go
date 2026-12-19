package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/agent"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"github.com/sonambharti/Ruvyra/pkg/utils"
)

var (
	// ErrNotFound means no egress has that id.
	ErrNotFound = errors.New("egress not found")
	// ErrEnded means the egress has already finished.
	ErrEnded = errors.New("egress has ended")
	// ErrNoStreams means UpdateStream was called on an egress without stream outputs.
	ErrNoStreams = errors.New("egress has no stream outputs")
)

// RemoteError means another node's worker runs the egress; the caller
// forwards the request to NodeID.
type RemoteError struct{ NodeID string }

func (e *RemoteError) Error() string { return "egress runs on node " + e.NodeID }

// Event is an egress webhook event (egress_started, egress_updated, egress_ended).
type Event struct {
	Name string
	Info *protocol.EgressInfo
}

// live is a running egress on this node.
type live struct {
	info  *protocol.EgressInfo
	jobID string
	kind  string
}

// Manager runs egresses on this node: it dispatches jobs to egress workers
// through the registry, folds their updates into the stored EgressInfo and
// reports events.
type Manager struct {
	reg    *agent.Registry
	store  Store
	nodeID string
	logger *slog.Logger
	now    func() time.Time

	// OnEvent is called (without locks held) after each change, in order per egress.
	OnEvent func(Event)

	mu    sync.Mutex
	live  map[string]*live  // egress id → running egress
	byJob map[string]string // job id → egress id
	evMu  sync.Mutex        // serializes OnEvent calls
}

// NewManager wires a manager.
func NewManager(reg *agent.Registry, store Store, nodeID string, logger *slog.Logger) *Manager {
	return &Manager{
		reg: reg, store: store, nodeID: nodeID, logger: logger, now: time.Now,
		live: map[string]*live{}, byJob: map[string]string{},
	}
}

// StartParams describes a new egress.
type StartParams struct {
	Kind    string         // protocol.EgressRoomComposite | EgressTrack | EgressParticipant
	Room    *protocol.Room // the room being recorded
	Request any            // the full start request (secrets included)
	// Assign returns the server URL and join token worker w uses for egressID.
	Assign func(w *agent.Worker, egressID string) (url, token string, err error)
}

// Start dispatches a new egress to an egress worker. It fails with
// agent.ErrNoWorkers when no worker takes the job; nothing is stored then.
func (m *Manager) Start(ctx context.Context, p StartParams) (*protocol.EgressInfo, error) {
	raw, err := json.Marshal(p.Request)
	if err != nil {
		return nil, err
	}
	id := utils.NewGUID(utils.EgressPrefix)
	info := &protocol.EgressInfo{
		EgressID: id,
		RoomName: p.Room.Name,
		RoomID:   p.Room.SID,
		Status:   protocol.EgressStarting,
		Request:  RedactRequest(p.Request),
	}
	job := &protocol.Job{
		ID:     utils.NewGUID(utils.AgentJobPrefix),
		Type:   protocol.JobTypeEgress,
		Room:   p.Room,
		Egress: &protocol.EgressJob{EgressID: id, Request: raw, Type: p.Kind},
	}
	// Track the job before dispatch: the worker's first update can arrive
	// before Dispatch returns.
	m.mu.Lock()
	m.live[id] = &live{info: info, jobID: job.ID, kind: p.Kind}
	m.byJob[job.ID] = id
	m.mu.Unlock()

	_, err = m.reg.Dispatch(ctx, protocol.WorkerTypeEgress, "", job, func(w *agent.Worker, _ *protocol.AvailabilityResponse) (*protocol.JobAssignment, error) {
		url, token, err := p.Assign(w, id)
		if err != nil {
			return nil, err
		}
		return &protocol.JobAssignment{Job: job, URL: url, Token: token}, nil
	})
	if err != nil {
		m.mu.Lock()
		delete(m.live, id)
		delete(m.byJob, job.ID)
		m.mu.Unlock()
		return nil, err
	}
	telemetry.EgressActive(1)
	m.logger.Info("egress started", "egress", id, "room", p.Room.Name, "kind", p.Kind)

	m.mu.Lock()
	snap := cloneInfo(info)
	m.mu.Unlock()
	m.persist(snap)
	m.emit(Event{Name: protocol.EventEgressStarted, Info: snap})
	return snap, nil
}

// HandleJobUpdate folds a worker's update_job into the egress record.
func (m *Manager) HandleJobUpdate(job *protocol.Job, u *protocol.UpdateJobStatus) {
	m.mu.Lock()
	id, ok := m.byJob[job.ID]
	l := m.live[id]
	if !ok || l == nil {
		m.mu.Unlock()
		return
	}
	info := l.info
	before := info.Status
	if w := u.EgressInfo; w != nil {
		if w.Status != "" {
			info.Status = w.Status
		}
		if w.StartedAt != 0 {
			info.StartedAt = w.StartedAt
		}
		if w.EndedAt != 0 {
			info.EndedAt = w.EndedAt
		}
		if w.Error != "" {
			info.Error = w.Error
		}
		if w.FileResults != nil {
			info.FileResults = w.FileResults
		}
		if w.StreamResults != nil {
			info.StreamResults = w.StreamResults
			RedactInfo(info)
		}
		if w.SegmentResults != nil {
			info.SegmentResults = w.SegmentResults
		}
	}
	switch u.Status {
	case protocol.JobRunning:
		if info.Status == protocol.EgressStarting {
			info.Status = protocol.EgressActive
		}
	case protocol.JobFailed:
		if IsActive(info.Status) {
			info.Status = protocol.EgressFailed
		}
		if info.Error == "" {
			info.Error = u.Error
		}
	case protocol.JobSuccess:
		if IsActive(info.Status) {
			info.Status = protocol.EgressComplete
		}
	}
	// A stop request (ending) isn't undone by a late "active" report.
	if before == protocol.EgressEnding && info.Status == protocol.EgressActive {
		info.Status = protocol.EgressEnding
	}
	if info.Status == protocol.EgressActive && info.StartedAt == 0 {
		info.StartedAt = m.now().UnixMilli()
	}
	ended := !IsActive(info.Status)
	if ended {
		if info.EndedAt == 0 {
			info.EndedAt = m.now().UnixMilli()
		}
		delete(m.live, id)
		delete(m.byJob, job.ID)
	}
	snap := cloneInfo(info)
	m.mu.Unlock()

	if ended {
		telemetry.EgressActive(-1)
		m.logger.Info("egress ended", "egress", id, "status", snap.Status, "error", snap.Error)
	}
	m.persist(snap)
	name := protocol.EventEgressUpdated
	if ended {
		name = protocol.EventEgressEnded
	}
	m.emit(Event{Name: name, Info: snap})
}

// HandleJobLost fails the egress of a job whose worker disconnected.
func (m *Manager) HandleJobLost(job *protocol.Job) {
	m.HandleJobUpdate(job, &protocol.UpdateJobStatus{JobID: job.ID, Status: protocol.JobFailed, Error: "egress worker disconnected"})
}

// local returns a running egress on this node, or the stored record.
func (m *Manager) lookup(ctx context.Context, id string) (*live, *Record, error) {
	m.mu.Lock()
	l := m.live[id]
	m.mu.Unlock()
	if l != nil {
		return l, nil, nil
	}
	rec, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil {
		return nil, nil, ErrNotFound
	}
	if IsActive(rec.Info.Status) && rec.NodeID != m.nodeID {
		return nil, rec, &RemoteError{NodeID: rec.NodeID}
	}
	return nil, rec, nil
}

// Stop asks the worker to finish the egress. The egress is "ending" until
// the worker reports it complete.
func (m *Manager) Stop(ctx context.Context, id string) (*protocol.EgressInfo, error) {
	l, rec, err := m.lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	if l == nil {
		if IsActive(rec.Info.Status) {
			// Stored as running here, but no live job: this node restarted.
			rec.Info.Status = protocol.EgressAborted
			rec.Info.Error = "egress lost (server restarted)"
			rec.Info.EndedAt = m.now().UnixMilli()
			m.persist(rec.Info)
			return rec.Info, nil
		}
		return nil, ErrEnded
	}
	m.mu.Lock()
	if l.info.Status == protocol.EgressEnding {
		snap := cloneInfo(l.info)
		m.mu.Unlock()
		return snap, nil
	}
	l.info.Status = protocol.EgressEnding
	jobID := l.jobID
	snap := cloneInfo(l.info)
	m.mu.Unlock()

	if err := m.reg.Terminate(jobID, "stopped"); err != nil {
		// The worker is gone; HandleJobLost has failed it or will shortly.
		m.logger.Warn("terminate egress failed", "egress", id, "err", err)
	}
	m.persist(snap)
	m.emit(Event{Name: protocol.EventEgressUpdated, Info: snap})
	return snap, nil
}

// UpdateStream adds or removes stream URLs of a running composite or
// participant egress. The new URLs show up in stream_results once the
// worker reports them.
func (m *Manager) UpdateStream(ctx context.Context, req *protocol.UpdateStreamRequest) (*protocol.EgressInfo, error) {
	l, _, err := m.lookup(ctx, req.EgressID)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, ErrEnded
	}
	if l.kind == protocol.EgressTrack {
		return nil, ErrNoStreams
	}
	for _, u := range req.AddOutputURLs {
		if err := ValidateStreamURL(u); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	jobID := l.jobID
	snap := cloneInfo(l.info)
	m.mu.Unlock()
	if err := m.reg.SendToJob(jobID, protocol.WorkerUpdateStream, &protocol.UpdateStreamJob{
		JobID: jobID, AddOutputURLs: req.AddOutputURLs, RemoveOutputURLs: req.RemoveOutputURLs,
	}); err != nil {
		return nil, ErrEnded
	}
	return snap, nil
}

// List returns stored egresses, optionally for one room and only active ones.
func (m *Manager) List(ctx context.Context, room string, activeOnly bool) ([]*protocol.EgressInfo, error) {
	recs, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*protocol.EgressInfo, 0, len(recs))
	for _, r := range recs {
		if (room != "" && r.Info.RoomName != room) || (activeOnly && !IsActive(r.Info.Status)) {
			continue
		}
		out = append(out, r.Info)
	}
	slices.SortFunc(out, func(a, b *protocol.EgressInfo) int { return strings.Compare(a.EgressID, b.EgressID) })
	return out, nil
}

// Active reports whether this node runs an egress for the room.
func (m *Manager) Active(room string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.live {
		if l.info.RoomName == room {
			return true
		}
	}
	return false
}

// StopRoom stops every egress of a room that closed (workers normally notice
// on their own when the recorder is disconnected).
func (m *Manager) StopRoom(room string) {
	m.mu.Lock()
	var ids []string
	for id, l := range m.live {
		if l.info.RoomName == room {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		if _, err := m.Stop(context.Background(), id); err != nil && !errors.Is(err, ErrEnded) {
			m.logger.Warn("stop egress of closed room failed", "egress", id, "err", err)
		}
	}
}

func (m *Manager) persist(info *protocol.EgressInfo) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.store.Put(ctx, Record{Info: info, NodeID: m.nodeID}); err != nil {
		m.logger.Warn("store egress failed", "egress", info.EgressID, "err", err)
	}
}

func (m *Manager) emit(ev Event) {
	if m.OnEvent == nil {
		return
	}
	m.evMu.Lock()
	defer m.evMu.Unlock()
	m.OnEvent(ev)
}

// ValidateStreamURL accepts rtmp:// and rtmps:// URLs with a host.
func ValidateStreamURL(u string) error {
	if !(strings.HasPrefix(u, "rtmp://") || strings.HasPrefix(u, "rtmps://")) {
		return fmt.Errorf("stream url must be rtmp:// or rtmps://")
	}
	if RedactStreamURL(u) == Redacted {
		return fmt.Errorf("invalid stream url")
	}
	return nil
}
