package service

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

const (
	workerRegisterTimeout = 10 * time.Second
	workerIdleTimeout     = 30 * time.Second // workers ping every 10 s
)

// handleWorker is the agent/egress worker endpoint (Architecture §8). The
// token needs room_record for egress workers and agent for agent workers.
func (s *Server) handleWorker(w http.ResponseWriter, r *http.Request) {
	_, claims, err := s.verifier.Verify(tokenFromRequest(r))
	if err != nil {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated, "invalid token")
		return
	}
	g := claims.Grants
	if g == nil || (!g.RoomRecord && !g.Agent) {
		writeError(w, http.StatusForbidden, codePermissionDenied, "room_record or agent grant required")
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxSignalMessage)
	log := s.logger.With("remote", r.RemoteAddr)
	sink := newWSSink(conn, log)
	defer sink.Close()

	// The first message must be register.
	ctx, cancel := context.WithTimeout(r.Context(), workerRegisterTimeout)
	_, data, err := conn.Read(ctx)
	cancel()
	if err != nil {
		return
	}
	mt, payload, err := protocol.DecodeWorkerMessage(data)
	req, ok := payload.(*protocol.RegisterWorkerRequest)
	if err != nil || mt != protocol.WorkerRegister || !ok {
		_ = conn.Close(websocket.StatusPolicyViolation, "register first")
		return
	}
	switch req.WorkerType {
	case protocol.WorkerTypeEgress:
		if !g.RoomRecord {
			_ = conn.Close(websocket.StatusPolicyViolation, "room_record grant required")
			return
		}
	case protocol.WorkerTypeAgent:
		if !g.Agent {
			_ = conn.Close(websocket.StatusPolicyViolation, "agent grant required")
			return
		}
	default:
		_ = conn.Close(websocket.StatusPolicyViolation, "unknown worker_type")
		return
	}

	wk := s.workers.Register(req, joinURL(r), sink.Send)
	defer s.workers.Unregister(wk)
	_ = sink.Send(protocol.WorkerRegistered, &protocol.RegisteredResponse{
		WorkerID:   wk.ID,
		ServerInfo: &protocol.ServerInfo{Version: version.Version, Protocol: version.ProtocolVersion, NodeID: s.nodeID, Region: s.cfg.Region},
	})
	go s.workers.Registered(wk)

	for {
		ctx, cancel := context.WithTimeout(r.Context(), workerIdleTimeout)
		_, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			return
		}
		mt, payload, err := protocol.DecodeWorkerMessage(data)
		if err != nil {
			log.Debug("bad worker message", "worker", wk.ID, "error", err)
			continue
		}
		switch mt {
		case protocol.WorkerPing:
			_ = sink.Send(protocol.WorkerPong, &protocol.WorkerPingMsg{Timestamp: time.Now().UnixMilli()})
		case protocol.WorkerPong, protocol.WorkerRegister:
		default:
			s.workers.Handle(wk, mt, payload)
		}
	}
}

// joinURL is the server address as the client reached it, as ws(s)://host.
func joinURL(r *http.Request) string {
	scheme := "ws"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "wss"
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh
	}
	return scheme + "://" + host
}

// egressGrants are the recorder's permissions: hidden, subscribe only.
func egressGrants(room string) *auth.Grants {
	g := &auth.Grants{RoomJoin: true, Room: room, Hidden: true, Recorder: true}
	g.SetCanPublish(false)
	g.SetCanPublishData(false)
	g.SetCanSubscribe(true)
	return g
}
