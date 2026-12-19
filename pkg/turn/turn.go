// Package turn runs the embedded TURN server (Architecture §3.3, Security.md §1)
// and issues time-limited HMAC credentials to participants.
package turn

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	pturn "github.com/pion/turn/v4"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Realm is the TURN realm.
const Realm = "ruvyra"

// CredentialTTL is how long issued TURN credentials stay valid.
const CredentialTTL = 24 * time.Hour

// Server wraps the pion TURN server.
type Server struct {
	srv *pturn.Server
}

// Credentials returns TURN REST-style credentials: username "expiry:id",
// password base64(HMAC-SHA1(secret, username)).
func Credentials(secret, id string, ttl time.Duration, now time.Time) (username, password string) {
	username = fmt.Sprintf("%d:%s", now.Add(ttl).Unix(), id)
	return username, credentialFor(secret, username)
}

func credentialFor(secret, username string) string {
	m := hmac.New(sha1.New, []byte(secret))
	m.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// authHandler validates expiry and derives the long-term key.
func authHandler(secret string, now func() time.Time) pturn.AuthHandler {
	return func(username, realm string, _ net.Addr) ([]byte, bool) {
		expStr, _, ok := strings.Cut(username, ":")
		if !ok {
			return nil, false
		}
		exp, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil || now().Unix() > exp {
			return nil, false
		}
		return pturn.GenerateAuthKey(username, realm, credentialFor(secret, username)), true
	}
}

// permissionHandler allows public peers and this host's own addresses; private,
// loopback and link-local peers are denied so the relay can't reach internal networks.
func permissionHandler(allowed map[string]bool) pturn.PermissionHandler {
	return func(_ net.Addr, peer net.IP) bool {
		if allowed[peer.String()] {
			return true
		}
		return !(peer.IsPrivate() || peer.IsLoopback() || peer.IsLinkLocalUnicast() || peer.IsUnspecified() || peer.IsMulticast())
	}
}

func localIPs() map[string]bool {
	out := map[string]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok {
			out[ipn.IP.String()] = true
		}
	}
	return out
}

func relayIP(cfg *config.Config) (net.IP, error) {
	if cfg.RTC.NodeIP != "" {
		if ip := net.ParseIP(cfg.RTC.NodeIP); ip != nil {
			return ip, nil
		}
		return nil, fmt.Errorf("turn: invalid node_ip %q", cfg.RTC.NodeIP)
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil {
			return ipn.IP, nil
		}
	}
	return nil, errors.New("turn: no usable relay IP; set rtc.node_ip")
}

// NewServer starts TURN if enabled (returns nil, nil when disabled).
func NewServer(cfg *config.Config, logger *slog.Logger) (*Server, error) {
	if !cfg.TURN.Enabled {
		return nil, nil
	}
	ip, err := relayIP(cfg)
	if err != nil {
		return nil, err
	}
	allowed := localIPs()
	allowed[ip.String()] = true
	gen := func() pturn.RelayAddressGenerator {
		return &pturn.RelayAddressGeneratorPortRange{
			RelayAddress: ip, Address: "0.0.0.0",
			MinPort: uint16(cfg.TURN.RelayRangeStart), MaxPort: uint16(cfg.TURN.RelayRangeEnd),
		}
	}
	sc := pturn.ServerConfig{Realm: Realm, AuthHandler: authHandler(cfg.ClusterSecret(), time.Now)}
	if cfg.TURN.UDPPort != 0 {
		pc, err := net.ListenPacket("udp4", fmt.Sprintf("0.0.0.0:%d", cfg.TURN.UDPPort))
		if err != nil {
			return nil, fmt.Errorf("turn: udp listen: %w", err)
		}
		sc.PacketConnConfigs = append(sc.PacketConnConfigs, pturn.PacketConnConfig{
			PacketConn: pc, RelayAddressGenerator: gen(), PermissionHandler: permissionHandler(allowed),
		})
	}
	if cfg.TURN.TLSPort != 0 && cfg.TURN.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TURN.CertFile, cfg.TURN.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("turn: load cert: %w", err)
		}
		ln, err := tls.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", cfg.TURN.TLSPort), &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err != nil {
			return nil, fmt.Errorf("turn: tls listen: %w", err)
		}
		sc.ListenerConfigs = append(sc.ListenerConfigs, pturn.ListenerConfig{
			Listener: ln, RelayAddressGenerator: gen(), PermissionHandler: permissionHandler(allowed),
		})
	}
	srv, err := pturn.NewServer(sc)
	if err != nil {
		return nil, err
	}
	logger.Info("turn server started", "udp_port", cfg.TURN.UDPPort, "tls_port", cfg.TURN.TLSPort, "relay_ip", ip.String())
	return &Server{srv: srv}, nil
}

// Close stops the server.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	return s.srv.Close()
}

// ICEServers returns the TURN entries for a participant's join response.
func ICEServers(cfg *config.Config, participantSID string, now time.Time) []*protocol.ICEServer {
	if !cfg.TURN.Enabled {
		return nil
	}
	host := cfg.TURN.Domain
	if host == "" {
		host = cfg.RTC.NodeIP
	}
	if host == "" {
		if ip, err := relayIP(cfg); err == nil {
			host = ip.String()
		}
	}
	user, pass := Credentials(cfg.ClusterSecret(), participantSID, CredentialTTL, now)
	var urls []string
	if cfg.TURN.UDPPort != 0 {
		urls = append(urls, fmt.Sprintf("turn:%s:%d?transport=udp", host, cfg.TURN.UDPPort))
	}
	if cfg.TURN.TLSPort != 0 && cfg.TURN.CertFile != "" {
		urls = append(urls, fmt.Sprintf("turns:%s:%d?transport=tcp", host, cfg.TURN.TLSPort))
	}
	if len(urls) == 0 {
		return nil
	}
	return []*protocol.ICEServer{{URLs: urls, Username: user, Credential: pass}}
}
