package auth

import (
	"testing"
	"time"
)

func TestInternalSignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := SignInternal("s3cret", "GET", "/internal/rtc", now)
	if err := VerifyInternal("s3cret", h, "GET", "/internal/rtc", now.Add(10*time.Second)); err != nil {
		t.Fatal("valid signature rejected:", err)
	}
	cases := map[string]func() error{
		"wrong secret": func() error { return VerifyInternal("other", h, "GET", "/internal/rtc", now) },
		"wrong path":   func() error { return VerifyInternal("s3cret", h, "GET", "/internal/api/RoomService/DeleteRoom", now) },
		"wrong method": func() error { return VerifyInternal("s3cret", h, "POST", "/internal/rtc", now) },
		"expired":      func() error { return VerifyInternal("s3cret", h, "GET", "/internal/rtc", now.Add(31*time.Second)) },
		"future":       func() error { return VerifyInternal("s3cret", h, "GET", "/internal/rtc", now.Add(-31*time.Second)) },
		"empty":        func() error { return VerifyInternal("s3cret", "", "GET", "/internal/rtc", now) },
		"garbage":      func() error { return VerifyInternal("s3cret", "abc.def", "GET", "/internal/rtc", now) },
		"no secret":    func() error { return VerifyInternal("", h, "GET", "/internal/rtc", now) },
	}
	for name, fn := range cases {
		if err := fn(); err != ErrInternalAuth {
			t.Errorf("%s: got %v, want ErrInternalAuth", name, err)
		}
	}
}
