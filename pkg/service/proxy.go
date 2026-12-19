package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/routing"
)

// Node-to-node forwarding (Architecture §4, ADR-008). A node that receives a
// request for a room another node owns relays it to the owner's /internal/*
// endpoint, signed with the cluster secret. The owner still verifies the
// client's own token, so the internal signature adds trust, never grants.

const (
	internalRTCPath  = "/internal/rtc"
	internalAPIPath  = "/internal/api/"
	proxyDialTimeout = 10 * time.Second
	// proxyIdleTimeout bounds silence from the owner. The client pings every
	// few seconds and the owner answers each ping, so a healthy link is never
	// this quiet; a dead owner (no FIN/RST) is detected here.
	proxyIdleTimeout = 2 * pingTimeout
)

// internalClient forwards API calls between nodes.
var internalClient = &http.Client{Timeout: 15 * time.Second}

func nodeAddr(n *routing.NodeInfo) string {
	return net.JoinHostPort(n.IP, strconv.Itoa(n.Port))
}

// verifyInternal checks the internal signature of a request to /internal/*.
func (s *Server) verifyInternal(w http.ResponseWriter, r *http.Request) bool {
	err := auth.VerifyInternal(s.cfg.ClusterSecret(), r.Header.Get(auth.InternalHeader), r.Method, r.URL.Path, time.Now())
	if err != nil {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated, "invalid internal signature")
		return false
	}
	return true
}

func (s *Server) registerInternalRoutes() {
	s.mux.HandleFunc("GET "+internalRTCPath, func(w http.ResponseWriter, r *http.Request) {
		if s.verifyInternal(w, r) {
			s.serveRTC(w, r, true)
		}
	})
	// API methods are registered under /internal/api/ by registerAPI.
}

// internalHeaders returns the headers for a request to another node: the
// internal signature plus the client's Authorization and address.
func (s *Server) internalHeaders(r *http.Request, method, path string) http.Header {
	h := http.Header{}
	h.Set(auth.InternalHeader, auth.SignInternal(s.cfg.ClusterSecret(), method, path, time.Now()))
	if a := r.Header.Get("Authorization"); a != "" {
		h.Set("Authorization", a)
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		h.Set("X-Forwarded-For", ip)
	}
	return h
}

// proxyRTC relays a client signaling connection to the room's owner. The
// upstream is dialed first so the owner's HTTP errors (bad token, room not
// found, draining) reach the client unchanged; then frames are piped both
// ways until either side closes. Media does not pass through here: the
// owner's SDP carries its own ICE candidates.
func (s *Server) proxyRTC(w http.ResponseWriter, r *http.Request, owner *routing.NodeInfo) {
	log := s.logger.With("owner", owner.ID)
	// The token moves from the query to a header: dial errors quote the URL
	// and are logged below (Security.md §5).
	q := r.URL.Query()
	q.Del("access_token")
	headers := s.internalHeaders(r, http.MethodGet, internalRTCPath)
	headers.Set("Authorization", "Bearer "+tokenFromRequest(r))
	target := "ws://" + nodeAddr(owner) + internalRTCPath + "?" + q.Encode()
	dctx, cancel := context.WithTimeout(r.Context(), proxyDialTimeout)
	up, resp, err := websocket.Dial(dctx, target, &websocket.DialOptions{HTTPHeader: headers})
	cancel()
	if err != nil {
		if resp != nil && resp.StatusCode >= 400 {
			copyResponse(w, resp)
			return
		}
		log.Warn("signal proxy dial failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "room host unreachable")
		return
	}
	up.SetReadLimit(maxSignalMessage)

	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		up.CloseNow()
		return
	}
	down.SetReadLimit(maxSignalMessage)
	s.trackProxy(down, true)
	defer s.trackProxy(down, false)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	errc := make(chan error, 2)
	go func() { errc <- pipeWS(ctx, down, up, pingTimeout) }()
	go func() { errc <- pipeWS(ctx, up, down, proxyIdleTimeout) }()
	first := <-errc
	stop()
	<-errc
	// Pass a clean close (code + reason) on to the other side.
	code, reason := websocket.StatusGoingAway, "peer disconnected"
	if st := websocket.CloseStatus(first); st != -1 {
		code, reason = st, ""
	}
	_ = up.Close(code, reason)
	_ = down.Close(code, reason)
}

// pipeWS copies frames from src to dst. Each read must arrive within idle.
func pipeWS(ctx context.Context, src, dst *websocket.Conn, idle time.Duration) error {
	for {
		rctx, cancel := context.WithTimeout(ctx, idle)
		typ, data, err := src.Read(rctx)
		cancel()
		if err != nil {
			return err
		}
		if err := dst.Write(ctx, typ, data); err != nil {
			return err
		}
	}
}

// copyResponse writes a short upstream HTTP response back to the client.
func copyResponse(w http.ResponseWriter, resp *http.Response) {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	if resp.Body != nil {
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxAPIBody))
	}
}

// forwardAPI replays an API call on the room's owner and relays its answer.
// The body is sent byte for byte so body-bound tokens (sha256 claim) still
// verify there.
func (s *Server) forwardAPI(w http.ResponseWriter, r *http.Request, name string, body []byte, owner *routing.NodeInfo) {
	path := internalAPIPath + name
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+nodeAddr(owner)+path, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternal, "internal error")
		return
	}
	req.Header = s.internalHeaders(r, http.MethodPost, path)
	req.Header.Set("Content-Type", "application/json")
	resp, err := internalClient.Do(req)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn("api forward failed", "method", name, "owner", owner.ID, "err", err)
		}
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "room host unreachable")
		return
	}
	defer resp.Body.Close()
	copyResponse(w, resp)
}
