package logger

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	cases := map[string]string{"": "", "abc": "***", "abcdef": "***", "eyJhbGciOiJIUzI1NiJ9": "eyJhbG***"}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q)=%q want %q", in, got, want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"rtmp://a.rtmp.youtube.com/live2/abcd-efgh": "rtmp://a.rtmp.youtube.com/live2/{redacted}",
		"rtmps://host/app/key?x=1":                  "rtmps://host/app/{redacted}",
		"rtmp://host":                               "rtmp://host",
		"rtmp://host/":                              "rtmp://host/",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q)=%q want %q", in, got, want)
		}
	}
}

func TestLevelAndContext(t *testing.T) {
	var buf bytes.Buffer
	l := New(Options{Level: "warn", JSON: true, Output: &buf})
	l.Info("hidden")
	l.Warn("shown", "room", "demo")
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), `"room":"demo"`) {
		t.Fatalf("unexpected output: %s", buf.String())
	}
	ctx := WithLogger(context.Background(), l)
	if FromContext(ctx) != l {
		t.Fatal("logger not retrieved from context")
	}
	if FromContext(context.Background()) != slog.Default() {
		t.Fatal("expected default logger")
	}
}
