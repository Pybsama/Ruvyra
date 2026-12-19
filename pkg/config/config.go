// Package config loads and validates Ruvyra server configuration.
//
// Precedence (Architecture §12): defaults → YAML file → RUVYRA_CONFIG_BODY →
// environment overrides → command-line flags (applied by the caller via LoadOptions).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Dev-mode credentials. Refused unless Development is true.
const (
	DevAPIKey    = "devkey"
	DevAPISecret = "secret"
	// MinSecretLength is enforced for all non-dev secrets.
	MinSecretLength = 32
)

// Config is the full server configuration.
type Config struct {
	Port           uint32            `yaml:"port"`
	BindAddresses  []string          `yaml:"bind_addresses"`
	Region         string            `yaml:"region"`
	LogLevel       string            `yaml:"log_level"`
	Development    bool              `yaml:"development"`
	Keys           map[string]string `yaml:"keys"`
	KeyFile        string            `yaml:"key_file"`
	InternalSecret string            `yaml:"internal_secret"`
	RTC            RTCConfig         `yaml:"rtc"`
	TURN           TURNConfig        `yaml:"turn"`
	Redis          RedisConfig       `yaml:"redis"`
	Room           RoomConfig        `yaml:"room"`
	Audio          AudioConfig       `yaml:"audio"`
	Limits         LimitsConfig      `yaml:"limits"`
	Webhook        WebhookConfig     `yaml:"webhook"`
	NodeSelector   NodeSelector      `yaml:"node_selector"`
	Prometheus     PrometheusConfig  `yaml:"prometheus"`
	// PprofPort serves net/http/pprof on its own listener (0 = off). Keep it
	// off public interfaces: profiles expose internals and cost CPU.
	PprofPort       uint32     `yaml:"pprof_port"`
	Auth            AuthConfig `yaml:"auth"`
	ShutdownTimeout Duration   `yaml:"shutdown_timeout"`

	keyFileInsecure bool
}

// RTCConfig configures WebRTC transports.
type RTCConfig struct {
	UDPPort           uint32            `yaml:"udp_port"`
	TCPPort           uint32            `yaml:"tcp_port"`
	PortRangeStart    uint32            `yaml:"port_range_start"`
	PortRangeEnd      uint32            `yaml:"port_range_end"`
	NodeIP            string            `yaml:"node_ip"`
	UseExternalIP     bool              `yaml:"use_external_ip"`
	STUNServers       []string          `yaml:"stun_servers"`
	CongestionControl CongestionControl `yaml:"congestion_control"`
	PacketBufferSize  int               `yaml:"packet_buffer_size"`
	// UDPSendSockets is how many sockets share udp_port for sending (Linux,
	// SO_REUSEPORT): 0 = one per CPU up to 8, 1 = a single socket.
	UDPSendSockets int `yaml:"udp_send_sockets"`
	// Interfaces restricts ICE gathering to these interface names (empty = all).
	Interfaces []string `yaml:"interfaces"`
}

// CongestionControl toggles subscriber bandwidth estimation and allocation.
type CongestionControl struct {
	Enabled    bool `yaml:"enabled"`
	AllowPause bool `yaml:"allow_pause"`
}

// TURNConfig configures the embedded TURN server.
type TURNConfig struct {
	Enabled         bool   `yaml:"enabled"`
	Domain          string `yaml:"domain"`
	UDPPort         uint32 `yaml:"udp_port"`
	TLSPort         uint32 `yaml:"tls_port"`
	CertFile        string `yaml:"cert_file"`
	KeyFile         string `yaml:"key_file"`
	RelayRangeStart uint32 `yaml:"relay_range_start"`
	RelayRangeEnd   uint32 `yaml:"relay_range_end"`
}

// RedisConfig enables multi-node mode when Address is set.
type RedisConfig struct {
	Address  string `yaml:"address"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	UseTLS   bool   `yaml:"use_tls"`
}

// IsConfigured reports whether Redis should be used.
func (r RedisConfig) IsConfigured() bool { return r.Address != "" }

// CodecSpec names an enabled codec by MIME type.
type CodecSpec struct {
	Mime string `yaml:"mime"`
}

// RoomConfig holds room defaults.
type RoomConfig struct {
	AutoCreate       bool        `yaml:"auto_create"`
	EmptyTimeout     uint32      `yaml:"empty_timeout"`     // seconds
	DepartureTimeout uint32      `yaml:"departure_timeout"` // seconds
	MaxParticipants  uint32      `yaml:"max_participants"`  // 0 = unlimited
	EnabledCodecs    []CodecSpec `yaml:"enabled_codecs"`
}

// AudioConfig tunes active speaker detection (Architecture §3.5).
type AudioConfig struct {
	ActiveLevel     uint8  `yaml:"active_level"`     // -dBov threshold, 0..127 (lower = louder)
	MinPercentile   uint8  `yaml:"min_percentile"`   // % of loud packets in window
	UpdateInterval  uint32 `yaml:"update_interval"`  // ms
	SmoothIntervals uint32 `yaml:"smooth_intervals"` // windows
}

// LimitsConfig bounds client-controlled resources.
type LimitsConfig struct {
	NumTracksPerParticipant int `yaml:"num_tracks_per_participant"`
	MaxDataPacketSize       int `yaml:"max_data_packet_size"`
	MaxMetadataSize         int `yaml:"max_metadata_size"`
	MaxAttributesSize       int `yaml:"max_attributes_size"`
}

// WebhookConfig configures outgoing webhooks.
type WebhookConfig struct {
	APIKey string   `yaml:"api_key"`
	URLs   []string `yaml:"urls"`
}

// NodeSelector configures room placement across nodes.
type NodeSelector struct {
	Kind         string  `yaml:"kind"`
	SysloadLimit float64 `yaml:"sysload_limit"`
	SortBy       string  `yaml:"sort_by"`
}

// PrometheusConfig: Port 0 serves /metrics on the main port.
type PrometheusConfig struct {
	Port uint32 `yaml:"port"`
}

// AuthConfig tunes token verification.
type AuthConfig struct {
	MaxTTL    Duration `yaml:"max_ttl"`
	ClockSkew Duration `yaml:"clock_skew"`
}

// Duration is a time.Duration that unmarshals from YAML strings ("30s") or integer seconds.
type Duration time.Duration

// D returns the value as time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// LoadOptions controls Load. Flag values are applied last via the Dev/NodeIP/Bind fields.
type LoadOptions struct {
	File    string              // path to YAML file (optional)
	Body    string              // inline YAML (optional)
	Dev     bool                // --dev
	NodeIP  string              // --node-ip
	Bind    []string            // --bind
	Getenv  func(string) string // defaults to os.Getenv; injectable for tests
	SkipEnv bool                // ignore environment entirely
}

// Load builds a validated Config.
func Load(o LoadOptions) (*Config, error) {
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if o.SkipEnv {
		getenv = func(string) string { return "" }
	}

	cfg := Default()

	file := o.File
	if file == "" {
		file = getenv("RUVYRA_CONFIG_FILE")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("config: read %s: %w", file, err)
		}
		if err := unmarshalStrict(data, cfg); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", file, err)
		}
	}
	body := o.Body
	if body == "" {
		body = getenv("RUVYRA_CONFIG_BODY")
	}
	if body != "" {
		if err := unmarshalStrict([]byte(body), cfg); err != nil {
			return nil, fmt.Errorf("config: parse body: %w", err)
		}
	}

	if err := applyEnv(cfg, getenv); err != nil {
		return nil, err
	}

	// Flags.
	if o.Dev {
		cfg.Development = true
	}
	if o.NodeIP != "" {
		cfg.RTC.NodeIP = o.NodeIP
	}
	if len(o.Bind) > 0 {
		cfg.BindAddresses = o.Bind
	}

	if cfg.KeyFile != "" {
		if err := loadKeyFile(cfg); err != nil {
			return nil, err
		}
	}
	if cfg.Development {
		applyDev(cfg)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func unmarshalStrict(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// An empty document yields io.EOF, which is fine.
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func applyEnv(cfg *Config, getenv func(string) string) error {
	if v := getenv("RUVYRA_KEYS"); v != "" {
		keys, err := ParseKeys(v)
		if err != nil {
			return fmt.Errorf("config: RUVYRA_KEYS: %w", err)
		}
		cfg.Keys = keys
	}
	if v := getenv("RUVYRA_REDIS_ADDRESS"); v != "" {
		cfg.Redis.Address = v
	}
	if v := getenv("RUVYRA_REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := getenv("RUVYRA_NODE_IP"); v != "" {
		cfg.RTC.NodeIP = v
	}
	if v := getenv("RUVYRA_PORT"); v != "" {
		p, err := strconv.ParseUint(v, 10, 16)
		if err != nil {
			return fmt.Errorf("config: RUVYRA_PORT: %w", err)
		}
		cfg.Port = uint32(p)
	}
	if v := getenv("RUVYRA_PPROF_PORT"); v != "" {
		p, err := strconv.ParseUint(v, 10, 16)
		if err != nil {
			return fmt.Errorf("config: RUVYRA_PPROF_PORT: %w", err)
		}
		cfg.PprofPort = uint32(p)
	}
	if v := getenv("RUVYRA_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := getenv("RUVYRA_WEBHOOK_URLS"); v != "" {
		cfg.Webhook.URLs = splitList(v)
	}
	return nil
}

// ParseKeys parses "key: secret" pairs separated by newlines or commas.
func ParseKeys(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("expected \"key: secret\", got %q", part)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" || v == "" {
			return nil, errors.New("empty key or secret")
		}
		out[k] = v
	}
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func loadKeyFile(cfg *Config) error {
	st, err := os.Stat(cfg.KeyFile)
	if err != nil {
		return fmt.Errorf("config: key_file: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		// Logged by the caller as a warning (Security.md §5); not fatal here.
		cfg.keyFileInsecure = true
	}
	data, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return fmt.Errorf("config: key_file: %w", err)
	}
	keys := map[string]string{}
	if err := yaml.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("config: key_file: %w", err)
	}
	if cfg.Keys == nil {
		cfg.Keys = map[string]string{}
	}
	for k, v := range keys {
		cfg.Keys[k] = v
	}
	return nil
}

func applyDev(cfg *Config) {
	if len(cfg.Keys) == 0 {
		cfg.Keys = map[string]string{DevAPIKey: DevAPISecret}
	}
	if cfg.LogLevel == "" || cfg.LogLevel == "info" {
		cfg.LogLevel = "debug"
	}
	cfg.Room.AutoCreate = true
}

// Validate checks invariants. Called by Load.
func (c *Config) Validate() error {
	var errs []error
	if len(c.Keys) == 0 {
		errs = append(errs, errors.New("no API keys configured (set keys, RUVYRA_KEYS, key_file, or use --dev)"))
	}
	for k, v := range c.Keys {
		if c.Development {
			continue
		}
		if k == DevAPIKey {
			errs = append(errs, errors.New("dev key \"devkey\" is only allowed with --dev"))
		}
		if len(v) < MinSecretLength {
			errs = append(errs, fmt.Errorf("secret for key %q must be at least %d characters", k, MinSecretLength))
		}
	}
	if c.Port == 0 || c.Port > 65535 {
		errs = append(errs, fmt.Errorf("invalid port %d", c.Port))
	}
	if c.PprofPort > 65535 || (c.PprofPort != 0 && (c.PprofPort == c.Port || c.PprofPort == c.Prometheus.Port)) {
		errs = append(errs, fmt.Errorf("invalid pprof_port %d", c.PprofPort))
	}
	if c.RTC.UDPPort == 0 {
		if c.RTC.PortRangeStart == 0 || c.RTC.PortRangeEnd <= c.RTC.PortRangeStart {
			errs = append(errs, errors.New("rtc: udp_port is 0 and port range is invalid"))
		}
	}
	if c.RTC.UseExternalIP {
		// Found in the 8.3 review: the option was accepted and ignored, which
		// leaves a server behind NAT announcing private addresses.
		errs = append(errs, errors.New("rtc: use_external_ip is not implemented; set rtc.node_ip (or RUVYRA_NODE_IP) to the public IP"))
	}
	if c.RTC.UDPSendSockets < 0 || c.RTC.UDPSendSockets > 64 {
		errs = append(errs, errors.New("rtc: udp_send_sockets must be 0..64"))
	}
	if c.RTC.UDPPort > 65535 || c.RTC.TCPPort > 65535 || c.RTC.PortRangeEnd > 65535 {
		errs = append(errs, errors.New("rtc: port out of range"))
	}
	if c.TURN.Enabled {
		if c.TURN.UDPPort == 0 && c.TURN.TLSPort == 0 {
			errs = append(errs, errors.New("turn: enabled but no udp_port or tls_port"))
		}
		if c.TURN.TLSPort != 0 && (c.TURN.CertFile == "" || c.TURN.KeyFile == "") {
			errs = append(errs, errors.New("turn: tls_port requires cert_file and key_file"))
		}
		if c.TURN.RelayRangeEnd <= c.TURN.RelayRangeStart {
			errs = append(errs, errors.New("turn: invalid relay range"))
		}
	}
	if c.Audio.ActiveLevel > 127 {
		errs = append(errs, errors.New("audio: active_level must be 0..127"))
	}
	if c.Audio.MinPercentile > 100 {
		errs = append(errs, errors.New("audio: min_percentile must be 0..100"))
	}
	if c.Audio.UpdateInterval == 0 {
		errs = append(errs, errors.New("audio: update_interval must be > 0"))
	}
	if c.Webhook.APIKey != "" {
		if _, ok := c.Keys[c.Webhook.APIKey]; !ok {
			errs = append(errs, fmt.Errorf("webhook: api_key %q not found in keys", c.Webhook.APIKey))
		}
	}
	if len(c.Webhook.URLs) > 0 && c.Webhook.APIKey == "" {
		errs = append(errs, errors.New("webhook: urls set but api_key empty"))
	}
	for _, u := range c.Webhook.URLs {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			errs = append(errs, fmt.Errorf("webhook: invalid url %q", u))
		}
	}
	return errors.Join(errs...)
}

// KeyFileInsecure reports whether key_file had group/world permissions.
func (c *Config) KeyFileInsecure() bool { return c.keyFileInsecure }

// ClusterSecret returns the secret used for internal node-to-node auth (ADR-008).
func (c *Config) ClusterSecret() string {
	if c.InternalSecret != "" {
		return c.InternalSecret
	}
	// Deterministic choice: lexicographically smallest key's secret.
	var best string
	for k := range c.Keys {
		if best == "" || k < best {
			best = k
		}
	}
	return c.Keys[best]
}
