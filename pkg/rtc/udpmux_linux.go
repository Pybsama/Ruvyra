//go:build linux

package rtc

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"golang.org/x/sys/unix"
)

// Single-port media (rtc.udp_port) used to go through one UDP socket, and Go
// serializes writes on a socket (poll.FD.writeLock): every packet to every
// subscriber queued behind one sendto at a time. Under load the forwarding
// loops blocked there and publishers' packets waited seconds in their receive
// buffers (Task 8.1, ADR-030).
//
// sendSocketsNet binds n sockets to the same address with SO_REUSEPORT.
// Writes are spread across them by destination (one destination always uses
// the same socket, so its packets stay in order). A classic BPF program on
// the reuseport group returns index 0 for every packet, so all incoming
// traffic still arrives on the first socket, which is the only one read.

// reusePortSteerFirst is "ret #0": deliver every packet to group index 0.
var reusePortSteerFirst = []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 0}}

type sendSocketsNet struct {
	transport.Net
	n int
}

// newSendSocketsNet returns a Net whose ListenUDP binds n sockets, or nil
// when n < 2.
func newSendSocketsNet(n int) (transport.Net, error) {
	if n < 2 {
		return nil, nil
	}
	base, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &sendSocketsNet{Net: base, n: n}, nil
}

func (s *sendSocketsNet) ListenUDP(network string, laddr *net.UDPAddr) (transport.UDPConn, error) {
	return listenSendSockets(network, laddr, s.n)
}

func listenSendSockets(network string, laddr *net.UDPAddr, n int) (*multiSendConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		})
		if err != nil {
			return err
		}
		return serr
	}}
	// SO_REUSEPORT would let a second server (same user) on this port join
	// the group silently, and the steering program would hand it nothing.
	// Bind once without it first: a port in use fails here as it always did.
	addr := laddr.String()
	if laddr.Port != 0 {
		probe, err := net.ListenUDP(network, laddr)
		if err != nil {
			return nil, err
		}
		_ = probe.Close()
	}
	m := &multiSendConn{}
	for i := 0; i < n; i++ {
		pc, err := lc.ListenPacket(context.Background(), network, addr)
		if err != nil {
			_ = m.Close()
			return nil, err
		}
		c := pc.(*net.UDPConn)
		m.socks = append(m.socks, c)
		if i == 0 {
			// Later sockets bind to the port the first one got (addr may say :0).
			m.UDPConn = c
			addr = c.LocalAddr().String()
			if err := attachSteerFirst(c); err != nil {
				_ = m.Close()
				return nil, fmt.Errorf("rtc: reuseport steering: %w", err)
			}
		}
	}
	return m, nil
}

func attachSteerFirst(c *net.UDPConn) error {
	rc, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	err = rc.Control(func(fd uintptr) {
		serr = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_REUSEPORT_CBPF,
			&unix.SockFprog{Len: uint16(len(reusePortSteerFirst)), Filter: &reusePortSteerFirst[0]})
	})
	if err != nil {
		return err
	}
	return serr
}

// multiSendConn reads from the first socket and writes through all of them.
// It implements ice.AddrPortReaderWriter, the path Pion's UDP mux uses.
type multiSendConn struct {
	*net.UDPConn // socks[0]: reads, deadlines for reads, LocalAddr
	socks        []*net.UDPConn
}

func (m *multiSendConn) pick(a netip.AddrPort) *net.UDPConn {
	if len(m.socks) == 1 {
		return m.socks[0]
	}
	b := a.Addr().As16()
	h := uint32(a.Port()) * 2654435761
	for _, x := range b {
		h = (h ^ uint32(x)) * 16777619
	}
	return m.socks[h%uint32(len(m.socks))]
}

func (m *multiSendConn) ReadFromAddrPort(b []byte) (int, netip.AddrPort, error) {
	return m.UDPConn.ReadFromUDPAddrPort(b)
}

func (m *multiSendConn) WriteToAddrPort(b []byte, a netip.AddrPort) (int, error) {
	return m.pick(a).WriteToUDPAddrPort(b, a)
}

func (m *multiSendConn) WriteToUDPAddrPort(b []byte, a netip.AddrPort) (int, error) {
	return m.WriteToAddrPort(b, a)
}

func (m *multiSendConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok {
		return m.WriteToUDP(b, ua)
	}
	return m.UDPConn.WriteTo(b, addr)
}

func (m *multiSendConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	return m.WriteToAddrPort(b, addr.AddrPort())
}

func (m *multiSendConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	return m.pick(addr.AddrPort()).WriteMsgUDP(b, oob, addr)
}

func (m *multiSendConn) SetWriteBuffer(n int) error {
	var first error
	for _, c := range m.socks {
		if err := c.SetWriteBuffer(n); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (m *multiSendConn) SetWriteDeadline(t time.Time) error {
	for _, c := range m.socks {
		if err := c.SetWriteDeadline(t); err != nil {
			return err
		}
	}
	return nil
}

func (m *multiSendConn) SetDeadline(t time.Time) error {
	if err := m.UDPConn.SetReadDeadline(t); err != nil {
		return err
	}
	return m.SetWriteDeadline(t)
}

func (m *multiSendConn) Close() error {
	var first error
	for _, c := range m.socks {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
