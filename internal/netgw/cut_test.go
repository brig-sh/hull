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

package netgw

import (
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// quiet is how long a test listens for a frame that must not arrive.
const quiet = 500 * time.Millisecond

func cutNetwork(t *testing.T, cfg Config) *Network {
	t.Helper()
	cfg.MTU, cfg.Subnet, cfg.GatewayIP, cfg.GatewayMacAddress = 1500, testSubnet, testGatewayIP, testGatewayMA
	n, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(n.Close)
	return n
}

func mustCut(t *testing.T, n *Network) {
	t.Helper()
	if err := n.Cut(); err != nil {
		t.Fatalf("Cut: %v", err)
	}
}

func drain(m *member) {
	for {
		select {
		case <-m.frames:
		default:
			return
		}
	}
}

func expectNoFrame(t *testing.T, m *member) {
	t.Helper()
	select {
	case frame := <-m.frames:
		t.Fatalf("a frame passed a cut: %x", frame)
	case <-time.After(quiet):
	}
}

// The flow is open on a gateway with no egress policy, which no swap could
// close.
func TestCutClosesAnEstablishedFlow(t *testing.T) {
	host := hostIPv4(t)
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	received, ended := make(chan string, 1), make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil {
			ended <- err
			return
		}
		received <- string(buf)
		_, err = conn.Read(buf)
		ended <- err
	}()

	n := cutNetwork(t, Config{})
	m := join(t, n)
	client := newTCPClient(m, host, uint16(ln.Addr().(*net.TCPAddr).Port), 40201)
	if !client.connect(t) {
		t.Fatal("the connection was refused")
	}
	client.m.send(t, client.segment(t, header.TCPFlagPsh|header.TCPFlagAck, []byte("ping")))
	select {
	case <-received:
	case <-time.After(replyWait):
		t.Fatal("the server never heard the guest")
	}

	mustCut(t, n)
	select {
	case err := <-ended:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("the server read %v, want EOF", err)
		}
	case <-time.After(replyWait):
		t.Fatal("the cut left the flow open")
	}
}

func TestCutClosesADivertedFlow(t *testing.T) {
	owner := newSocketOwner(t)
	n, _ := divertNetwork(t, nil, nil, testDst4+":443="+owner.path)
	m := join(t, n)
	client := newTCPClient(m, testDst4, 443, 40202)
	if !client.connect(t) {
		t.Fatal("the diverted connection was refused")
	}
	got := owner.next(t)

	mustCut(t, n)
	_ = got.conn.SetReadDeadline(time.Now().Add(replyWait))
	if rest, err := io.ReadAll(got.r); err != nil || len(rest) != 0 {
		t.Fatalf("the socket read %q, %v; want EOF", rest, err)
	}

	// Nothing new is handed to the socket while cut.
	m.send(t, tcpSYN4(t, m, testDst4, 443))
	owner.expectNone(t)
}

func TestCutPassesNoDNS(t *testing.T) {
	res := newFakeResolver(map[string][]net.IPAddr{"api.example.com": v4addrs("192.0.2.10")})
	n := cutNetwork(t, Config{resolve: res})
	m := join(t, n)
	m.send(t, dnsQueryFrame(t, m, "api.example.com", dns.TypeA))
	dnsReply(t, m)
	<-res.asked

	mustCut(t, n)
	drain(m)
	m.send(t, dnsQueryFrame(t, m, "api.example.com", dns.TypeA))
	expectNoFrame(t, m)
	select {
	case name := <-res.asked:
		t.Fatalf("a query for %s reached the resolver", name)
	default:
	}

	n.Restore()
	m.send(t, dnsQueryFrame(t, m, "api.example.com", dns.TypeA))
	dnsReply(t, m)
}

func TestCutPassesNoUDP(t *testing.T) {
	host := hostIPv4(t)
	server, err := net.ListenPacket("udp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	port := uint16(server.LocalAddr().(*net.UDPAddr).Port)
	read := func(wait time.Duration) error {
		_ = server.SetReadDeadline(time.Now().Add(wait))
		_, _, err := server.ReadFrom(make([]byte, 64))
		return err
	}

	n := cutNetwork(t, Config{})
	m := join(t, n)
	m.send(t, udpDatagram4(t, m, host, port))
	if err := read(replyWait); err != nil {
		t.Fatalf("the datagram did not arrive before the cut: %v", err)
	}

	mustCut(t, n)
	m.send(t, udpDatagram4(t, m, host, port))
	if err := read(quiet); err == nil {
		t.Fatal("a datagram arrived while cut")
	}
}

func TestCutPassesNothingOnAPublishedPort(t *testing.T) {
	n := cutNetwork(t, Config{})
	m := join(t, n)
	// Speaks first, so the switch and the stack both know the guest.
	m.send(t, arpRequest(t, m, net.ParseIP(testGatewayIP)))
	m.await(t, "the ARP reply", func([]byte) bool { return true })

	installed, _ := exposeFresh(t, n,
		Forward{Protocol: "tcp", Local: "127.0.0.1", Remote: testGuestIP + ":80"},
		Forward{Protocol: "udp", Local: "127.0.0.1", Remote: testGuestIP + ":80"})
	dialBoth := func() {
		t.Helper()
		conn, err := net.Dial("tcp", installed[0].Local)
		if err != nil {
			t.Fatalf("dial the published port: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		udp, err := net.Dial("udp", installed[1].Local)
		if err != nil {
			t.Fatalf("dial the published udp port: %v", err)
		}
		t.Cleanup(func() { _ = udp.Close() })
		if _, err := udp.Write([]byte("ping")); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	ipProtocol := func(want uint8) func([]byte) bool {
		return func(frame []byte) bool {
			return header.Ethernet(frame).Type() == header.IPv4ProtocolNumber &&
				header.IPv4(frame[header.EthernetMinimumSize:]).Protocol() == want
		}
	}

	// Without the cut both reach the guest.
	dialBoth()
	seen := map[uint8]bool{}
	m.await(t, "a SYN and a datagram", func(frame []byte) bool {
		for _, p := range []uint8{uint8(header.TCPProtocolNumber), uint8(header.UDPProtocolNumber)} {
			if ipProtocol(p)(frame) {
				seen[p] = true
			}
		}
		return len(seen) == 2
	})

	mustCut(t, n)
	drain(m)
	dialBoth()
	// Longer than the first SYN retransmission.
	select {
	case frame := <-m.frames:
		t.Fatalf("a frame passed a cut: %x", frame)
	case <-time.After(1500 * time.Millisecond):
	}
}

// isARP matches an ARP packet of the given operation sent by from.
func isARP(op header.ARPOp, from tcpip.LinkAddress) func([]byte) bool {
	return func(frame []byte) bool {
		eth := header.Ethernet(frame)
		return eth.Type() == header.ARPProtocolNumber && eth.SourceAddress() == from &&
			header.ARP(frame[header.EthernetMinimumSize:]).Op() == op
	}
}

// Guest to guest frames never reach the stack, and ICMP is answered by it.
func TestCutPassesNoFrameBetweenGuestsOrToThePing(t *testing.T) {
	n := cutNetwork(t, Config{})
	sender := joinAs(t, n, testGuestMA, testGuestIP)
	peerMAC := "5a:94:ef:e4:0c:ef"
	peer := joinAs(t, n, peerMAC, "10.87.0.3")
	// The switch attaches a member in the background and sends a broadcast
	// only to those attached. An answer to a member's own request shows it is
	// attached, so both are asked for one before a broadcast is expected.
	ask := func(m *member) {
		t.Helper()
		m.send(t, arpRequest(t, m, net.ParseIP(testGatewayIP)))
		m.await(t, "an ARP reply", isARP(header.ARPReply, mustMAC(t, testGatewayMA)))
	}
	ask(peer)
	ask(sender)
	peer.await(t, "the sender's broadcast", isARP(header.ARPRequest, sender.mac))
	ask(peer)
	sender.await(t, "the peer's broadcast", isARP(header.ARPRequest, peer.mac))

	mustCut(t, n)
	unicast := tcpSYN4(t, sender, "10.87.0.3", 8080)
	copy(unicast[0:6], mustMAC(t, peerMAC))
	sender.send(t, unicast)
	sender.send(t, arpRequest(t, sender, net.ParseIP("10.87.0.3"))) // broadcast
	sender.send(t, icmpEcho4(t, sender, testDst4))
	expectNoFrame(t, peer)
	expectNoFrame(t, sender)
}

// pipeDial is a dial that waits for the test, and then succeeds.
func pipeDial(entered chan<- struct{}, proceed <-chan struct{}, far chan<- net.Conn) dialFunc {
	return func(string, string) (net.Conn, error) {
		entered <- struct{}{}
		<-proceed
		near, other := net.Pipe()
		far <- other
		return near, nil
	}
}

// A dial in progress when the cut starts does not get through, whether the
// cut is still in force when it returns or not.
func TestCutRefusesADialThatRacesIt(t *testing.T) {
	for name, restore := range map[string]bool{"still cut": false, "restored": true} {
		t.Run(name, func(t *testing.T) {
			entered, proceed, far := make(chan struct{}, 1), make(chan struct{}), make(chan net.Conn, 1)
			n := cutNetwork(t, Config{dial: pipeDial(entered, proceed, far)})
			m := join(t, n)
			m.send(t, tcpSYN4(t, m, testDst4, 443))
			select {
			case <-entered:
			case <-time.After(replyWait):
				t.Fatal("the forwarder never dialed")
			}
			mustCut(t, n)
			if restore {
				n.Restore()
			}
			close(proceed)
			conn := <-far
			_ = conn.SetReadDeadline(time.Now().Add(replyWait))
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("the host side read %v, want EOF", err)
			}
		})
	}
}

// The host side is connected and the guest has not finished its handshake, so
// no flow is admitted yet.
func TestCutClosesTheHostSideOfAPendingHandshake(t *testing.T) {
	far := make(chan net.Conn, 1)
	n := cutNetwork(t, Config{dial: func(string, string) (net.Conn, error) {
		near, other := net.Pipe()
		far <- other
		return near, nil
	}})
	m := join(t, n)
	client := newTCPClient(m, testDst4, 443, 40203)
	m.send(t, client.segment(t, header.TCPFlagSyn, nil))
	// The SYN-ACK is never acknowledged. It is sent once the gateway holds
	// the host connection.
	if seg, _ := client.receive(t, "a SYN-ACK"); seg.Flags() != header.TCPFlagSyn|header.TCPFlagAck {
		t.Fatalf("expected a SYN-ACK, got flags %v", seg.Flags())
	}
	conn := <-far

	mustCut(t, n)
	_ = conn.SetReadDeadline(time.Now().Add(replyWait))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("the host side read %v, want EOF", err)
	}
}

// closeSignal reports when the gateway closes a connection it dialed.
type closeSignal struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeSignal) Close() error {
	defer c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// The restore is what shows the flow is gone: while cut, its frames would be
// dropped even if it were still open.
func TestCutClosesAnOpenUDPFlow(t *testing.T) {
	host := hostIPv4(t)
	server, err := net.ListenPacket("udp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	port := uint16(server.LocalAddr().(*net.UDPAddr).Port)
	dialed := make(chan *closeSignal, 1)
	n := cutNetwork(t, Config{dial: func(network, address string) (net.Conn, error) {
		conn, err := net.Dial(network, address)
		if err != nil {
			return nil, err
		}
		c := &closeSignal{Conn: conn, closed: make(chan struct{})}
		dialed <- c
		return c, nil
	}})
	m := join(t, n)

	// The flow carries a datagram each way before the cut.
	m.send(t, udpDatagram4(t, m, host, port))
	_ = server.SetReadDeadline(time.Now().Add(replyWait))
	_, gatewayAddr, err := server.ReadFrom(make([]byte, 64))
	if err != nil {
		t.Fatalf("the datagram did not arrive: %v", err)
	}
	reply := func() {
		t.Helper()
		if _, err := server.WriteTo([]byte("pong"), gatewayAddr); err != nil {
			t.Fatalf("reply: %v", err)
		}
	}
	reply()
	m.await(t, "the reply", func(frame []byte) bool {
		return header.Ethernet(frame).Type() == header.IPv4ProtocolNumber
	})
	flow := <-dialed

	mustCut(t, n)
	select {
	case <-flow.closed:
	case <-time.After(replyWait):
		t.Fatal("the cut left the flow open")
	}
	drain(m)
	m.send(t, udpDatagram4(t, m, host, port))
	_ = server.SetReadDeadline(time.Now().Add(quiet))
	if _, _, err := server.ReadFrom(make([]byte, 64)); err == nil {
		t.Fatal("a datagram arrived while cut")
	}

	n.Restore()
	reply()
	expectNoFrame(t, m)
}

// hookClock runs hook on the next reading of the time.
type hookClock struct {
	clock
	hook atomic.Pointer[func()]
}

func (c *hookClock) Now() time.Time {
	if f := c.hook.Swap(nil); f != nil {
		(*f)()
	}
	return c.clock.Now()
}

// A cut and restore that pass between a UDP flow's ticket and its admission
// refuse it, so that the next datagram opens a flow that can dial.
func TestCutRefusesAUDPFlowItPassedBeforeAdmission(t *testing.T) {
	host := hostIPv4(t)
	server, err := net.ListenPacket("udp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	port := uint16(server.LocalAddr().(*net.UDPAddr).Port)

	c := &hookClock{clock: newFakeClock()}
	n := cutNetwork(t, Config{Egress: mustPolicy(t, "deny", nil, nil), clock: c})
	t.Cleanup(n.RevertEgress)
	// The forwarder reads the time to check a swap's deadline, after taking
	// its ticket and before admitting the flow.
	if err := n.SwapEgress("allow", nil, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	passed := make(chan error, 1)
	pass := func() {
		err := n.Cut()
		n.Restore()
		passed <- err
	}
	c.hook.Store(&pass)

	m := join(t, n)
	m.send(t, udpDatagram4(t, m, host, port))
	select {
	case err := <-passed:
		if err != nil {
			t.Fatalf("Cut: %v", err)
		}
	case <-time.After(replyWait):
		t.Fatal("the forwarder never checked the deadline")
	}
	// The same flow again.
	m.send(t, udpDatagram4(t, m, host, port))
	_ = server.SetReadDeadline(time.Now().Add(replyWait))
	if _, _, err := server.ReadFrom(make([]byte, 64)); err != nil {
		t.Fatalf("the flow was left unable to dial: %v", err)
	}
}

func TestCutRefusesAdmission(t *testing.T) {
	e := newEgressState(nil, newFakeClock(), newFakeResolver(nil), 0)
	ticket := e.cutTicket()
	if err := e.setCut(); err != nil {
		t.Fatalf("setCut: %v", err)
	}
	if _, ok := e.admit(swapGuest, swapBaseDst, func() {}); ok {
		t.Fatal("admitted while cut")
	}
	if _, ok := e.hold(e.cutTicket(), func() error { return nil }); ok {
		t.Fatal("held while cut")
	}
	e.restore()
	if _, ok := e.hold(ticket, func() error { return nil }); ok {
		t.Fatal("held a dial a cut passed")
	}
	if _, ok := e.admitSince(ticket, swapGuest, swapBaseDst, func() {}); ok {
		t.Fatal("admitted a flow a cut passed")
	}
}

// Run with -race: no flow admitted around a cut is left open.
func TestCutLeavesNoFlowOpenUnderConcurrentAdmits(t *testing.T) {
	e := newEgressState(nil, newFakeClock(), newFakeResolver(nil), 0)
	var admitted, closed atomic.Int64
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 500 {
				if _, ok := e.admit(swapGuest, swapBaseDst, func() { closed.Add(1) }); ok {
					admitted.Add(1)
				}
			}
		}()
	}
	if err := e.setCut(); err != nil {
		t.Fatalf("setCut: %v", err)
	}
	for range 8 {
		<-done
	}
	if admitted.Load() != closed.Load() {
		t.Fatalf("admitted %d flows and closed %d", admitted.Load(), closed.Load())
	}
}

func TestCutStaysSetWhenClosingFails(t *testing.T) {
	n := cutNetwork(t, Config{})
	broken := errors.New("cannot close")
	if _, ok := n.egress.hold(n.egress.cutTicket(), func() error { return broken }); !ok {
		t.Fatal("hold refused")
	}
	if err := n.Cut(); !errors.Is(err, broken) {
		t.Fatalf("Cut = %v, want %v", err, broken)
	}
	if !n.IsCut() {
		t.Fatal("a failed cut left the network open")
	}
}

// A swap, its revert and its deadline during a cut change the policy as they
// would otherwise, and leave the cut.
func TestEgressSwapsDoNotLiftACut(t *testing.T) {
	c := newFakeClock()
	base := mustPolicy(t, "deny", nil, nil)
	n := cutNetwork(t, Config{Egress: base, clock: c, dial: func(string, string) (net.Conn, error) {
		t.Error("dialed while cut")
		return nil, errors.New("no")
	}})
	t.Cleanup(n.RevertEgress)
	m := join(t, n)
	mustCut(t, n)

	check := func(after string) {
		t.Helper()
		if !n.IsCut() {
			t.Fatalf("%s lifted the cut", after)
		}
		if _, ok := n.egress.admit(swapGuest, swapWideDst, func() {}); ok {
			t.Fatalf("%s let a flow through a cut", after)
		}
		m.send(t, tcpSYN4(t, m, testDst4, 443))
		expectNoFrame(t, m)
	}
	swap := func() {
		t.Helper()
		if err := n.SwapEgress("allow", nil, nil, c.Now().Add(time.Minute)); err != nil {
			t.Fatalf("SwapEgress: %v", err)
		}
	}
	swap()
	check("a swap")
	n.RevertEgress()
	check("a revert")
	swap()
	c.Advance(time.Minute)
	check("a deadline")

	// The swap that expired during the cut stays expired.
	n.Restore()
	if n.egress.inForce() != base {
		t.Fatal("the base is not in force after the restore")
	}
}

func TestRestoreLeavesThePolicyAndPins(t *testing.T) {
	base := mustPolicy(t, "deny", []string{"host=api.example.com"}, nil)
	n := cutNetwork(t, Config{Egress: base})
	base.pinAnswer(swapGuest, "api.example.com", []netip.Addr{swapBaseDst}, false, time.Now().Add(time.Minute))
	pins := func() map[netip.Addr]time.Time {
		base.mu.Lock()
		defer base.mu.Unlock()
		return maps.Clone(base.pins[swapGuest].allow)
	}
	before := pins()

	// A second cut and a restore when not cut change nothing.
	n.Restore()
	if n.IsCut() {
		t.Fatal("a restore when not cut cut the network")
	}
	mustCut(t, n)
	mustCut(t, n)
	n.Restore()
	if n.IsCut() {
		t.Fatal("one restore did not undo two cuts")
	}
	n.Restore()

	if n.egress.inForce() != base || !reflect.DeepEqual(before, pins()) {
		t.Fatal("the cut changed the policy or its pins")
	}
}

// A gateway started cut passes not even the first packet, and can be restored.
func TestStartingCutDropsTheFirstPacket(t *testing.T) {
	dials := make(chan string, 1)
	n := cutNetwork(t, Config{Cut: true, dial: func(_, address string) (net.Conn, error) {
		dials <- address
		return nil, errors.New("no")
	}})
	m := join(t, n)
	m.send(t, tcpSYN4(t, m, testDst4, 443))
	select {
	case address := <-dials:
		t.Fatalf("dialed %s", address)
	case <-time.After(quiet):
	}
	expectNoFrame(t, m)

	n.Restore()
	m.send(t, tcpSYN4(t, m, testDst4, 443))
	select {
	case got := <-dials:
		if got != net.JoinHostPort(testDst4, strconv.Itoa(443)) {
			t.Fatalf("dialed %s", got)
		}
	case <-time.After(replyWait):
		t.Fatal("nothing was dialed after the restore")
	}
}

// Frames queued for a member before a cut are not written after it.
func TestMemberConnDropsQueuedFramesOnceCut(t *testing.T) {
	ours, theirs := net.Pipe()
	var cut atomic.Bool
	c := newMemberConn(theirs, 0, &cut)
	t.Cleanup(func() { _ = c.Close(); _ = ours.Close() })

	// The pipe holds nothing, so the writer blocks on the first frame.
	for _, frame := range []string{"one", "two"} {
		_, _ = c.Write([]byte(frame))
	}
	buf := make([]byte, 1)
	if _, err := ours.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	cut.Store(true)

	// The frame under way is finished, and the queued one is not written.
	rest := make([]byte, 2)
	if _, err := io.ReadFull(ours, rest); err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = ours.SetReadDeadline(time.Now().Add(quiet))
	if n, err := ours.Read(rest); err == nil {
		t.Fatalf("read %q after the cut", rest[:n])
	}
}
