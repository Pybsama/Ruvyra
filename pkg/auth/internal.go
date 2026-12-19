package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// InternalHeader carries node-to-node authentication on /internal/* requests
// (ADR-008, Security.md §1).
const InternalHeader = "X-Ruvyra-Internal"

// InternalWindow is how far an internal signature's timestamp may be from now.
const InternalWindow = 30 * time.Second

// ErrInternalAuth is returned for a missing, malformed, expired or forged
// internal signature.
var ErrInternalAuth = errors.New("invalid internal signature")

// SignInternal returns the InternalHeader value for a request:
// "<unix seconds>.<hex HMAC-SHA256(secret, ts|method|path)>". Binding the
// method and path stops a captured header being reused on another endpoint.
func SignInternal(secret, method, path string, now time.Time) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	return ts + "." + internalMAC(secret, ts, method, path)
}

// VerifyInternal checks an InternalHeader value against the cluster secret.
func VerifyInternal(secret, header, method, path string, now time.Time) error {
	ts, sig, ok := strings.Cut(header, ".")
	if !ok || secret == "" {
		return ErrInternalAuth
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrInternalAuth
	}
	if d := now.Sub(time.Unix(sec, 0)); d > InternalWindow || d < -InternalWindow {
		return ErrInternalAuth
	}
	if !hmac.Equal([]byte(sig), []byte(internalMAC(secret, ts, method, path))) {
		return ErrInternalAuth
	}
	return nil
}

func internalMAC(secret, ts, method, path string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("ruvyra-internal|" + ts + "|" + method + "|" + path))
	return hex.EncodeToString(m.Sum(nil))
}
