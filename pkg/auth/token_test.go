package auth

import (
	"errors"
	"testing"
	"time"
)

const (
	testKey    = "APItest"
	testSecret = "0123456789abcdef0123456789abcdef"
)

func verifier() *Verifier {
	return NewVerifier(MapKeyProvider{testKey: testSecret}, 24*time.Hour, 30*time.Second)
}

func TestRoundTrip(t *testing.T) {
	g := &Grants{RoomJoin: true, Room: "demo"}
	g.SetCanPublish(false)
	tok, err := NewAccessToken(testKey, testSecret).
		SetIdentity("alice").SetName("Alice").SetMetadata("m").SetKind(KindAgent).
		SetAttributes(map[string]string{"role": "host"}).
		SetRoomConfig(&RoomConfiguration{Agents: []RoomAgentDispatch{{AgentName: "va"}}}).
		SetGrants(g).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	key, c, err := verifier().Verify("Bearer " + tok)
	if err != nil {
		t.Fatal(err)
	}
	if key != testKey || c.Identity != "alice" || c.Name != "Alice" || c.GetKind() != KindAgent || c.Attributes["role"] != "host" {
		t.Fatalf("claims mismatch: %+v", c)
	}
	if !c.CanJoinRoom("demo") || c.CanJoinRoom("other") || c.CanAdminRoom("demo") {
		t.Fatal("room checks wrong")
	}
	if c.Grants.GetCanPublish() || !c.Grants.GetCanSubscribe() || !c.Grants.GetCanPublishData() {
		t.Fatal("publish defaults wrong")
	}
	if c.RoomConfig == nil || c.RoomConfig.Agents[0].AgentName != "va" {
		t.Fatal("room config lost")
	}
}

func TestRejections(t *testing.T) {
	v := verifier()
	past := func() time.Time { return time.Now().Add(-2 * time.Hour) }

	expired := NewAccessToken(testKey, testSecret).SetIdentity("a").SetValidFor(time.Hour)
	expired.now = past
	expiredJWT, _ := expired.ToJWT()

	wrongSecret, _ := NewAccessToken(testKey, "ffffffffffffffffffffffffffffffff").SetIdentity("a").ToJWT()
	unknownKey, _ := NewAccessToken("APIother", testSecret).SetIdentity("a").ToJWT()
	tooLong, _ := NewAccessToken(testKey, testSecret).SetIdentity("a").SetValidFor(48 * time.Hour).ToJWT()

	cases := map[string]struct {
		tok  string
		want error
	}{
		"empty":        {"", ErrUnauthenticated},
		"garbage":      {"not.a.jwt", ErrUnauthenticated},
		"expired":      {expiredJWT, ErrUnauthenticated},
		"wrong secret": {wrongSecret, ErrUnauthenticated},
		"unknown key":  {unknownKey, ErrUnknownKey},
		"ttl too long": {tooLong, ErrTTLTooLong},
	}
	for name, tc := range cases {
		if _, _, err := v.Verify(tc.tok); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v want %v", name, err, tc.want)
		}
	}
}

func TestIdentityRequiredForJoin(t *testing.T) {
	if _, err := NewAccessToken(testKey, testSecret).SetGrants(&Grants{RoomJoin: true, Room: "x"}).ToJWT(); err == nil {
		t.Fatal("expected error")
	}
}

func TestPublishSources(t *testing.T) {
	g := &Grants{CanPublishSources: []string{SourceMicrophone}}
	if !g.CanPublishSource(SourceMicrophone) || g.CanPublishSource(SourceCamera) {
		t.Fatal("source restriction wrong")
	}
	g.SetCanPublish(false)
	if g.CanPublishSource(SourceMicrophone) {
		t.Fatal("can_publish=false must block all sources")
	}
	c := g.Clone()
	c.CanPublishSources[0] = "x"
	*c.CanPublish = true
	if g.CanPublishSources[0] != SourceMicrophone || *g.CanPublish {
		t.Fatal("clone not deep")
	}
}

func TestWebhookSignature(t *testing.T) {
	body := []byte(`{"event":"room_started"}`)
	h, err := SignWebhook(testKey, testSecret, body)
	if err != nil {
		t.Fatal(err)
	}
	v := verifier()
	if k, err := v.VerifyWebhook(h, body); err != nil || k != testKey {
		t.Fatalf("verify failed: %v", err)
	}
	if _, err := v.VerifyWebhook(h, []byte(`{"event":"tampered"}`)); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected hash mismatch, got %v", err)
	}
}

// FuzzVerify feeds arbitrary Authorization values to the verifier every
// endpoint uses. It must never panic, and anything it accepts must depend on
// the secret: the same token is rejected under a different secret.
func FuzzVerify(f *testing.F) {
	good, _ := NewAccessToken(testKey, testSecret).SetIdentity("alice").
		SetGrants(&Grants{RoomJoin: true, Room: "demo"}).ToJWT()
	f.Add("Bearer " + good)
	f.Add(good + "x")
	f.Add("eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJpc3MiOiJBUEl0ZXN0IiwiZXhwIjo5OTk5OTk5OTk5fQ.")
	f.Add("a.b.c")
	other := NewVerifier(MapKeyProvider{testKey: "fedcba9876543210fedcba9876543210"}, 24*time.Hour, 30*time.Second)
	f.Fuzz(func(t *testing.T, raw string) {
		key, c, err := verifier().Verify(raw)
		if err != nil {
			if c != nil || key != "" {
				t.Fatal("claims returned with an error")
			}
			return
		}
		if key != testKey || c == nil {
			t.Fatalf("accepted with key %q claims %v", key, c)
		}
		if _, _, err := other.Verify(raw); err == nil {
			t.Fatal("token accepted under a different secret")
		}
	})
}

// FuzzVerifyInternal: the cluster header must never panic or verify without
// the secret.
func FuzzVerifyInternal(f *testing.F) {
	now := time.Unix(1_800_000_000, 0)
	f.Add(SignInternal(testSecret, "POST", "/internal/x", now), "POST", "/internal/x")
	f.Add("1800000000.zz", "GET", "/")
	f.Fuzz(func(t *testing.T, header, method, path string) {
		if VerifyInternal(testSecret, header, method, path, now) == nil &&
			VerifyInternal("another-secret-another-secret-xx", header, method, path, now) == nil {
			t.Fatal("header verified under two secrets")
		}
	})
}
