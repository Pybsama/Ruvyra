//go:build linux

package rtc

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

// With several sockets on one port, every incoming packet must still reach
// the first socket (the only one read), and replies leave from the shared
// port whichever socket sends them.
func TestSendSocketsSteerAndReply(t *testing.T) {
	m, err := listenSendSockets("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if len(m.socks) != 4 {
		t.Fatalf("%d sockets", len(m.socks))
	}
	port := m.LocalAddr().(*net.UDPAddr).Port
	for _, c := range m.socks[1:] {
		if c.LocalAddr().(*net.UDPAddr).Port != port {
			t.Fatal("sockets on different ports")
		}
	}

	// 16 clients (distinct 4-tuples, so the kernel's default hash would
	// spread them over all 4 sockets) send 50 packets each.
	const clients, per = 16, 50
	var cs []*net.UDPConn
	for i := 0; i < clients; i++ {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cs = append(cs, c)
	}
	// Read after each round: sending all 800 first would overflow the
	// default receive buffer (~200 small packets) and drop packets.
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	got := map[netip.AddrPort]int{}
	buf := make([]byte, 16)
	for j := 0; j < per; j++ {
		for _, c := range cs {
			if _, err := c.WriteToUDP([]byte("x"), dst); err != nil {
				t.Fatal(err)
			}
		}
		_ = m.SetReadDeadline(time.Now().Add(3 * time.Second))
		for n := 0; n < clients; n++ {
			_, from, err := m.ReadFromAddrPort(buf)
			if err != nil {
				t.Fatalf("round %d: read %d/%d packets on socket 0: %v", j, n, clients, err)
			}
			got[from]++
		}
	}
	if len(got) != clients {
		t.Fatalf("packets from %d clients, want %d", len(got), clients)
	}

	// Replies use several sockets but all come from the shared port.
	used := map[*net.UDPConn]bool{}
	for _, c := range cs {
		to := c.LocalAddr().(*net.UDPAddr).AddrPort()
		used[m.pick(to)] = true
		if _, err := m.WriteToAddrPort([]byte("y"), to); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatal(err)
		}
		if int(from.Port()) != port {
			t.Fatalf("reply from port %d, want %d", from.Port(), port)
		}
	}
	if len(used) < 2 {
		t.Fatalf("writes used %d socket(s)", len(used))
	}
}

// A port already in use fails as it did with one socket, instead of the new
// server silently joining the other's reuseport group (and receiving nothing).
func TestSendSocketsPortInUse(t *testing.T) {
	first, err := listenSendSockets("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	addr := first.LocalAddr().(*net.UDPAddr)
	if second, err := listenSendSockets("udp4", addr, 2); err == nil {
		second.Close()
		t.Fatal("second server bound a port in use")
	}
}
