package sfu

import "testing"

func TestIsKeyframe(t *testing.T) {
	cases := []struct {
		name string
		mime string
		p    []byte
		want bool
	}{
		{"vp8 key no ext", "video/VP8", []byte{0x10, 0x00}, true},
		{"vp8 delta no ext", "video/VP8", []byte{0x10, 0x01}, false},
		{"vp8 not start", "video/VP8", []byte{0x00, 0x00}, false},
		{"vp8 key with 15-bit picid", "video/VP8", []byte{0x90, 0x80, 0x81, 0x23, 0x00}, true},
		{"vp8 delta with picid+tl0+tid", "video/VP8", []byte{0x90, 0xE0, 0x05, 0x01, 0x40, 0x01}, false},
		{"vp8 key with picid+tl0+tid", "video/VP8", []byte{0x90, 0xE0, 0x05, 0x01, 0x40, 0x00}, true},
		{"vp8 truncated", "video/VP8", []byte{0x90}, false},
		{"h264 idr", "video/H264", []byte{0x65, 0x88}, true},
		{"h264 sps", "video/H264", []byte{0x67}, true},
		{"h264 non-idr", "video/H264", []byte{0x41}, false},
		{"h264 stap-a with sps", "video/H264", []byte{0x18, 0x00, 0x02, 0x67, 0x42, 0x00, 0x02, 0x68, 0xce}, true},
		{"h264 stap-a no key", "video/H264", []byte{0x18, 0x00, 0x02, 0x41, 0x42}, false},
		{"h264 stap-a bad size", "video/H264", []byte{0x18, 0x00, 0x09, 0x67}, false},
		{"h264 fu-a idr start", "video/H264", []byte{0x7C, 0x85}, true},
		{"h264 fu-a idr middle", "video/H264", []byte{0x7C, 0x05}, false},
		{"vp9 key", "video/VP9", []byte{0x08}, true},
		{"vp9 inter", "video/VP9", []byte{0x48}, false},
		{"av1 new sequence", "video/AV1", []byte{0x08}, true},
		{"av1 normal", "video/AV1", []byte{0x10}, false},
		{"opus", "audio/opus", []byte{0x01}, true},
		{"unknown video", "video/x", []byte{0x00}, false},
		{"empty", "video/VP8", nil, false},
	}
	for _, c := range cases {
		if got := IsKeyframe(c.mime, c.p); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
