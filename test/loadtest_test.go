package test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/loadtest"
)

// TestLoadTestSmall runs the load tester against an in-process server: 3
// concurrent calls of 3 publishers + 1 subscriber each, audio and video.
func TestLoadTestSmall(t *testing.T) {
	url, _ := newTestServer(t)
	var progress bytes.Buffer
	cfg := loadtest.Config{
		URL: url, APIKey: config.DevAPIKey, APISecret: config.DevAPISecret,
		Rooms: 3, Publishers: 3, Subscribers: 1, Audio: true, Video: true, VideoBitrate: 300,
		Duration: 3 * time.Second, Ramp: 10 * time.Millisecond, Progress: &progress, Logger: testLogger(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := loadtest.Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res.Print(&out)
	t.Log(out.String())
	// 3 rooms x (3 pubs x 2 others x 2 tracks + 1 sub x 3 pubs x 2 tracks) = 54
	if res.Expected != 54 {
		t.Fatalf("expected subscriptions = %d, want 54", res.Expected)
	}
	if res.Connected != 12 || res.Failed != 0 {
		t.Fatalf("connected %d, failed %d: %v", res.Connected, res.Failed, res.Errors)
	}
	// Every track is delivered, or paused by congestion control (in-process
	// under -race the CPU-starved loopback path sometimes makes GCC pause a
	// video before its first packet; the report counts that as degraded, not
	// lost).
	if res.TracksWithData+res.PausedNoData < res.Expected {
		t.Fatalf("%d/%d tracks received media (%d paused before start)", res.TracksWithData, res.Expected, res.PausedNoData)
	}
	if !res.OK() {
		t.Fatal("load test not OK")
	}
	// Stamped packets came back through the server with a sane send time.
	if l := res.MediaLatency; l.P50 <= 0 || l.Max > 10*time.Second {
		t.Fatalf("media latency %v", l.Fine())
	}
}
