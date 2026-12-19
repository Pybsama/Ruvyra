package ruvyra

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
)

// maxWebhookBody caps webhook bodies.
const maxWebhookBody = 1 << 20

// ErrInvalidWebhook is returned for a webhook whose signature, body hash or
// token does not verify.
var ErrInvalidWebhook = errors.New("ruvyra: invalid webhook signature")

// WebhookReceiver verifies and decodes webhook requests (Architecture §11):
// the Authorization header is a JWT signed with your API secret whose sha256
// claim is the hash of the body.
//
// Events can be delivered more than once (retries); use WebhookEvent.ID to
// drop duplicates.
type WebhookReceiver struct{ v *auth.Verifier }

// NewWebhookReceiver accepts webhooks signed by any of keys (API key → secret).
func NewWebhookReceiver(keys map[string]string) *WebhookReceiver {
	return &WebhookReceiver{v: auth.NewVerifier(auth.MapKeyProvider(keys), 24*time.Hour, 30*time.Second)}
}

// Receive reads, verifies and decodes a webhook request.
func (w *WebhookReceiver) Receive(r *http.Request) (*WebhookEvent, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		return nil, fmt.Errorf("ruvyra: read webhook: %w", err)
	}
	if len(body) > maxWebhookBody {
		return nil, errors.New("ruvyra: webhook body too large")
	}
	return w.Decode(r.Header.Get("Authorization"), body)
}

// Decode verifies a webhook from its Authorization header and raw body.
func (w *WebhookReceiver) Decode(authHeader string, body []byte) (*WebhookEvent, error) {
	if _, err := w.v.VerifyWebhook(authHeader, body); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWebhook, err)
	}
	ev := new(WebhookEvent)
	if err := json.Unmarshal(body, ev); err != nil {
		return nil, fmt.Errorf("ruvyra: decode webhook: %w", err)
	}
	return ev, nil
}

// Handler returns an http.Handler that calls fn for each valid webhook and
// answers 200. Invalid signatures get 401 and bad bodies 400; Ruvyra does
// not retry those.
func (w *WebhookReceiver) Handler(fn func(*WebhookEvent)) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ev, err := w.Receive(r)
		switch {
		case errors.Is(err, ErrInvalidWebhook):
			http.Error(rw, "invalid signature", http.StatusUnauthorized)
			return
		case err != nil:
			http.Error(rw, "bad webhook", http.StatusBadRequest)
			return
		}
		fn(ev)
		rw.WriteHeader(http.StatusOK)
	})
}
