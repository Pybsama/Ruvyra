// Package sfu implements selective forwarding: receivers for published tracks,
// per-subscriber down tracks, and the forwarder that munges sequence numbers and
// timestamps across simulcast layer switches (Architecture §3.4).
package sfu

import "strings"

// MIME types we know how to inspect.
const (
	MimeOpus = "audio/opus"
	MimeRED  = "audio/red"
	MimeVP8  = "video/vp8"
	MimeVP9  = "video/vp9"
	MimeH264 = "video/h264"
	MimeAV1  = "video/av1"
)

// IsKeyframe reports whether an RTP payload starts (or contains) a keyframe for the codec.
// Audio codecs always return true. Unknown video codecs return false.
//
// Only RTP-level descriptors and codec headers in the E2EE unencrypted prefix are
// inspected, so this works for end-to-end encrypted tracks (Architecture §5.7).
func IsKeyframe(mime string, payload []byte) bool {
	switch strings.ToLower(mime) {
	case MimeVP8:
		return vp8Keyframe(payload)
	case MimeH264:
		return h264Keyframe(payload)
	case MimeVP9:
		return vp9Keyframe(payload)
	case MimeAV1:
		return av1Keyframe(payload)
	default:
		return strings.HasPrefix(strings.ToLower(mime), "audio/")
	}
}

// vp8Keyframe parses the RFC 7741 payload descriptor and the VP8 payload header.
func vp8Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	b0 := p[0]
	x := b0&0x80 != 0
	s := b0&0x10 != 0
	pid := b0 & 0x0F
	if !s || pid != 0 {
		return false // not the start of partition 0
	}
	i := 1
	if x {
		if len(p) < 2 {
			return false
		}
		b1 := p[1]
		i = 2
		if b1&0x80 != 0 { // I: picture id
			if len(p) <= i {
				return false
			}
			if p[i]&0x80 != 0 { // M: 15-bit picture id
				i += 2
			} else {
				i++
			}
		}
		if b1&0x40 != 0 { // L: tl0picidx
			i++
		}
		if b1&0x20 != 0 || b1&0x10 != 0 { // T or K
			i++
		}
	}
	if len(p) <= i {
		return false
	}
	// VP8 payload header: P bit (bit 0) == 0 means keyframe.
	return p[i]&0x01 == 0
}

const (
	naluIDR   = 5
	naluSPS   = 7
	naluSTAPA = 24
	naluFUA   = 28
)

func h264Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	switch t := p[0] & 0x1F; t {
	case naluIDR, naluSPS:
		return true
	case naluSTAPA:
		i := 1
		for i+2 < len(p) {
			size := int(p[i])<<8 | int(p[i+1])
			i += 2
			if size == 0 || i+size > len(p) {
				return false
			}
			nt := p[i] & 0x1F
			if nt == naluIDR || nt == naluSPS {
				return true
			}
			i += size
		}
		return false
	case naluFUA:
		if len(p) < 2 {
			return false
		}
		start := p[1]&0x80 != 0
		nt := p[1] & 0x1F
		return start && (nt == naluIDR || nt == naluSPS)
	default:
		return false
	}
}

// vp9Keyframe: P bit clear (not inter-predicted) and B bit set (beginning of frame).
func vp9Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	pBit := p[0]&0x40 != 0
	bBit := p[0]&0x08 != 0
	return !pBit && bBit
}

// av1Keyframe: aggregation header N bit marks the first packet of a coded video sequence.
func av1Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	return p[0]&0x08 != 0
}
