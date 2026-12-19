package service

import (
	"embed"
	"io/fs"
	"net/http"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

//go:embed devui
var devUI embed.FS

// registerDevRoutes adds the development-only token endpoint and test page.
// They are never registered unless development mode is on (Security.md §2).
func (s *Server) registerDevRoutes() {
	sub, _ := fs.Sub(devUI, "devui")
	s.mux.Handle("GET /dev/", http.StripPrefix("/dev/", http.FileServerFS(sub)))
	s.mux.HandleFunc("GET /dev/token", s.handleDevToken)
}

func (s *Server) handleDevToken(w http.ResponseWriter, r *http.Request) {
	room := r.URL.Query().Get("room")
	identity := r.URL.Query().Get("identity")
	if !rtc.ValidRoomName(room) || identity == "" || len(identity) > 256 {
		writeError(w, http.StatusBadRequest, codeInvalidArgument, "room and identity required")
		return
	}
	key, secret := s.signingKey()
	g := &auth.Grants{RoomJoin: true, Room: room, CanUpdateOwnMetadata: true}
	tok, err := auth.NewAccessToken(key, secret).SetIdentity(identity).SetName(identity).SetGrants(g).SetValidFor(6 * time.Hour).ToJWT()
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternal, "token error")
		return
	}
	writeJSON(w, map[string]string{"token": tok})
}
