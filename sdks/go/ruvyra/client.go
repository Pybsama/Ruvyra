// Package ruvyra is the Go server SDK for Ruvyra: access tokens, the server
// API clients (RoomService, EgressService, AgentDispatchService) and a webhook
// receiver. Use it from your backend; never ship the API secret to clients.
//
//	rooms := ruvyra.NewRoomServiceClient("https://ruvyra.example.com", apiKey, apiSecret)
//	room, err := rooms.CreateRoom(ctx, &ruvyra.CreateRoomRequest{Name: "standup"})
//
// To join a room from Go (publish/subscribe media), use sdks/go/client.
package ruvyra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// apiTokenTTL is the lifetime of the token minted for each API call.
const apiTokenTTL = 10 * time.Minute

// maxResponse caps API response bodies.
const maxResponse = 16 << 20

// Option configures an API client.
type Option func(*apiClient)

// WithHTTPClient sets the HTTP client (timeouts, transport, proxies).
// The default has a 30 s timeout.
func WithHTTPClient(c *http.Client) Option { return func(a *apiClient) { a.http = c } }

// Error is a failed API call: the HTTP status plus the server's error body.
type Error struct {
	Status  int    // HTTP status code
	Code    string // protocol.APIErr* code, e.g. "not_found"
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("ruvyra: %s (%d): %s", e.Code, e.Status, e.Message)
}

// IsNotFound reports whether err is an API not_found error.
func IsNotFound(err error) bool { return hasCode(err, protocol.APIErrNotFound) }

// IsUnavailable reports whether err is an API unavailable error (draining
// node, no capacity); the call can be retried.
func IsUnavailable(err error) bool { return hasCode(err, protocol.APIErrUnavailable) }

func hasCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// apiClient signs and sends /api calls.
type apiClient struct {
	base   string // http(s)://host[:port]
	key    string
	secret string
	http   *http.Client
}

func newAPIClient(serverURL, apiKey, apiSecret string, opts []Option) apiClient {
	a := apiClient{base: httpBase(serverURL), key: apiKey, secret: apiSecret, http: &http.Client{Timeout: 30 * time.Second}}
	for _, o := range opts {
		o(&a)
	}
	return a
}

// httpBase accepts http(s):// or ws(s):// server URLs (the same URL clients
// connect to) and returns the HTTP base without a trailing slash.
func httpBase(s string) string {
	s = strings.TrimRight(s, "/")
	if u, err := url.Parse(s); err == nil {
		switch u.Scheme {
		case "ws":
			u.Scheme = "http"
		case "wss":
			u.Scheme = "https"
		}
		return u.String()
	}
	return s
}

// call POSTs req to /api/<method> with a token carrying grants, and decodes
// the response into resp (may be nil).
func (a *apiClient) call(ctx context.Context, method string, grants *auth.Grants, req, resp any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	tok, err := auth.NewAccessToken(a.key, a.secret).SetGrants(grants).SetValidFor(apiTokenTTL).ToJWT()
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/api/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+tok)
	res, err := a.http.Do(hr)
	if err != nil {
		return fmt.Errorf("ruvyra: %s: %w", method, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("ruvyra: %s: read response: %w", method, err)
	}
	if res.StatusCode != http.StatusOK {
		var e protocol.APIError
		if json.Unmarshal(data, &e) != nil || e.Code == "" {
			e = protocol.APIError{Code: protocol.APIErrInternal, Message: strings.TrimSpace(string(data))}
		}
		return &Error{Status: res.StatusCode, Code: e.Code, Message: e.Message}
	}
	if resp == nil {
		return nil
	}
	if err := json.Unmarshal(data, resp); err != nil {
		return fmt.Errorf("ruvyra: %s: decode response: %w", method, err)
	}
	return nil
}
