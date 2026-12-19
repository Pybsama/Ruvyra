// Package loadtest simulates many concurrent calls against a Ruvyra server:
// every room gets publishers (send synthetic audio/video and receive everyone
// else) and optional receive-only subscribers. It reports join latency, track
// delivery, media latency, received bitrate and packet loss. Used by `ruvyra load-test`.
package loadtest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// Config describes the simulated load.
type Config struct {
	URL       string // server, e.g. http://localhost:7880
	APIKey    string
	APISecret string

	Rooms       int // concurrent calls
	Publishers  int // per room: send media and receive the others
	Subscribers int // per room: receive only

	Audio        bool
	Video        bool
	VideoBitrate int // kbps per video track

	Duration   time.Duration // how long to hold the load after everyone joined
	Ramp       time.Duration // delay between joins
	RoomPrefix string

	Progress io.Writer    // periodic progress lines; nil disables
	Logger   *slog.Logger // client SDK logs; nil discards
}

func (c *Config) defaults() error {
	if c.Rooms < 1 || c.Publishers < 0 || c.Subscribers < 0 || c.Publishers+c.Subscribers < 1 {
		return errors.New("loadtest: need rooms >= 1 and at least one participant per room")
	}
	if c.VideoBitrate <= 0 {
		c.VideoBitrate = 500
	}
	if c.RoomPrefix == "" {
		c.RoomPrefix = "load"
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return nil
}

func (c *Config) tracksPerPublisher() int {
	n := 0
	if c.Audio {
		n++
	}
	if c.Video {
		n++
	}
	return n
}

// ExpectedSubscriptions is the number of track subscriptions a fully
// working server delivers for this config.
func (c *Config) ExpectedSubscriptions() int {
	k := c.tracksPerPublisher()
	perRoom := c.Publishers*(c.Publishers-1)*k + c.Subscribers*c.Publishers*k
	return c.Rooms * perRoom
}

// Dist summarizes durations.
type Dist struct{ P50, P95, Max time.Duration }

func dist(ds []time.Duration) Dist {
	if len(ds) == 0 {
		return Dist{}
	}
	slices.Sort(ds)
	at := func(q float64) time.Duration { return ds[int(math.Ceil(q*float64(len(ds))))-1] }
	return Dist{P50: at(0.50), P95: at(0.95), Max: ds[len(ds)-1]}
}

// Fine prints with 0.1 ms resolution (media latency is often below 1 ms on a LAN).
func (d Dist) Fine() string {
	r := func(x time.Duration) time.Duration { return x.Round(100 * time.Microsecond) }
	return fmt.Sprintf("p50 %v  p95 %v  max %v", r(d.P50), r(d.P95), r(d.Max))
}

func (d Dist) String() string {
	r := func(x time.Duration) time.Duration { return x.Round(time.Millisecond) }
	return fmt.Sprintf("p50 %v  p95 %v  max %v", r(d.P50), r(d.P95), r(d.Max))
}

// Result is the outcome of a run.
type Result struct {
	Config         Config
	Participants   int
	Connected      int
	Failed         int
	Errors         map[string]int
	JoinLatency    Dist
	FirstMedia     Dist // from join start to first RTP packet of each subscribed track
	MediaLatency   Dist // send → receive of sampled packets, through the server
	Expected       int  // track subscriptions
	Subscribed     int
	TracksWithData int
	Packets        int64
	Bytes          int64
	PacketLoss     float64  // 0..1, from RTP sequence gaps
	Short          []string // "room/identity got n/m tracks" for participants missing tracks
	Paused         int      // tracks the server reports paused (congestion control) at the end
	PausedNoData   int      // of those, paused before their first packet
	HoldTime       time.Duration
	RxMbps         float64 // average received bitrate across all clients during the hold
}

// MaxMediaLatency is the p95 send → receive delay above which media is
// considered queued rather than delivered. Loss stays near 0 when packets
// wait in a buffer (sequence numbers have no gaps), so loss alone would
// report a backlog of tens of seconds as a clean pass.
const MaxMediaLatency = time.Second

// OK reports whether every participant connected, every track flowed with
// less than 5% loss, and media was not queuing.
func (r *Result) OK() bool {
	return r.Failed == 0 && len(r.Short) == 0 && r.PacketLoss < 0.05 && r.MediaLatency.P95 < MaxMediaLatency
}

// Print writes a human-readable summary.
func (r *Result) Print(w io.Writer) {
	c := r.Config
	fmt.Fprintf(w, "\n== Ruvyra load test: %d calls x (%d publishers + %d subscribers), audio=%v video=%v (%d kbps)\n",
		c.Rooms, c.Publishers, c.Subscribers, c.Audio, c.Video, c.VideoBitrate)
	fmt.Fprintf(w, "participants   %d connected / %d total (%d failed)\n", r.Connected, r.Participants, r.Failed)
	for e, n := range r.Errors {
		fmt.Fprintf(w, "  error x%d: %s\n", n, e)
	}
	fmt.Fprintf(w, "join latency   %v\n", r.JoinLatency)
	fmt.Fprintf(w, "tracks         %d/%d subscribed, %d receiving media\n", r.Subscribed, r.Expected, r.TracksWithData)
	for i, s := range r.Short {
		if i == 10 {
			fmt.Fprintf(w, "  ... and %d more participants missing tracks\n", len(r.Short)-10)
			break
		}
		fmt.Fprintf(w, "  missing: %s\n", s)
	}
	if r.Paused > 0 {
		fmt.Fprintf(w, "paused video   %d track(s) paused by congestion control at the end (%d never started)\n", r.Paused, r.PausedNoData)
		fmt.Fprintf(w, "               = the bandwidth estimate is below demand: quality degrades, calls continue\n")
	}
	fmt.Fprintf(w, "first media    %v\n", r.FirstMedia)
	fmt.Fprintf(w, "media latency  %s\n", r.MediaLatency.Fine())
	if r.MediaLatency.P95 >= MaxMediaLatency {
		fmt.Fprintf(w, "               = media is queuing: the server or the load generator can't keep up. Compare\n")
		fmt.Fprintf(w, "                 ruvyra_packets_total{direction=\"in\"} on /metrics with what publishers send\n")
		fmt.Fprintf(w, "                 (~50 packets/s per audio track); see README \"Load testing\".\n")
	}
	fmt.Fprintf(w, "received       %d packets, %.1f MB, %.1f Mbps avg over %v\n",
		r.Packets, float64(r.Bytes)/1e6, r.RxMbps, r.HoldTime.Round(time.Second))
	fmt.Fprintf(w, "packet loss    %.2f%%\n", r.PacketLoss*100)
	verdict := "PASS"
	switch {
	case !r.OK():
		verdict = "FAIL (failed joins, tracks neither delivered nor paused, loss >= 5%, or media latency p95 >= 1s)"
	case r.Paused > 0:
		verdict = "PASS with degraded video (see paused video)"
	}
	fmt.Fprintf(w, "result         %s\n", verdict)
}

// Media latency: publishers stamp the tail of each packet with a marker and
// the send time; the server forwards payloads unchanged (it only rewrites RTP
// headers and the start of VP8 descriptors), and the generator is a single
// process with a single clock. A stamp never touches the first 12 bytes (VP8
// descriptor and keyframe header); smaller packets are not stamped.
var stampMagic = [4]byte{'A', 'W', 'L', 'T'}

const (
	stampLen        = 12
	stampMinPayload = 12 + stampLen
	latencyEvery    = 10   // sample every Nth stamped packet per track
	latencyPerTrack = 3000 // samples kept per track
)

func stamp(p []byte) {
	if len(p) >= stampMinPayload {
		tail := p[len(p)-stampLen:]
		copy(tail, stampMagic[:])
		binary.BigEndian.PutUint64(tail[4:], uint64(time.Now().UnixNano()))
	}
}

func stampedAt(p []byte) (time.Time, bool) {
	if len(p) < stampMinPayload {
		return time.Time{}, false
	}
	tail := p[len(p)-stampLen:]
	if [4]byte(tail[:4]) != stampMagic {
		return time.Time{}, false
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(tail[4:]))), true
}

// trackStats is written by one reader goroutine and read after it stops.
type trackStats struct {
	packets  atomic.Int64
	stamped  int
	latency  []time.Duration
	baseSeq  int64 // extended sequence numbers
	lastSeq  int64
	started  bool
	finished chan struct{}
}

func (t *trackStats) observe(seq uint16) {
	if !t.started {
		t.started, t.baseSeq, t.lastSeq = true, int64(seq), int64(seq)
		return
	}
	// Signed 16-bit distance handles wrap-around; older (reordered) packets
	// don't move the high-water mark.
	if d := int16(seq - uint16(t.lastSeq)); d > 0 {
		t.lastSeq += int64(d)
	}
}

type runner struct {
	cfg     Config
	packets atomic.Int64
	bytes   atomic.Int64
	subs    atomic.Int64
	conns   atomic.Int64

	mu       sync.Mutex
	tracks   []*trackStats
	firsts   []time.Duration
	joins    []time.Duration
	errors   map[string]int
	failed   int
	rooms    []*client.Room
	paused   map[string]bool          // "subscriber/track" -> currently paused by the server
	got      map[string]*atomic.Int64 // "room/identity" -> tracks receiving media
	recv     map[string]bool          // "room/identity/track" -> received a packet
	want     map[string]int
	subbed   map[string]bool       // "room/identity/track" -> OnTrackSubscribed fired
	pubs     map[string][]pubTrack // room -> published tracks
	writers  sync.WaitGroup
	stopSend context.CancelFunc
}

// pubTrack is a published track, for naming missing ones in the report.
type pubTrack struct {
	identity, kind, sid string
}

// Run executes the load test and blocks until it finishes or ctx ends.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	r := &runner{cfg: cfg, errors: map[string]int{}, got: map[string]*atomic.Int64{}, want: map[string]int{}, paused: map[string]bool{}, recv: map[string]bool{}, subbed: map[string]bool{}, pubs: map[string][]pubTrack{}}
	sendCtx, stopSend := context.WithCancel(context.Background())
	r.stopSend = stopSend
	defer stopSend()

	stopProgress := r.progress()
	var joins sync.WaitGroup
	total := 0
	for room := range cfg.Rooms {
		name := fmt.Sprintf("%s-%d", cfg.RoomPrefix, room)
		for i := range cfg.Publishers + cfg.Subscribers {
			publisher := i < cfg.Publishers
			identity := fmt.Sprintf("pub-%d", i)
			if !publisher {
				identity = fmt.Sprintf("sub-%d", i-cfg.Publishers)
			}
			total++
			joins.Add(1)
			go func() {
				defer joins.Done()
				r.participant(ctx, sendCtx, name, identity, publisher)
			}()
			if cfg.Ramp > 0 {
				select {
				case <-time.After(cfg.Ramp):
				case <-ctx.Done():
				}
			}
		}
	}
	joins.Wait()

	// Hold the load, measuring received bytes over the hold only.
	holdStart, bytesAtStart := time.Now(), r.bytes.Load()
	select {
	case <-time.After(cfg.Duration):
	case <-ctx.Done():
	}
	hold := time.Since(holdStart)
	bytesHeld := r.bytes.Load() - bytesAtStart
	stopProgress()

	stopSend()
	r.writers.Wait()
	r.disconnectAll()

	res := &Result{
		Config: cfg, Participants: total, Connected: int(r.conns.Load()), Failed: r.failed, Errors: r.errors,
		JoinLatency: dist(r.joins), FirstMedia: dist(r.firsts), Expected: cfg.ExpectedSubscriptions(),
		Subscribed: int(r.subs.Load()), Packets: r.packets.Load(), Bytes: r.bytes.Load(), HoldTime: hold,
	}
	if hold > 0 {
		res.RxMbps = float64(bytesHeld*8) / hold.Seconds() / 1e6
	}
	var expected, received int64
	// A track the server paused (congestion control) before any packet was
	// sent is adaptive behavior, not a delivery failure.
	pausedNoData := map[string]int{}
	for k, p := range r.paused {
		if !p {
			continue
		}
		res.Paused++
		if !r.recv[k] {
			res.PausedNoData++
			pausedNoData[k[:strings.LastIndex(k, "/")]]++
		}
	}
	for key, want := range r.want {
		if n := int(r.got[key].Load()); n+pausedNoData[key] < want {
			res.Short = append(res.Short, fmt.Sprintf("%s got %d/%d tracks%s", key, n, want, r.missingDetail(key)))
		}
	}
	slices.Sort(res.Short)
	var latency []time.Duration
	for _, t := range r.tracks {
		<-t.finished
		latency = append(latency, t.latency...)
		n := t.packets.Load()
		if n == 0 {
			continue
		}
		res.TracksWithData++
		expected += t.lastSeq - t.baseSeq + 1
		received += n
	}
	if expected > 0 && received < expected {
		res.PacketLoss = float64(expected-received) / float64(expected)
	}
	res.MediaLatency = dist(latency)
	return res, ctx.Err()
}

// missingDetail names the tracks a participant ("room/identity") never got
// media for: " (pub-2 video TR_x: subscribed, no packets; ...)".
func (r *runner) missingDetail(key string) string {
	room, self, _ := strings.Cut(key, "/")
	var parts []string
	for _, t := range r.pubs[room] {
		k := key + "/" + t.sid
		if t.identity == self || r.recv[k] || r.paused[k] {
			continue
		}
		state := "not subscribed"
		if r.subbed[k] {
			state = "subscribed, no packets"
		}
		parts = append(parts, fmt.Sprintf("%s %s %s: %s", t.identity, t.kind, t.sid, state))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func (r *runner) fail(err error) {
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120] + "..."
	}
	r.mu.Lock()
	r.failed++
	r.errors[msg]++
	r.mu.Unlock()
}

func (r *runner) participant(ctx, sendCtx context.Context, room, identity string, publisher bool) {
	g := &auth.Grants{RoomJoin: true, Room: room}
	g.SetCanPublish(publisher)
	tok, err := auth.NewAccessToken(r.cfg.APIKey, r.cfg.APISecret).
		SetIdentity(identity).SetName(identity).SetGrants(g).SetValidFor(24 * time.Hour).ToJWT()
	if err != nil {
		r.fail(err)
		return
	}
	key := room + "/" + identity
	got := &atomic.Int64{}
	want := r.cfg.Publishers * r.cfg.tracksPerPublisher()
	if publisher {
		want -= r.cfg.tracksPerPublisher()
	}
	r.mu.Lock()
	r.got[key], r.want[key] = got, want
	r.mu.Unlock()
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rm, err := client.Connect(cctx, r.cfg.URL, tok, client.ConnectOptions{
		AutoSubscribe: true,
		Logger:        r.cfg.Logger,
		SDK:           "go-loadtest",
		Callbacks: client.Callbacks{
			OnStreamStateChanged: func(s *protocol.StreamStateInfo) {
				r.mu.Lock()
				r.paused[key+"/"+s.TrackSID] = s.State == protocol.StreamPaused
				r.mu.Unlock()
			},
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
				r.read(tr, start, got, key+"/"+info.SID)
			},
		},
	})
	if err != nil {
		r.fail(fmt.Errorf("connect: %w", err))
		return
	}
	r.mu.Lock()
	r.joins = append(r.joins, time.Since(start))
	r.rooms = append(r.rooms, rm)
	r.mu.Unlock()
	r.conns.Add(1)
	if publisher {
		if err := r.publish(cctx, sendCtx, rm, room, identity); err != nil {
			r.fail(fmt.Errorf("publish: %w", err))
		}
	}
}

// read counts packets of one subscribed track until it ends.
func (r *runner) read(tr *webrtc.TrackRemote, joinStart time.Time, got *atomic.Int64, recvKey string) {
	r.subs.Add(1)
	ts := &trackStats{finished: make(chan struct{})}
	r.mu.Lock()
	r.subbed[recvKey] = true
	r.tracks = append(r.tracks, ts)
	r.mu.Unlock()
	defer close(ts.finished)
	buf := make([]byte, 1500)
	var pkt rtp.Packet
	for {
		n, _, err := tr.Read(buf)
		if err != nil {
			return
		}
		if pkt.Unmarshal(buf[:n]) != nil {
			continue
		}
		if ts.packets.Add(1) == 1 {
			got.Add(1)
			r.mu.Lock()
			r.recv[recvKey] = true
			r.firsts = append(r.firsts, time.Since(joinStart))
			r.mu.Unlock()
		}
		ts.observe(pkt.SequenceNumber)
		if at, ok := stampedAt(pkt.Payload); ok {
			if ts.stamped++; ts.stamped%latencyEvery == 0 && len(ts.latency) < latencyPerTrack {
				ts.latency = append(ts.latency, time.Since(at))
			}
		}
		r.packets.Add(1)
		r.bytes.Add(int64(n))
	}
}

func (r *runner) addPub(room, identity, kind string, info *protocol.TrackInfo) {
	r.mu.Lock()
	r.pubs[room] = append(r.pubs[room], pubTrack{identity: identity, kind: kind, sid: info.SID})
	r.mu.Unlock()
}

func (r *runner) publish(ctx, sendCtx context.Context, rm *client.Room, room, identity string) error {
	if r.cfg.Audio {
		t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, identity+"-mic", identity)
		if err != nil {
			return err
		}
		info, _, err := rm.PublishTrack(ctx, t, client.PublishOptions{Name: "mic", Source: protocol.SourceMicrophone})
		if err != nil {
			return err
		}
		r.addPub(room, identity, "audio", info)
		r.writers.Add(1)
		go func() { defer r.writers.Done(); sendAudio(sendCtx, t) }()
	}
	if r.cfg.Video {
		t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, identity+"-cam", identity)
		if err != nil {
			return err
		}
		info, _, err := rm.PublishTrack(ctx, t, client.PublishOptions{Name: "camera", Source: protocol.SourceCamera, Width: 640, Height: 360})
		if err != nil {
			return err
		}
		r.addPub(room, identity, "video", info)
		r.writers.Add(1)
		go func() { defer r.writers.Done(); sendVideo(sendCtx, t, r.cfg.VideoBitrate) }()
	}
	return nil
}

// sendAudio writes 20 ms Opus-sized packets (~48 kbps).
func sendAudio(ctx context.Context, t *webrtc.TrackLocalStaticRTP) {
	payload := make([]byte, 120)
	payload[0] = 0xfc // Opus TOC: CELT FB 20 ms
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var seq uint16
	var ts uint32
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			seq++
			ts += 960
			stamp(payload) // WriteRTP has sent the previous packet by now
			_ = t.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts}, Payload: payload})
		}
	}
}

// sendVideo writes 30 fps VP8-shaped frames at the given bitrate, with a
// keyframe every 2 s so subscribers can start quickly.
func sendVideo(ctx context.Context, t *webrtc.TrackLocalStaticRTP, kbps int) {
	const fps, mtu = 30, 1100
	frameBytes := max(kbps*1000/8/fps, 16)
	tick := time.NewTicker(time.Second / fps)
	defer tick.Stop()
	var seq uint16
	var ts uint32
	for frame := 0; ; frame++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		ts += 90000 / fps
		key := frame%(2*fps) == 0
		for off := 0; off < frameBytes; off += mtu {
			size := min(mtu, frameBytes-off)
			p := make([]byte, size+1)
			if off == 0 {
				p[0] = 0x10 // VP8 descriptor: start of partition
				if key {
					// Payload header with P=0 (keyframe) + start code.
					copy(p[1:], []byte{0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a, 0x80, 0x02, 0x68, 0x01})
				} else {
					p[1] = 0x01 // P=1: interframe
				}
			}
			seq++
			stamp(p)
			_ = t.WriteRTP(&rtp.Packet{Header: rtp.Header{
				Version: 2, Marker: off+size >= frameBytes, SequenceNumber: seq, Timestamp: ts,
			}, Payload: p})
		}
	}
}

func (r *runner) disconnectAll() {
	r.mu.Lock()
	rooms := r.rooms
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, rm := range rooms {
		wg.Add(1)
		go func() { defer wg.Done(); rm.Disconnect() }()
	}
	wg.Wait()
}

// progress prints a status line every 5 s until the returned func is called.
func (r *runner) progress() func() {
	if r.cfg.Progress == nil {
		return func() {}
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		start, lastBytes, last := time.Now(), int64(0), time.Now()
		for {
			select {
			case <-done:
				return
			case now := <-tick.C:
				b := r.bytes.Load()
				mbps := float64((b-lastBytes)*8) / now.Sub(last).Seconds() / 1e6
				lastBytes, last = b, now
				r.mu.Lock()
				failed := r.failed
				r.mu.Unlock()
				fmt.Fprintf(r.cfg.Progress, "[%3.0fs] connected %d (failed %d)  tracks %d/%d  rx %.1f Mbps\n",
					now.Sub(start).Seconds(), r.conns.Load(), failed, r.subs.Load(), r.cfg.ExpectedSubscriptions(), mbps)
			}
		}
	}()
	return func() { close(done); <-stopped }
}
