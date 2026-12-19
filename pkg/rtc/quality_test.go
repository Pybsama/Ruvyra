package rtc

import (
	"testing"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func TestScoreForLoss(t *testing.T) {
	cases := []struct {
		loss  float64
		q     protocol.ConnectionQuality
		score float32
	}{
		{0, protocol.QualityExcellent, 5},
		{0.02, protocol.QualityExcellent, 4.2},
		{0.05, protocol.QualityGood, 3},
		{0.2, protocol.QualityPoor, 1},
	}
	for _, c := range cases {
		s, q := scoreForLoss(c.loss)
		if q != c.q || s != c.score {
			t.Errorf("loss %v: got %v/%v want %v/%v", c.loss, s, q, c.score, c.q)
		}
	}
}

func TestLayerForSetting(t *testing.T) {
	info := &protocol.TrackInfo{Width: 1280, Height: 720, Layers: []*protocol.SimulcastLayer{
		{Quality: protocol.QualityHigh, Width: 1280, Height: 720},
		{Quality: protocol.QualityLow, Width: 320, Height: 180},
		{Quality: protocol.QualityMedium, Width: 640, Height: 360},
	}}
	cases := []struct {
		req  protocol.TrackSettingRequest
		want int32
	}{
		{protocol.TrackSettingRequest{}, 2},
		{protocol.TrackSettingRequest{Quality: protocol.QualityLow}, 0},
		{protocol.TrackSettingRequest{Width: 300, Height: 170}, 0},
		{protocol.TrackSettingRequest{Width: 600, Height: 340}, 1},
		{protocol.TrackSettingRequest{Width: 3840, Height: 2160}, 2},
	}
	for _, c := range cases {
		if got := layerForSetting(&c.req, info); got != c.want {
			t.Errorf("%+v: got %d want %d", c.req, got, c.want)
		}
	}
	// No layer info: derived from track size.
	if got := layerForSetting(&protocol.TrackSettingRequest{Width: 320, Height: 180}, &protocol.TrackInfo{Width: 1280, Height: 720}); got != 0 {
		t.Errorf("derived layers: got %d", got)
	}
}
