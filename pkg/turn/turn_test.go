package turn

import (
	"net"
	"testing"
	"time"

	pturn "github.com/pion/turn/v4"
)

func TestCredentialsAndAuth(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	user, pass := Credentials("s3cret", "PA_x", time.Hour, now)
	if user != "1003600:PA_x" {
		t.Fatalf("username %q", user)
	}
	h := authHandler("s3cret", func() time.Time { return now })
	key, ok := h(user, Realm, nil)
	if !ok || string(key) != string(pturn.GenerateAuthKey(user, Realm, pass)) {
		t.Fatal("valid credentials rejected")
	}
	expired := authHandler("s3cret", func() time.Time { return now.Add(2 * time.Hour) })
	if _, ok := expired(user, Realm, nil); ok {
		t.Fatal("expired credentials accepted")
	}
	if _, ok := h("garbage", Realm, nil); ok {
		t.Fatal("malformed username accepted")
	}
	// A forged password produces a different key, so the TURN handshake fails.
	if string(key) == string(pturn.GenerateAuthKey(user, Realm, "forged")) {
		t.Fatal("keys should differ")
	}
}

func TestPermissionHandler(t *testing.T) {
	ph := permissionHandler(map[string]bool{"10.0.0.5": true})
	cases := map[string]bool{
		"8.8.8.8":     true,
		"10.0.0.5":    true, // this node
		"10.0.0.6":    false,
		"192.168.1.1": false,
		"127.0.0.1":   false,
		"169.254.1.1": false,
		"::1":         false,
	}
	for ip, want := range cases {
		if got := ph(nil, net.ParseIP(ip)); got != want {
			t.Errorf("%s: got %v want %v", ip, got, want)
		}
	}
}
