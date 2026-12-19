//go:build !linux

package routing

// loadAvg is unavailable off Linux; nodes report zero load and are ranked by
// room count instead. Production nodes run in Linux containers.
func loadAvg() float64 { return 0 }
