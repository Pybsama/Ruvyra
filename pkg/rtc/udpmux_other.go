//go:build !linux

package rtc

import "github.com/pion/transport/v5"

// newSendSocketsNet: SO_REUSEPORT steering is Linux-only; elsewhere the UDP
// mux keeps one socket (see udpmux_linux.go).
func newSendSocketsNet(int) (transport.Net, error) { return nil, nil }
