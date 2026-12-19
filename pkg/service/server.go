// Package service exposes Ruvyra over HTTP: client signaling (/rtc), the server
// API (/api), workers (/worker) and health/metrics endpoints.
package service

import (
	"context"
	"errors"
	"fmt"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"

	"github.com/sonambharti/Ruvyra/pkg/agent"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/routing"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
	"github.com/sonambharti/Ruvyra/pkg/turn"
	"github.com/sonambharti/Ruvyra/pkg/utils"
	"github.com/sonambharti/Ruvyra/pkg/version"
	"github.com/sonambharti/Ruvyra/pkg/webhook"
)

// Server is the Ruvyra HTTP server.
type Server struct {
	cfg      *config.Config
	logger   *slog.Logger
	verifier *auth.Verifier
	webrtc   *rtc.WebRTCConfig
	rooms    *rtc.RoomManager
	turn     *turn.Server
	webhooks *webhook.Notifier
	router   routing.Router
	selector routing.Selector
	cluster  *clusterSync
	workers  *agent.Registry // /worker connections (agent and egress workers)
	agents   *agent.Dispatcher
	egress   *egress.Manager
	egressRC *redis.Client // egress record store, when Redis is configured
	nodeID   string
	mux      *http.ServeMux
	servers  []*http.Server
	ready    atomic.Bool
	closed   sync.Once
	cancel   context.CancelFunc
	proxyMu  sync.Mutex
	proxies  map[*websocket.Conn]struct{} // client side of proxied /rtc connections
}

// NewServer wires the server from configuration.
func NewServer(cfg *config.Config, logger *slog.Logger) (*Server, error) {
	wc, err := rtc.NewWebRTCConfig(cfg, logger)
	if err != nil {
		return nil, err
	}
	nodeID := utils.NewGUID(utils.NodePrefix)
	s := &Server{
		cfg:      cfg,
		logger:   logger.With("node", nodeID),
		verifier: auth.NewVerifier(auth.MapKeyProvider(cfg.Keys), cfg.Auth.MaxTTL.D(), cfg.Auth.ClockSkew.D()),
		webrtc:   wc,
		nodeID:   nodeID,
		mux:      http.NewServeMux(),
		proxies:  map[*websocket.Conn]struct{}{},
	}
	s.router, err = routing.New(cfg, routing.Options{
		NodeID: nodeID, IP: privateIP(), Port: int(cfg.Port), Region: cfg.Region,
		Version: version.Version, Stats: s.nodeStats,
	}, s.logger)
	if err != nil {
		_ = wc.Close()
		return nil, err
	}
	s.selector = routing.NewSelector(cfg.NodeSelector, cfg.Region)
	s.cluster = newClusterSync(s.router, s.logger)
	if err := s.setupEgress(); err != nil {
		_ = wc.Close()
		_ = s.router.UnregisterNode(context.Background())
		return nil, err
	}
	s.setupAgents()
	listeners := multiListener{s.cluster, egressListener{s: s}, agentListener{s: s}}
	if len(cfg.Webhook.URLs) > 0 {
		key := cfg.Webhook.APIKey // required by config validation when urls are set
		s.webhooks = webhook.New(cfg.Webhook.URLs, key, cfg.Keys[key], webhook.Options{}, s.logger)
		listeners = append(listeners, webhookListener{n: s.webhooks})
	}
	s.rooms = rtc.NewRoomManager(cfg, wc, nodeID, listeners, s.logger)
	s.cluster.rooms = s.rooms
	telemetry.SetSnapshotSource(s.rooms.Stats)
	if s.turn, err = turn.NewServer(cfg, s.logger); err != nil {
		_ = wc.Close()
		_ = s.router.UnregisterNode(context.Background())
		return nil, err
	}
	s.routes()
	return s, nil
}

// Close shuts down at once, without draining: rooms are closed (clients are
// told to reconnect), then everything else is released. Safe to call more
// than once and after Stop.
func (s *Server) Close() { s.closed.Do(s.shutdown) }

func (s *Server) shutdown() {
	s.ready.Store(false)
	// Forget each room in the cluster before telling its clients to
	// reconnect, so their next join can be placed on another node.
	s.rooms.Close(s.releaseNow)
	// Proxied clients belong to rooms on other nodes: drop their signaling
	// without a leave, so they resume (through another node) and keep their
	// session.
	s.closeProxies()
	s.stopWebhooks()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range s.servers {
		_ = srv.Shutdown(ctx)
	}
	if s.cancel != nil {
		s.cancel()
		<-s.cluster.done // flush queued room-state updates
	}
	s.unregister()
	if s.egressRC != nil {
		_ = s.egressRC.Close()
	}
	_ = s.webrtc.Close()
	_ = s.turn.Close()
}

// setupEgress creates the worker registry and the egress manager. Egress
// records live in Redis when it is configured (cluster-wide ListEgress and
// forwarding), in memory otherwise.
func (s *Server) setupEgress() error {
	s.workers = agent.NewRegistry(agent.Hooks{}, s.logger.With("component", "workers"))
	var store egress.Store = egress.NewMemoryStore()
	if s.cfg.Redis.IsConfigured() {
		rc, err := routing.NewRedisClient(s.cfg.Redis)
		if err != nil {
			return err
		}
		s.egressRC = rc
		store = egress.NewRedisStore(rc)
	}
	s.egress = egress.NewManager(s.workers, store, s.nodeID, s.logger.With("component", "egress"))
	s.egress.OnEvent = s.onEgressEvent
	s.workers.SetHooks(agent.Hooks{
		OnJobUpdate: func(job *protocol.Job, u *protocol.UpdateJobStatus) {
			if job.Type == protocol.JobTypeEgress {
				s.egress.HandleJobUpdate(job, u)
			} else {
				s.agents.HandleJobUpdate(job, u)
			}
		},
		OnJobLost: func(job *protocol.Job) {
			if job.Type == protocol.JobTypeEgress {
				s.egress.HandleJobLost(job)
			} else {
				s.agents.HandleJobLost(job)
			}
		},
		OnWorkerRegistered: func(w *agent.Worker) { s.agents.WorkerRegistered(w) },
	})
	return nil
}

// releaseNow clears a room's cluster state synchronously (shutdown path).
func (s *Server) releaseNow(room string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.router.ClearRoomState(ctx, room); err != nil {
		s.logger.Warn("clear room state failed", "room", room, "err", err)
	}
}

func (s *Server) trackProxy(c *websocket.Conn, add bool) {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	if add {
		s.proxies[c] = struct{}{}
	} else {
		delete(s.proxies, c)
	}
}

func (s *Server) closeProxies() {
	s.proxyMu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.proxies))
	for c := range s.proxies {
		conns = append(conns, c)
	}
	s.proxyMu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

// unregister removes the node from the cluster after local rooms are closed.
func (s *Server) unregister() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.router.UnregisterNode(ctx); err != nil {
		s.logger.Warn("unregister node failed", "err", err)
	}
}

// RoomManager exposes the room manager (tests, wiring).
func (s *Server) RoomManager() *rtc.RoomManager { return s.rooms }

// Workers exposes the connected agent/egress workers (tests, metrics).
func (s *Server) Workers() *agent.Registry { return s.workers }

// Handler returns the HTTP handler (for tests with httptest).
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /rtc", s.handleRTC)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			writeError(w, http.StatusServiceUnavailable, codeUnavailable, "not ready")
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("Ruvyra OK"))
	})
	if s.cfg.Prometheus.Port == 0 {
		s.mux.Handle("GET /metrics", telemetry.Handler())
	}
	s.mux.HandleFunc("GET /worker", s.handleWorker)
	s.registerRoomService()
	s.registerEgressService()
	s.registerAgentDispatchService()
	s.registerInternalRoutes()
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, codeInvalidArgument, "use POST")
			return
		}
		writeError(w, http.StatusNotFound, codeNotFound, "unknown method")
	})
	if s.cfg.Development {
		s.registerDevRoutes()
	}
}

// StartWorkers registers the node with the router and starts background
// loops without binding listeners. Start calls it; tests that serve Handler
// call it directly.
func (s *Server) StartWorkers() error {
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.router.RegisterNode(ctx); err != nil {
		cancel()
		return err
	}
	s.cancel = cancel
	go s.rooms.Run(ctx)
	go s.cluster.run(ctx)
	return nil
}

// Start begins serving. It returns once listeners are bound.
func (s *Server) Start() error {
	if err := s.StartWorkers(); err != nil {
		return err
	}
	cancel := s.cancel

	for _, addr := range s.cfg.BindAddresses {
		hostPort := net.JoinHostPort(addr, strconv.Itoa(int(s.cfg.Port)))
		ln, err := net.Listen("tcp", hostPort)
		if err != nil {
			cancel()
			return fmt.Errorf("listen %s: %w", hostPort, err)
		}
		srv := &http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		s.servers = append(s.servers, srv)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("http server failed", "error", err)
			}
		}()
		s.logger.Info("listening", "addr", ln.Addr().String())
	}
	if p := s.cfg.Prometheus.Port; p != 0 {
		addr := net.JoinHostPort(s.cfg.BindAddresses[0], strconv.Itoa(int(p)))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			cancel()
			return fmt.Errorf("listen metrics %s: %w", addr, err)
		}
		mm := http.NewServeMux()
		mm.Handle("GET /metrics", telemetry.Handler())
		srv := &http.Server{Handler: mm, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		s.servers = append(s.servers, srv)
		go func() { _ = srv.Serve(ln) }()
		s.logger.Info("metrics listening", "addr", ln.Addr().String())
	}
	if p := s.cfg.PprofPort; p != 0 {
		addr := net.JoinHostPort(s.cfg.BindAddresses[0], strconv.Itoa(int(p)))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			cancel()
			return fmt.Errorf("listen pprof %s: %w", addr, err)
		}
		pm := http.NewServeMux()
		pm.HandleFunc("/debug/pprof/", pprof.Index)
		pm.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		pm.HandleFunc("/debug/pprof/profile", pprof.Profile)
		pm.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		pm.HandleFunc("/debug/pprof/trace", pprof.Trace)
		srv := &http.Server{Handler: pm, ReadHeaderTimeout: 10 * time.Second}
		s.servers = append(s.servers, srv)
		go func() { _ = srv.Serve(ln) }()
		s.logger.Warn("pprof listening; keep this port private", "addr", ln.Addr().String())
	}
	s.ready.Store(true)
	return nil
}

// Stop drains the node, then shuts down (Architecture §4, Task 4.7).
//
// Draining: /readyz answers 503 (load balancers stop sending new clients),
// the node is marked DRAINING in the cluster (no new rooms are placed here)
// and creating rooms locally is refused, while existing rooms keep running
// and accept new participants. Draining ends when the last room has closed
// on its own, after shutdown_timeout, or when ctx is cancelled (a second
// signal); remaining rooms are then closed as in Close.
func (s *Server) Stop(ctx context.Context) {
	s.Drain()
	timeout := s.cfg.ShutdownTimeout.D()
	s.logger.Info("draining", "rooms", s.rooms.NumRooms(), "timeout", timeout)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
wait:
	for s.rooms.NumRooms() > 0 {
		select {
		case <-tick.C:
		case <-deadline.C:
			s.logger.Info("drain timeout, closing remaining rooms", "rooms", s.rooms.NumRooms())
			break wait
		case <-ctx.Done():
			s.logger.Info("drain cancelled, closing remaining rooms", "rooms", s.rooms.NumRooms())
			break wait
		}
	}
	s.Close()
}

// Drain puts the node in draining mode (see Stop) and returns immediately.
func (s *Server) Drain() {
	s.ready.Store(false)
	s.rooms.SetDraining()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.router.SetNodeState(ctx, routing.StateDraining); err != nil {
		s.logger.Warn("set draining failed", "err", err)
	}
}

// stopWebhooks flushes queued webhooks (room_finished etc.) for up to 5 s.
func (s *Server) stopWebhooks() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.webhooks.Stop(ctx)
}
