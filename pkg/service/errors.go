package service

import (
	"encoding/json"
	"net/http"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// API error codes (Architecture §6).
const (
	codeNotFound           = protocol.APIErrNotFound
	codeInvalidArgument    = protocol.APIErrInvalidArgument
	codePermissionDenied   = protocol.APIErrPermissionDenied
	codeUnauthenticated    = protocol.APIErrUnauthenticated
	codeFailedPrecondition = protocol.APIErrFailedPrecondition
	codeInternal           = protocol.APIErrInternal
	codeUnavailable        = protocol.APIErrUnavailable
)

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(protocol.APIError{Code: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
