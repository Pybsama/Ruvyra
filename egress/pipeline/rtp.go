package pipeline

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// rtpInput is one subscribed track sent to ffmpeg over local UDP, described
// by an SDP (Architecture §9).
type rtpInput struct {
	track *webrtc.TrackRemote
	kind  webrtc.RTPCodecType
	codec string // lower-case mime, e.g. "video/vp8"
	clock uint32
	pt    uint8
	port  int

	mu      sync.Mutex
	packets int
	first   uint32
	ext     int64 // unwrapped last timestamp - first
	lastTS  uint32
}

// Payload types used in the generated SDP.
const (
	ptOpus = 111
	ptVP8  = 96
	ptVP9  = 98
	ptH264 = 102
)

func newRTPInput(track *webrtc.TrackRemote) (*rtpInput, error) {
	c := track.Codec()
	in := &rtpInput{track: track, kind: track.Kind(), codec: strings.ToLower(c.MimeType), clock: c.ClockRate}
	switch in.codec {
	case "audio/opus":
		in.pt = ptOpus
	case "video/vp8":
		in.pt = ptVP8
	case "video/vp9":
		in.pt = ptVP9
	case "video/h264":
		in.pt = ptH264
	default:
		return nil, fmt.Errorf("codec %s not supported", c.MimeType)
	}
	if in.clock == 0 {
		in.clock = 90000
		if in.kind == webrtc.RTPCodecTypeAudio {
			in.clock = 48000
		}
	}
	port, err := allocPortPair()
	if err != nil {
		return nil, err
	}
	in.port = port
	return in, nil
}

// allocPortPair finds an even port whose RTCP neighbour (+1) is free too;
// ffmpeg binds both.
func allocPortPair() (int, error) {
	for range 100 {
		p := 20000 + 2*rand.IntN(20000)
		a, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p})
		if err != nil {
			continue
		}
		b, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p + 1})
		_ = a.Close()
		if err != nil {
			continue
		}
		_ = b.Close()
		return p, nil
	}
	return 0, fmt.Errorf("no free udp port pair")
}

func (in *rtpInput) sdpMedia() string {
	var b strings.Builder
	switch in.codec {
	case "audio/opus":
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d\r\na=rtpmap:%d opus/48000/2\r\n", in.port, in.pt, in.pt)
	case "video/vp8":
		fmt.Fprintf(&b, "m=video %d RTP/AVP %d\r\na=rtpmap:%d VP8/90000\r\n", in.port, in.pt, in.pt)
	case "video/vp9":
		fmt.Fprintf(&b, "m=video %d RTP/AVP %d\r\na=rtpmap:%d VP9/90000\r\n", in.port, in.pt, in.pt)
	case "video/h264":
		fmt.Fprintf(&b, "m=video %d RTP/AVP %d\r\na=rtpmap:%d H264/90000\r\na=fmtp:%d packetization-mode=1\r\n", in.port, in.pt, in.pt, in.pt)
	}
	return b.String()
}

// buildSDP describes the inputs for ffmpeg (-protocol_whitelist file,udp,rtp -i x.sdp).
func buildSDP(inputs []*rtpInput) string {
	var b strings.Builder
	b.WriteString("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=ruvyra-egress\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n")
	for _, in := range inputs {
		b.WriteString(in.sdpMedia())
	}
	return b.String()
}

// sdpInputArgs are ffmpeg's input flags for an SDP file.
func sdpInputArgs(sdpPath string) []string {
	return []string{
		"-protocol_whitelist", "file,udp,rtp",
		"-reorder_queue_size", "512",
		"-analyzeduration", "5000000", "-probesize", "10000000",
		"-fflags", "+genpts",
		"-i", sdpPath,
	}
}

// forward copies the track's RTP to ffmpeg until the track ends or ctx is done.
func (in *rtpInput) forward(ctx context.Context, onFirst func()) error {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: in.port})
	if err != nil {
		return err
	}
	defer conn.Close()
	buf := make([]byte, 1500)
	for ctx.Err() == nil {
		pkt, _, err := in.track.ReadRTP()
		if err != nil {
			return err
		}
		in.observe(pkt)
		if onFirst != nil {
			onFirst()
			onFirst = nil
		}
		pkt.PayloadType = in.pt
		n, err := pkt.MarshalTo(buf)
		if err != nil {
			continue
		}
		_, _ = conn.Write(buf[:n]) // ffmpeg may not be listening yet; packets are dropped then
	}
	return ctx.Err()
}

// observe tracks the timestamp span for the reported duration.
func (in *rtpInput) observe(p *rtp.Packet) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.packets == 0 {
		in.first, in.lastTS = p.Timestamp, p.Timestamp
	}
	in.packets++
	if d := int32(p.Timestamp - in.lastTS); d > 0 {
		in.ext += int64(d)
		in.lastTS = p.Timestamp
	}
}

// seen is the number of packets received.
func (in *rtpInput) seen() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.packets
}

// durationMs is the media time seen so far.
func (in *rtpInput) durationMs() int64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.ext * 1000 / int64(in.clock)
}

// keyFrames asks for keyframes while ffmpeg starts up and probes the input
// (it needs one to learn the video size).
func keyFrames(ctx context.Context, request func() error) {
	for _, d := range []time.Duration{300 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second} {
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
		_ = request()
	}
}
