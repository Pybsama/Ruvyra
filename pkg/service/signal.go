package service

import (
	"context"
	"errors"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/logger"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

const (
	maxSignalMessage = 1 << 20 // 1 MiB (Security.md §4)
	pingTimeout      = 20 * time.Second
)

// tokenFromRequest reads access_token from the query or the Authorization header.
func tokenFromRequest(r *http.Request) string {
	if t := r.URL.Query().Get("access_token"); t != "" {
		return t
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// handleRTC is the client signaling endpoint (Architecture §3.1, §5.1).
func (s *Server) handleRTC(w http.ResponseWriter, r *http.Request) { s.serveRTC(w, r, false) }

// serveRTC joins the client to a local room, or proxies the connection to the
// node that owns the room. internal is true for connections that another node
// already proxied here; those are never proxied again.
func (s *Server) serveRTC(w http.ResponseWriter, r *http.Request, internal bool) {
	_, claims, err := s.verifier.Verify(tokenFromRequest(r))
	if err != nil {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated, "invalid token")
		return
	}
	roomName := ""
	if claims.Grants != nil {
		roomName = claims.Grants.Room
	}
	if roomName == "" || !claims.CanJoinRoom(roomName) {
		writeError(w, http.StatusForbidden, codePermissionDenied, "room_join grant required")
		return
	}
	if claims.Identity == "" || len(claims.Identity) > 256 || len(claims.Name) > rtc.MaxNameLength {
		writeError(w, http.StatusBadRequest, codeInvalidArgument, "invalid identity or name")
		return
	}
	if !rtc.ValidRoomName(roomName) {
		writeError(w, http.StatusBadRequest, codeInvalidArgument, "invalid room name")
		return
	}
	if _, err := s.claimRoom(r.Context(), roomName); err != nil {
		if owner := asRemote(err); owner != nil && !internal {
			s.proxyRTC(w, r, owner)
			return
		}
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, err.Error())
		return
	}
	room, err := s.rooms.GetOrCreateRoom(roomName, s.cfg.Room.AutoCreate, claims.RoomConfig)
	if err != nil {
		s.cluster.release(roomName)
		status := http.StatusNotFound
		if errors.Is(err, rtc.ErrDraining) {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, codeNotFound, err.Error())
		return
	}

	// Token auth (not cookies) makes cross-origin connections safe.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxSignalMessage)
	log := s.logger.With("room", roomName)
	sink := newWSSink(conn, log)

	q := r.URL.Query()
	if q.Get("reconnect") == "1" && q.Get("sid") != "" {
		if p, ok := room.Resume(claims.Identity, q.Get("sid"), sink); ok {
			gen := p.SinkGeneration()
			s.readLoop(r.Context(), conn, room, p)
			room.OnSignalClosed(p, gen)
			return
		}
		// Participant is gone: fall through to a full join (new SID).
	}
	p, err := room.Join(rtc.ParticipantParams{
		Identity:      claims.Identity,
		Name:          claims.Name,
		Metadata:      claims.Metadata,
		Attributes:    claims.Attributes,
		Kind:          protocol.ParticipantKind(claims.GetKind()),
		Grants:        claimsGrants(claims),
		Sink:          sink,
		WebRTC:        s.webrtc,
		Config:        s.cfg,
		AutoSubscribe: q.Get("auto_subscribe") != "0",
		Logger:        log,
	})
	if err != nil {
		reason := protocol.ReasonJoinFailure
		_ = sink.Send(protocol.ServerLeave, &protocol.LeaveRequest{Reason: reason, Action: protocol.ActionDisconnect})
		sink.Close()
		log.Warn("join failed", "error", err)
		return
	}

	go s.refreshTokens(p, claims)
	gen := p.SinkGeneration()
	s.readLoop(r.Context(), conn, room, p)
	room.OnSignalClosed(p, gen)
}

// refreshTokens sends refresh_token ~10 minutes before the token expires, with the
// participant's current grants (Security.md §2.6).
func (s *Server) refreshTokens(p *rtc.Participant, claims *auth.ClaimGrants) {
	ttl := time.Until(claims.Expiry)
	if ttl <= 0 {
		return
	}
	// Refresh 10 minutes before expiry, or halfway through short-lived tokens.
	lead := min(10*time.Minute, ttl/2)
	exp := claims.Expiry
	for {
		wait := time.Until(exp) - lead
		if wait < time.Second {
			wait = time.Second
		}
		select {
		case <-p.Done():
			return
		case <-time.After(wait):
		}
		key, secret := s.signingKey()
		tok, err := auth.NewAccessToken(key, secret).
			SetIdentity(p.Identity()).SetName(claims.Name).SetKind(claims.GetKind()).
			SetGrants(p.Grants()).SetValidFor(ttl).ToJWT()
		if err != nil {
			return
		}
		p.SendMessage(protocol.ServerRefreshToken, &protocol.RefreshToken{Token: tok})
		exp = time.Now().Add(ttl)
	}
}

// signingKey returns a deterministic key/secret pair for server-minted tokens.
func (s *Server) signingKey() (string, string) {
	var best string
	for k := range s.cfg.Keys {
		if best == "" || k < best {
			best = k
		}
	}
	return best, s.cfg.Keys[best]
}

func claimsGrants(c *auth.ClaimGrants) *auth.Grants {
	if c.Grants == nil {
		return &auth.Grants{}
	}
	return c.Grants
}

func (s *Server) readLoop(ctx context.Context, conn *websocket.Conn, room *rtc.Room, p *rtc.Participant) {
	log := logger.FromContext(ctx)
	for {
		readCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			return
		}
		if p.IsClosed() {
			return
		}
		mt, payload, err := protocol.DecodeClientMessage(data)
		if err != nil {
			log.Debug("bad client message", "error", err)
			p.SendMessage(protocol.ServerRequestResponse, &protocol.RequestResponse{Reason: protocol.RequestInvalid, Message: "invalid message"})
			continue
		}
		telemetry.SignalMessage(string(mt), telemetry.In)
		p.HandleMessage(mt, payload)
	}
}
