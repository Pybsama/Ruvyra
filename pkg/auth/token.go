package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// DefaultTTL is used when a builder doesn't set a validity.
const DefaultTTL = 6 * time.Hour

// Errors returned by the verifier.
var (
	ErrUnauthenticated = errors.New("auth: unauthenticated")
	ErrUnknownKey      = errors.New("auth: unknown api key")
	ErrTTLTooLong      = errors.New("auth: token ttl exceeds maximum")
	ErrHashMismatch    = errors.New("auth: body hash mismatch")
)

// tokenClaims is the JWT wire format.
type tokenClaims struct {
	jwt.RegisteredClaims
	ClaimGrants
}

// AccessToken builds signed tokens.
type AccessToken struct {
	apiKey, secret string
	identity       string
	ttl            time.Duration
	claims         ClaimGrants
	now            func() time.Time
}

// NewAccessToken starts a token signed by apiKey/secret.
func NewAccessToken(apiKey, secret string) *AccessToken {
	return &AccessToken{apiKey: apiKey, secret: secret, ttl: DefaultTTL, now: time.Now}
}

func (t *AccessToken) SetIdentity(id string) *AccessToken       { t.identity = id; return t }
func (t *AccessToken) SetName(n string) *AccessToken            { t.claims.Name = n; return t }
func (t *AccessToken) SetMetadata(m string) *AccessToken        { t.claims.Metadata = m; return t }
func (t *AccessToken) SetKind(k string) *AccessToken            { t.claims.Kind = k; return t }
func (t *AccessToken) SetValidFor(d time.Duration) *AccessToken { t.ttl = d; return t }
func (t *AccessToken) SetGrants(g *Grants) *AccessToken         { t.claims.Grants = g; return t }
func (t *AccessToken) SetSha256(h string) *AccessToken          { t.claims.Sha256 = h; return t }
func (t *AccessToken) SetRoomConfig(rc *RoomConfiguration) *AccessToken {
	t.claims.RoomConfig = rc
	return t
}
func (t *AccessToken) SetAttributes(a map[string]string) *AccessToken {
	t.claims.Attributes = a
	return t
}

// ToJWT signs the token.
func (t *AccessToken) ToJWT() (string, error) {
	if t.apiKey == "" || t.secret == "" {
		return "", errors.New("auth: api key and secret required")
	}
	g := t.claims.Grants
	if g != nil && g.RoomJoin && t.identity == "" {
		return "", errors.New("auth: identity required for room_join")
	}
	now := t.now()
	c := tokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    t.apiKey,
			Subject:   t.identity,
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(t.ttl)),
			ID:        t.identity,
		},
		ClaimGrants: t.claims,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(t.secret))
}

// KeyProvider resolves API secrets.
type KeyProvider interface {
	GetSecret(apiKey string) string
}

// MapKeyProvider is a static key → secret map.
type MapKeyProvider map[string]string

// GetSecret implements KeyProvider.
func (m MapKeyProvider) GetSecret(k string) string { return m[k] }

// Verifier validates tokens.
type Verifier struct {
	Keys      KeyProvider
	MaxTTL    time.Duration // 0 = unlimited
	ClockSkew time.Duration
	Now       func() time.Time
}

// NewVerifier returns a verifier with the given limits.
func NewVerifier(keys KeyProvider, maxTTL, skew time.Duration) *Verifier {
	return &Verifier{Keys: keys, MaxTTL: maxTTL, ClockSkew: skew, Now: time.Now}
}

// Verify parses and validates raw, returning the API key that signed it and its claims.
func (v *Verifier) Verify(raw string) (apiKey string, claims *ClaimGrants, err error) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "Bearer "))
	if raw == "" {
		return "", nil, ErrUnauthenticated
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithLeeway(v.ClockSkew),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(now),
	)
	var tc tokenClaims
	_, err = parser.ParseWithClaims(raw, &tc, func(tok *jwt.Token) (any, error) {
		iss, _ := tok.Claims.GetIssuer()
		if iss == "" {
			return nil, ErrUnknownKey
		}
		secret := v.Keys.GetSecret(iss)
		if secret == "" {
			return nil, ErrUnknownKey
		}
		return []byte(secret), nil
	})
	if err != nil {
		if errors.Is(err, ErrUnknownKey) {
			return "", nil, ErrUnknownKey
		}
		return "", nil, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	if v.MaxTTL > 0 && tc.ExpiresAt.Sub(now()) > v.MaxTTL+v.ClockSkew {
		return "", nil, ErrTTLTooLong
	}
	out := tc.ClaimGrants
	out.Identity = tc.Subject
	out.Expiry = tc.ExpiresAt.Time
	return tc.Issuer, &out, nil
}

// BodyHash returns base64(SHA-256(body)) as used in webhook tokens.
func BodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// SignWebhook returns the Authorization header value for a webhook body.
func SignWebhook(apiKey, secret string, body []byte) (string, error) {
	return NewAccessToken(apiKey, secret).SetValidFor(5 * time.Minute).SetSha256(BodyHash(body)).ToJWT()
}

// VerifyWebhook validates a webhook's Authorization header against body.
func (v *Verifier) VerifyWebhook(authHeader string, body []byte) (apiKey string, err error) {
	key, claims, err := v.Verify(authHeader)
	if err != nil {
		return "", err
	}
	want := BodyHash(body)
	if !hmac.Equal([]byte(claims.Sha256), []byte(want)) {
		return "", ErrHashMismatch
	}
	return key, nil
}
