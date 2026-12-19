package audio

import (
	"math"
	"testing"
)

func params() Params { return Params{ActiveLevel: 35, MinPercentile: 40, SmoothIntervals: 2} }

func TestLinearLevel(t *testing.T) {
	if LinearLevel(0) != 1 || LinearLevel(127) != 0 {
		t.Fatal("bounds wrong")
	}
	if got := LinearLevel(20); math.Abs(got-0.1) > 1e-9 {
		t.Fatalf("20 dBov -> %v", got)
	}
}

func TestSpeakingDetection(t *testing.T) {
	o := NewLevelObserver(params())
	// 25 packets: 15 loud (60%) -> active.
	for i := 0; i < 15; i++ {
		o.Observe(10)
	}
	for i := 0; i < 10; i++ {
		o.Observe(100)
	}
	lvl, active := o.Tick()
	if !active || lvl <= 0 {
		t.Fatalf("expected active, got %v %v", lvl, active)
	}
	want := LinearLevel(10) / 2 // smoothed over 2 intervals from 0
	if math.Abs(lvl-want) > 1e-9 {
		t.Fatalf("level %v want %v", lvl, want)
	}
}

func TestBelowPercentileInactive(t *testing.T) {
	o := NewLevelObserver(params())
	for i := 0; i < 3; i++ {
		o.Observe(10)
	}
	for i := 0; i < 22; i++ {
		o.Observe(90)
	}
	if _, active := o.Tick(); active {
		t.Fatal("12% loud packets must not be active")
	}
}

func TestDecayAndSilence(t *testing.T) {
	o := NewLevelObserver(params())
	for i := 0; i < 10; i++ {
		o.Observe(0)
	}
	l1, _ := o.Tick()
	l2, a2 := o.Tick() // no packets (DTX)
	if a2 || l2 >= l1 || l2 <= 0 {
		t.Fatalf("expected decay: %v -> %v active=%v", l1, l2, a2)
	}
	for i := 0; i < 30; i++ {
		o.Tick()
	}
	if l, _ := o.Tick(); l != 0 {
		t.Fatalf("expected full decay, got %v", l)
	}
	o.Observe(0)
	o.Reset()
	if l, a := o.Tick(); l != 0 || a {
		t.Fatal("reset failed")
	}
}
