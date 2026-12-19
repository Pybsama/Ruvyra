package test

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// e2eeFrame builds the RTP payload of an end-to-end encrypted VP8 frame
// (Architecture §5.7): VP8 payload descriptor, then the encoded frame with
// its clear prefix (10 bytes on keyframes, 3 on delta frames), opaque
// "ciphertext" + 16-byte tag, IV(12), key_index, trailer_len=12. The bytes
// after the prefix are a function of (layer, n), so a receiver can check
// that nothing was altered.
func e2eeFrame(layer byte, n uint32, key bool) []byte {
	b := []byte{0x10} // descriptor: S=1, partition 0
	if key {
		// P=0 (keyframe), size bits, start code 9d 01 2a, 320x180.
		b = append(b, 0x50, 0x02, 0x00, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xb4, 0x00)
	} else {
		b = append(b, 0x51, 0x02, 0x00) // P=1 (delta)
	}
	body := make([]byte, 5, 64)
	body[0] = layer
	binary.BigEndian.PutUint32(body[1:], n)
	for i := 0; i < 40; i++ { // ciphertext + tag
		body = append(body, byte(uint32(i)*31+n*7+uint32(layer)*13))
	}
	for i := 0; i < 12; i++ { // IV
		body = append(body, byte(n>>uint(i%4*8))^byte(i))
	}
	body = append(body, 0 /* key_index */, 12 /* trailer_len */)
	return append(b, body...)
}

// parseE2EEFrame recovers (layer, n, key) and reports whether the payload is
// exactly what e2eeFrame produced.
func parseE2EEFrame(p []byte) (layer byte, n uint32, key, intact bool) {
	if len(p) < 4+5 {
		return 0, 0, false, false
	}
	key = p[1]&0x01 == 0
	off := 4
	if key {
		off = 11
	}
	if len(p) < off+5 {
		return 0, 0, key, false
	}
	layer, n = p[off], binary.BigEndian.Uint32(p[off+1:])
	return layer, n, key, bytes.Equal(p, e2eeFrame(layer, n, key))
}

// An encrypted simulcast track is forwarded byte for byte, announced as gcm,
// and layer switches still land on keyframes (found through the clear
// prefix only).
func TestEncryptedSimulcastForwarding(t *testing.T) {
	url, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	alice, err := client.Connect(ctx, url, token(t, "secret", "alice", nil), client.DefaultConnectOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Disconnect()

	type seen struct {
		layer  byte
		key    bool
		intact bool
		sn     uint16
	}
	packets := make(chan seen, 2048)
	encs := make(chan protocol.Encryption, 1)
	bob, err := client.Connect(ctx, url, token(t, "secret", "bob", nil), client.ConnectOptions{AutoSubscribe: true, Logger: testLogger(),
		Callbacks: client.Callbacks{OnTrackSubscribed: func(track *webrtc.TrackRemote, info *protocol.TrackInfo, _ *protocol.ParticipantInfo) {
			encs <- info.Encryption
			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				l, _, key, ok := parseE2EEFrame(pkt.Payload)
				select {
				case packets <- seen{layer: l, key: key, intact: ok, sn: pkt.SequenceNumber}:
				default:
				}
			}
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Disconnect()

	var layers []*webrtc.TrackLocalStaticRTP
	for _, rid := range []string{"q", "h", "f"} {
		l, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "enc-cam", "enc-stream", webrtc.WithRTPStreamID(rid))
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, l)
	}
	specs := []*protocol.SimulcastLayer{
		{Quality: protocol.QualityLow, Width: 320, Height: 180, RID: "q"},
		{Quality: protocol.QualityMedium, Width: 640, Height: 360, RID: "h"},
		{Quality: protocol.QualityHigh, Width: 1280, Height: 720, RID: "f"},
	}
	info, sender, err := alice.PublishSimulcastTrack(ctx, layers, specs, client.PublishOptions{Width: 1280, Height: 720, Encryption: protocol.EncryptionGCM})
	if err != nil {
		t.Fatal(err)
	}
	if info.Encryption != protocol.EncryptionGCM {
		t.Fatalf("published track encryption %q", info.Encryption)
	}
	var (
		mid              string
		midExtID, ridExt uint8
		ok               bool
	)
	for !ok {
		mid, midExtID, ridExt, ok = alice.SimulcastHeaderInfo(sender)
		select {
		case <-ctx.Done():
			t.Fatal("simulcast never negotiated")
		case <-time.After(20 * time.Millisecond):
		}
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	for i, l := range layers {
		go func() {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			var n uint32
			for {
				select {
				case <-wctx.Done():
					return
				case <-tick.C:
				}
				n++
				h := rtp.Header{Version: 2, Marker: true, SequenceNumber: uint16(n), Timestamp: n * 3000}
				_ = h.SetExtension(midExtID, []byte(mid))
				_ = h.SetExtension(ridExt, []byte(l.RID()))
				// Layers' keyframes are offset so a switch has to wait for one.
				key := (n+uint32(i)*5)%15 == 1
				_ = l.WriteRTP(&rtp.Packet{Header: h, Payload: e2eeFrame(byte(i), n, key)})
			}
		}()
	}

	select {
	case enc := <-encs:
		if enc != protocol.EncryptionGCM {
			t.Fatalf("subscriber sees encryption %q", enc)
		}
	case <-ctx.Done():
		t.Fatal("bob never subscribed")
	}

	var last *seen
	waitLayer := func(want byte) {
		t.Helper()
		streak := 0
		for {
			select {
			case s := <-packets:
				if !s.intact {
					t.Fatalf("payload altered in forwarding (sn %d)", s.sn)
				}
				if last != nil {
					if s.sn != last.sn+1 {
						t.Fatalf("sequence gap at bob: %d -> %d", last.sn, s.sn)
					}
					if s.layer != last.layer && !s.key {
						t.Fatalf("switched layer %d -> %d on a delta frame", last.layer, s.layer)
					}
				} else if !s.key {
					t.Fatalf("first frame at bob is not a keyframe")
				}
				cur := s
				last = &cur
				if s.layer == want {
					if streak++; streak >= 20 {
						return
					}
				} else {
					streak = 0
				}
			case <-ctx.Done():
				t.Fatalf("never settled on layer %d", want)
			}
		}
	}
	waitLayer(2)
	if err := bob.SetTrackSettings(&protocol.TrackSettingRequest{TrackSIDs: []string{info.SID}, Width: 300, Height: 170}); err != nil {
		t.Fatal(err)
	}
	waitLayer(0)
	if err := bob.SetTrackSettings(&protocol.TrackSettingRequest{TrackSIDs: []string{info.SID}, Width: 1280, Height: 720}); err != nil {
		t.Fatal(err)
	}
	waitLayer(2)
}
