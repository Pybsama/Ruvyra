package ruvyra

import (
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
)

// NewAccessToken starts building a token signed with the API key and secret.
// Chain setters, then call ToJWT:
//
//	tok, err := ruvyra.NewAccessToken(key, secret).
//		SetIdentity("alice").SetName("Alice").
//		SetGrants(&ruvyra.Grants{RoomJoin: true, Room: "standup"}).
//		SetValidFor(time.Hour).ToJWT()
func NewAccessToken(apiKey, apiSecret string) *AccessToken {
	return auth.NewAccessToken(apiKey, apiSecret)
}

// JoinToken returns a token that lets identity join room with the default
// permissions (publish, subscribe, data), valid for ttl (max 24 h).
func JoinToken(apiKey, apiSecret, room, identity string, ttl time.Duration) (string, error) {
	return NewAccessToken(apiKey, apiSecret).
		SetIdentity(identity).
		SetGrants(&Grants{RoomJoin: true, Room: room}).
		SetValidFor(ttl).
		ToJWT()
}

// TokenVerifier checks tokens issued with your keys (e.g. in your own
// services that accept Ruvyra tokens).
type TokenVerifier struct{ v *auth.Verifier }

// NewTokenVerifier verifies tokens signed by any of keys (API key → secret).
func NewTokenVerifier(keys map[string]string) *TokenVerifier {
	return &TokenVerifier{v: auth.NewVerifier(auth.MapKeyProvider(keys), 24*time.Hour, 30*time.Second)}
}

// Verify validates a token (with or without a "Bearer " prefix) and returns
// the API key that signed it and its claims.
func (t *TokenVerifier) Verify(token string) (apiKey string, claims *auth.ClaimGrants, err error) {
	return t.v.Verify(token)
}
