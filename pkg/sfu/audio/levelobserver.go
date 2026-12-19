// Package audio implements active speaker detection from RFC 6464 audio levels
// (Architecture §3.5, ADR-011).
package audio

import (
	"math"
	"sync"
)

// silentLevel is the -dBov value of digital silence.
const silentLevel = 127

// Params configures a LevelObserver.
type Params struct {
	ActiveLevel     uint8  // packets with level <= this are "loud" (-dBov, lower is louder)
	MinPercentile   uint8  // % of loud packets in a window to count as speaking
	SmoothIntervals uint32 // windows used for exponential smoothing (>=1)
}

// LevelObserver accumulates audio levels for one participant.
// Observe is called from the media path; Tick from the room ticker.
type LevelObserver struct {
	p Params

	mu         sync.Mutex
	total      uint32
	loud       uint32
	loudLinear float64
	smoothed   float64
	lastActive bool
}

// NewLevelObserver creates an observer.
func NewLevelObserver(p Params) *LevelObserver {
	if p.SmoothIntervals == 0 {
		p.SmoothIntervals = 1
	}
	return &LevelObserver{p: p}
}

// LinearLevel converts -dBov (0 loudest .. 127 silence) to 0..1.
func LinearLevel(dBov uint8) float64 {
	if dBov >= silentLevel {
		return 0
	}
	return math.Pow(10, -float64(dBov)/20)
}

// Observe records one packet's level.
func (o *LevelObserver) Observe(level uint8) {
	o.mu.Lock()
	o.total++
	if level <= o.p.ActiveLevel {
		o.loud++
		o.loudLinear += LinearLevel(level)
	}
	o.mu.Unlock()
}

// Tick closes the current window and returns the smoothed level and speaking state.
func (o *LevelObserver) Tick() (level float64, active bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var windowLevel float64
	if o.total > 0 && o.loud*100 >= uint32(o.p.MinPercentile)*o.total && o.loud > 0 {
		active = true
		windowLevel = o.loudLinear / float64(o.loud)
	}
	o.smoothed += (windowLevel - o.smoothed) / float64(o.p.SmoothIntervals)
	if o.smoothed < 1e-4 {
		o.smoothed = 0
	}
	o.total, o.loud, o.loudLinear = 0, 0, 0
	o.lastActive = active
	return o.smoothed, active
}

// Reset clears all state (e.g. on mute).
func (o *LevelObserver) Reset() {
	o.mu.Lock()
	o.total, o.loud, o.loudLinear, o.smoothed, o.lastActive = 0, 0, 0, 0, false
	o.mu.Unlock()
}
