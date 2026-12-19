package test

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/loadtest"
)

// Opt-in scale run: server and load generator in one process on loopback,
// which takes Docker Desktop's port forwarding out of the measurement.
//
//	scripts/dgo.sh test -run TestLoadScale -timeout 10m -cpuprofile /src/cpu.pb.gz ./test/ \
//	  -args -scale-publishers=50 -scale-video=false
var (
	scalePublishers  = flag.Int("scale-publishers", 0, "TestLoadScale: publishers in one room (0 skips)")
	scaleSubscribers = flag.Int("scale-subscribers", 0, "TestLoadScale: receive-only participants")
	scaleVideo       = flag.Bool("scale-video", false, "TestLoadScale: publishers send video")
	scaleBitrate     = flag.Int("scale-video-bitrate", 300, "TestLoadScale: kbps per video track")
	scaleDuration    = flag.Duration("scale-duration", 30*time.Second, "TestLoadScale: hold time")
	scaleMux         = flag.Bool("scale-udp-mux", false, "TestLoadScale: one UDP socket for all media (rtc.udp_port), as in production")
)

func TestLoadScale(t *testing.T) {
	if *scalePublishers == 0 {
		t.Skip("set -scale-publishers")
	}
	url := ""
	if *scaleMux {
		url = newTestServerWithConfig(t, fmt.Sprintf("rtc: {udp_port: %d, tcp_port: 0, stun_servers: []}\n", freeUDPPort(t)))
	} else {
		url, _ = newTestServer(t)
	}
	cfg := loadtest.Config{
		URL: url, APIKey: config.DevAPIKey, APISecret: config.DevAPISecret,
		Rooms: 1, Publishers: *scalePublishers, Subscribers: *scaleSubscribers,
		Audio: true, Video: *scaleVideo, VideoBitrate: *scaleBitrate,
		Duration: *scaleDuration, Ramp: 20 * time.Millisecond, Logger: testLogger(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), *scaleDuration+5*time.Minute)
	defer cancel()
	res, err := loadtest.Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res.Print(&out)
	t.Log(out.String())
	// Bandwidth estimates seen by the server's stream allocators.
	if mr, err := http.Get(url + "/metrics"); err == nil {
		body, _ := io.ReadAll(mr.Body)
		mr.Body.Close()
		for _, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(line, "ruvyra_bwe_") {
				t.Log(line)
			}
		}
	}
	if !res.OK() {
		t.Fatal("load test not OK")
	}
}
