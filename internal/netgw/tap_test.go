// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin || linux

package netgw

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// datagramPair stands in for a tap device: each read on a datagram socket
// takes one whole frame and each write sends one, as a tap opened with
// IFF_NO_PI does. Both ends are non-blocking before os.NewFile, as AcceptTap
// asks of a tap's descriptor.
func datagramPair(t *testing.T) (gateway, test *os.File) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatalf("set non-blocking: %v", err)
		}
		// macOS gives a datagram socket a 2 KiB send buffer, which caps a
		// datagram at that size. A frame of the MTU and its headers fits,
		// but only just, so the buffers are made roomier.
		for _, opt := range []int{unix.SO_SNDBUF, unix.SO_RCVBUF} {
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, 64*1024); err != nil {
				t.Fatalf("set socket buffer: %v", err)
			}
		}
	}
	gateway = os.NewFile(uintptr(fds[0]), "tap")
	test = os.NewFile(uintptr(fds[1]), "tap-peer")
	t.Cleanup(func() {
		_ = gateway.Close()
		_ = test.Close()
	})
	return gateway, test
}

// awaitMembers waits until n lists want members.
func awaitMembers(t *testing.T, n *Network, want int) []Member {
	t.Helper()
	deadline := time.Now().Add(replyWait)
	for {
		got := n.Members()
		if len(got) == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway lists %d members, want %d: %+v", len(got), want, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A frame written to a tap member reaches the stack, the gateway's ARP reply
// comes back as one read, and the member is listed with transport tap for as
// long as it is served.
func TestTapMemberAnswersARP(t *testing.T) {
	n := testNetwork(t)
	gw, ours := datagramPair(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	accepted := make(chan error, 1)
	go func() { accepted <- n.AcceptTap(ctx, gw) }()

	m := &member{
		conn:   newTapConn(ours),
		frames: make(chan []byte, 64),
		mac:    mustMAC(t, testGuestMA),
		ip:     net.ParseIP(testGuestIP).To4(),
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := ours.Read(buf)
			if err != nil {
				return
			}
			select {
			case m.frames <- append([]byte(nil), buf[:n]...):
			default:
			}
		}
	}()

	members := awaitMembers(t, n, 1)
	if members[0].Transport != "tap" {
		t.Fatalf("member transport = %q, want tap", members[0].Transport)
	}

	// A runt shorter than an Ethernet header is dropped and does not take
	// the switch down; the request after it is still answered.
	m.send(t, []byte{1, 2, 3, 4, 5})
	m.send(t, arpRequest(t, m, net.ParseIP(testGatewayIP)))
	reply := m.await(t, "an ARP reply on the tap", func(frame []byte) bool {
		return len(frame) >= header.EthernetMinimumSize+header.ARPSize &&
			header.Ethernet(frame).Type() == header.ARPProtocolNumber &&
			header.ARP(frame[header.EthernetMinimumSize:]).Op() == header.ARPReply
	})
	a := header.ARP(reply[header.EthernetMinimumSize:])
	if got := net.IP(a.ProtocolAddressSender()).String(); got != testGatewayIP {
		t.Fatalf("ARP reply from %s, want %s", got, testGatewayIP)
	}

	// A datagram socket has no end of stream, so its peer closing does not
	// fail the gateway's read; the context closes the descriptor, as the
	// gateway's does when it stops.
	_ = ours.Close()
	cancel()
	select {
	case <-accepted:
	case <-time.After(replyWait):
		t.Fatal("AcceptTap did not return after its context was cancelled")
	}
	if got := n.Members(); len(got) != 0 {
		t.Fatalf("the gateway still lists %+v after the tap member ended", got)
	}
}

// The switch hands a tap member a frame longer than the MTU and its headers
// as it does any member, and the member's writer drops it rather than write
// it to the device. The frames around it still go out.
func TestTapMemberDropsAFrameOverTheMTU(t *testing.T) {
	gw, ours := datagramPair(t)
	limit := maxMemberFrame(1500)
	c := newMemberConn(newTapConn(gw), limit)
	defer func() { _ = c.Close() }()

	for _, size := range []int{limit, limit + 1, 64} {
		if _, err := c.Write(make([]byte, size)); err != nil {
			t.Fatalf("Write of %d bytes: %v", size, err)
		}
	}
	buf := make([]byte, 65536)
	for _, want := range []int{limit, 64} {
		if err := ours.SetReadDeadline(time.Now().Add(replyWait)); err != nil {
			t.Fatal(err)
		}
		n, err := ours.Read(buf)
		if err != nil {
			t.Fatalf("reading the %d-byte frame: %v", want, err)
		}
		if n != want {
			t.Fatalf("the tap got a %d-byte frame, want %d", n, want)
		}
	}
	if err := ours.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := ours.Read(buf); err == nil {
		t.Fatalf("the tap got another %d-byte frame after the last one", n)
	}
	if got := c.dropped.Load(); got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}
}

// joinTap joins a tap member to n and returns the guest's side of it, with the
// ARP answering a real guest does.
func joinTap(t *testing.T, n *Network) *member {
	t.Helper()
	gw, ours := datagramPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = n.AcceptTap(ctx, gw) }()

	m := &member{
		conn:   newTapConn(ours),
		frames: make(chan []byte, 64),
		mac:    mustMAC(t, testGuestMA),
		ip:     net.ParseIP(testGuestIP).To4(),
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := ours.Read(buf)
			if err != nil {
				return
			}
			frame := append([]byte(nil), buf[:n]...)
			if reply := m.arpReplyTo(frame); reply != nil {
				go func() { _, _ = ours.Write(reply) }()
				continue
			}
			select {
			case m.frames <- frame:
			default:
			}
		}
	}()
	t.Cleanup(cancel)
	awaitMembers(t, n, 1)
	return m
}

// A tap member is held to the same egress rules as any other: it holds a real
// conversation with a destination the rule admits and gets a reset from one it
// does not, so a change that routed taps around the filter fails here.
func TestTapMemberIsFilteredByEgressRules(t *testing.T) {
	host := hostIPv4(t)
	server := newEchoServer(t, host)
	policy := mustPolicy(t, "deny", []string{"cidr=" + host + "/32"}, nil)
	n, err := newTestNetwork(t, Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		Egress:            policy,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	m := joinTap(t, n)

	allowed := newTCPClient(m, host, server.port(), 40011)
	if !allowed.connect(t) {
		t.Fatal("the allowed destination refused a tap member")
	}
	if got := allowed.say(t, "ping"); got != "ping" {
		t.Fatalf("echo returned %q, want %q", got, "ping")
	}

	blocked := newTCPClient(m, "203.0.113.1", 80, 40012)
	if blocked.connect(t) {
		t.Fatal("a tap member completed a handshake with a destination outside the allow rule")
	}
	if got := server.accepted.Load(); got != 1 {
		t.Fatalf("the server accepted %d connections, want 1", got)
	}
}
