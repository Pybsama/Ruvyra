package config

import "time"

// Default returns a Config populated with defaults (Architecture §12).
func Default() *Config {
	return &Config{
		Port:          7880,
		BindAddresses: []string{""},
		LogLevel:      "info",
		RTC: RTCConfig{
			UDPPort:           7882,
			TCPPort:           7881,
			PortRangeStart:    50000,
			PortRangeEnd:      60000,
			STUNServers:       []string{"stun:stun.l.google.com:19302"},
			CongestionControl: CongestionControl{Enabled: true, AllowPause: true},
			PacketBufferSize:  500,
		},
		TURN: TURNConfig{
			UDPPort:         3478,
			TLSPort:         5349,
			RelayRangeStart: 30000,
			RelayRangeEnd:   40000,
		},
		Room: RoomConfig{
			AutoCreate:       true,
			EmptyTimeout:     300,
			DepartureTimeout: 20,
			EnabledCodecs: []CodecSpec{
				{Mime: "audio/opus"}, {Mime: "audio/red"},
				{Mime: "video/vp8"}, {Mime: "video/h264"}, {Mime: "video/vp9"}, {Mime: "video/av1"},
			},
		},
		Audio: AudioConfig{ActiveLevel: 35, MinPercentile: 40, UpdateInterval: 500, SmoothIntervals: 2},
		Limits: LimitsConfig{
			NumTracksPerParticipant: 16,
			MaxDataPacketSize:       15360,
			MaxMetadataSize:         65536,
			MaxAttributesSize:       65536,
		},
		NodeSelector:    NodeSelector{Kind: "sysload", SysloadLimit: 0.9, SortBy: "sysload"},
		Auth:            AuthConfig{MaxTTL: Duration(24 * time.Hour), ClockSkew: Duration(30 * time.Second)},
		ShutdownTimeout: Duration(30 * time.Second),
	}
}
