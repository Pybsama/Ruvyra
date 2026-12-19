package pipeline

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func TestParseJobAndCost(t *testing.T) {
	req, _ := json.Marshal(&protocol.TrackEgressRequest{RoomName: "r", TrackID: "TR_1"})
	p, err := ParseJob(&protocol.JobAssignment{URL: "ws://s", Token: "t", Job: &protocol.Job{ID: "AJ_1",
		Room: &protocol.Room{Name: "r"}, Egress: &protocol.EgressJob{EgressID: "EG_1", Type: protocol.EgressTrack, Request: req}}})
	if err != nil || p.Track.TrackID != "TR_1" || p.URL != "ws://s" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := ParseJob(&protocol.JobAssignment{Job: &protocol.Job{Egress: &protocol.EgressJob{Type: "bogus", Request: req}}}); err == nil {
		t.Fatal("unknown type accepted")
	}
	if Cost(protocol.EgressRoomComposite) != 3 || Cost(protocol.EgressParticipant) != 2 || Cost(protocol.EgressTrack) != 1 {
		t.Fatal("costs")
	}
}

func TestSDP(t *testing.T) {
	sdp := buildSDP([]*rtpInput{{codec: "audio/opus", pt: ptOpus, port: 20000}, {codec: "video/h264", pt: ptH264, port: 20002}})
	for _, want := range []string{"c=IN IP4 127.0.0.1", "m=audio 20000 RTP/AVP 111", "a=rtpmap:111 opus/48000/2",
		"m=video 20002 RTP/AVP 102", "a=fmtp:102 packetization-mode=1"} {
		if !strings.Contains(sdp, want) {
			t.Errorf("sdp lacks %q:\n%s", want, sdp)
		}
	}
	if p, err := allocPortPair(); err != nil || p%2 != 0 {
		t.Fatalf("port %d %v", p, err)
	}
}

func TestTeeSlaves(t *testing.T) {
	e := &encoder{
		files:    []*fileOut{{local: "/tmp/x/file0.mp4"}},
		segments: []*segmentUploader{{dir: "/tmp/x/hls0", playlist: "index.m3u8"}},
	}
	got := e.teeSlaves(2)
	want := "[f=mp4:movflags=+faststart]/tmp/x/file0.mp4|[f=hls:hls_time=2:hls_list_size=0:hls_playlist_type=event:hls_segment_filename=/tmp/x/hls0/seg_%05d.ts]/tmp/x/hls0/index.m3u8|[f=mpegts]pipe:1"
	if filepath.Separator == '/' && got != want {
		t.Fatalf("tee:\n got %s\nwant %s", got, want)
	}
}

func TestRedactorHidesKeyInErrors(t *testing.T) {
	r := redactor("rtmp://h/live/sekrit")
	if out := r("Error opening output rtmp://h/live/sekrit: Connection refused"); strings.Contains(out, "sekrit") {
		t.Fatal(out)
	}
}

func TestTemplateServer(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>template</html>"), 0o644)
	ts, err := NewTemplateServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	page, status, unregister := ts.register("EG_1", templateConfig{URL: "ws://srv", Token: "tok", Layout: "grid"})
	base := page[:strings.Index(page, "/?")]
	nonce := page[strings.Index(page, "nonce=")+6:]

	get := func(u string) (int, string) {
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := get(page); code != 200 || !strings.Contains(body, "template") {
		t.Fatalf("page: %d %s", code, body)
	}
	if code, _ := get(base + "/config?job=EG_1&nonce=wrong"); code != 404 {
		t.Fatalf("wrong nonce: %d", code)
	}
	code, body := get(base + "/config?job=EG_1&nonce=" + nonce)
	if code != 200 || !strings.Contains(body, `"token":"tok"`) {
		t.Fatalf("config: %d %s", code, body)
	}
	if code, _ := get(base + "/config?job=EG_1&nonce=" + nonce); code != 410 {
		t.Fatalf("config served twice: %d", code)
	}
	b, _ := json.Marshal(map[string]string{"job": "EG_1", "nonce": nonce, "state": "started"})
	res, err := http.Post(base+"/status", "application/json", bytes.NewReader(b))
	if err != nil || res.StatusCode != 204 {
		t.Fatalf("status: %v %v", res, err)
	}
	select {
	case st := <-status:
		if st.State != "started" {
			t.Fatalf("%+v", st)
		}
	case <-time.After(time.Second):
		t.Fatal("status not delivered")
	}
	unregister()
	if code, _ := get(base + "/config?job=EG_1&nonce=" + nonce); code != 404 {
		t.Fatalf("after unregister: %d", code)
	}
}

func TestRelayHubWithoutFFmpeg(t *testing.T) {
	changes := 0
	h := newRelayHub("/nonexistent/ffmpeg", slog.New(slog.NewTextHandler(io.Discard, nil)), func() { changes++ })
	h.Add("rtmp://h/live/key1")
	res := h.Results()
	if len(res) != 1 || res[0].Status != protocol.StreamOutputFailed || res[0].URL != "rtmp://h/live/{redacted}" || strings.Contains(res[0].Error, "key1") {
		t.Fatalf("%+v", res)
	}
	if _, err := h.Write([]byte("ts data")); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if changes != 1 {
		t.Fatalf("changes %d", changes)
	}
}
