package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/routing"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

// maxAPIBody caps request bodies (Security.md §4).
const maxAPIBody = 1 << 20

// apiError is an error with an HTTP status and API code (Architecture §6).
type apiError struct {
	status int
	code   string
	msg    string
}

func (e *apiError) Error() string { return e.code + ": " + e.msg }

func errInvalid(format string, a ...any) error {
	return &apiError{http.StatusBadRequest, codeInvalidArgument, fmt.Sprintf(format, a...)}
}

func errNotFound(format string, a ...any) error {
	return &apiError{http.StatusNotFound, codeNotFound, fmt.Sprintf(format, a...)}
}

func errDenied(format string, a ...any) error {
	return &apiError{http.StatusForbidden, codePermissionDenied, fmt.Sprintf(format, a...)}
}

// apiMethod handles one decoded API call.
type apiMethod func(ctx context.Context, claims *auth.ClaimGrants, body []byte) (any, error)

// method adapts a typed handler: the body is decoded into Req.
func method[Req any](fn func(ctx context.Context, c *auth.ClaimGrants, req *Req) (any, error)) apiMethod {
	return func(ctx context.Context, c *auth.ClaimGrants, body []byte) (any, error) {
		req := new(Req)
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, req); err != nil {
				return nil, errInvalid("bad request body: %v", err)
			}
		}
		return fn(ctx, c, req)
	}
}

// registerAPI mounts POST /api/<service>/<name>, and the same method under
// /internal/api/ for calls forwarded by other nodes.
func (s *Server) registerAPI(service, name string, m apiMethod) {
	full := service + "/" + name
	s.mux.HandleFunc("POST /api/"+full, func(w http.ResponseWriter, r *http.Request) {
		s.serveAPI(w, r, full, m, false)
	})
	s.mux.HandleFunc("POST "+internalAPIPath+full, func(w http.ResponseWriter, r *http.Request) {
		if s.verifyInternal(w, r) {
			s.serveAPI(w, r, full, m, true)
		}
	})
}

// serveAPI authenticates and runs one API call. A handler that finds the room
// on another node returns remoteRoomError; the call is then forwarded to that
// node, unless it was itself forwarded (internal).
func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, name string, m apiMethod, internal bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAPIBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, codeInvalidArgument, "request body too large")
		return
	}
	_, claims, err := s.verifier.Verify(r.Header.Get("Authorization"))
	if err != nil {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated, "invalid or missing token")
		return
	}
	// A token bound to a body hash (webhook-style) must match this body.
	if claims.Sha256 != "" && claims.Sha256 != auth.BodyHash(body) {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated, "body hash mismatch")
		return
	}
	resp, err := m(r.Context(), claims, body)
	if owner := asRemote(err); owner != nil && !internal {
		s.forwardAPI(w, r, name, body, owner)
		return
	}
	if err != nil {
		s.writeAPIError(w, name, err)
		return
	}
	if resp == nil {
		resp = protocol.Empty{}
	}
	writeJSON(w, resp)
}

func (s *Server) writeAPIError(w http.ResponseWriter, name string, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		writeError(w, ae.status, ae.code, ae.msg)
	case errors.Is(err, rtc.ErrRoomNotFound), errors.Is(err, rtc.ErrTrackNotFound):
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
	case errors.Is(err, rtc.ErrInvalidRoomName), errors.Is(err, rtc.ErrLimitExceeded):
		writeError(w, http.StatusBadRequest, codeInvalidArgument, err.Error())
	case errors.Is(err, rtc.ErrPermissionDenied):
		writeError(w, http.StatusForbidden, codePermissionDenied, err.Error())
	case errors.Is(err, rtc.ErrDraining), errors.Is(err, routing.ErrNoAvailableNodes), asRemote(err) != nil:
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, err.Error())
	default:
		s.logger.Error("api call failed", "method", name, "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "internal error")
	}
}

// requireAdmin checks room_admin for room (Security.md §2.2).
func requireAdmin(c *auth.ClaimGrants, room string) error {
	if room == "" {
		return errInvalid("room is required")
	}
	if !c.CanAdminRoom(room) {
		return errDenied("room_admin grant for %q required", room)
	}
	return nil
}
