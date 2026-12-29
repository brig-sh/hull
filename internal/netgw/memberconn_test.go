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
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// brokenConn is a member whose connection broke: every write to it fails.
// Its reads return the frames the test hands it, one per read, closed or
// not. That stands in for frames the member's reader took off the socket
// before the connection broke.
type brokenConn struct {
	reads     chan []byte
	wrote     chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	endOnce   sync.Once
}

func newBrokenConn() *brokenConn {
	return &brokenConn{
		reads:  make(chan []byte, 4),
		wrote:  make(chan struct{}, 16),
		closed: make(chan struct{}),
	}
}

func (c *brokenConn) Read(b []byte) (int, error) {
	f, ok := <-c.reads
	if !ok {
		return 0, io.EOF
	}
	return copy(b, f), nil
}

func (c *brokenConn) Write([]byte) (int, error) {
	select {
	case c.wrote <- struct{}{}:
	default:
	}
	return 0, syscall.EPIPE
}

func (c *brokenConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

// end makes the next read fail, which ends the member's reader.
func (c *brokenConn) end() { c.endOnce.Do(func() { close(c.reads) }) }

func (c *brokenConn) LocalAddr() net.Addr { return &net.UnixAddr{Name: "gateway", Net: "unixgram"} }
func (c *brokenConn) RemoteAddr() net.Addr {
	return &net.UnixAddr{Name: "broken-member", Net: "unixgram"}
}
func (c *brokenConn) SetDeadline(time.Time) error      { return nil }
func (c *brokenConn) SetReadDeadline(time.Time) error  { return nil }
func (c *brokenConn) SetWriteDeadline(time.Time) error { return nil }

func (c *brokenConn) awaitWrite(t *testing.T) {
	t.Helper()
	select {
	case <-c.wrote:
	case <-time.After(replyWait):
		t.Fatal("timed out waiting for the gateway to write to the broken member")
	}
}

// frameBetween is an IPv4-typed frame from src to dst that the switch
// forwards without the gateway's stack looking at it.
func frameBetween(src, dst tcpip.LinkAddress) []byte {
	frame := make([]byte, header.EthernetMinimumSize+header.IPv4MinimumSize)
	header.Ethernet(frame).Encode(&header.EthernetFields{SrcAddr: src, DstAddr: dst, Type: header.IPv4ProtocolNumber})
	return frame
}

func isFrameFrom(src, dst tcpip.LinkAddress) func([]byte) bool {
	return func(frame []byte) bool {
		if len(frame) < header.EthernetMinimumSize {
			return false
		}
		eth := header.Ethernet(frame)
		return eth.SourceAddress() == src && eth.DestinationAddress() == dst
	}
}

// awaitLearned waits until the switch has a member for mac.
func awaitLearned(t *testing.T, n *Network, mac tcpip.LinkAddress) {
	t.Helper()
	deadline := time.Now().Add(replyWait)
	for {
		if _, ok := n.networkSwitch.CAM()[mac.String()]; ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the switch did not learn %s", mac)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A write to a member whose connection broke used to make the switch forget
// the member while the member's reader still held a frame. That frame put the
// member's MAC back in the switch with no connection behind it, and the next
// frame to that MAC panicked on a nil connection, ending the gateway for every
// member. The frame must be dropped and the gateway must keep serving.
func TestGatewaySurvivesAFrameToAMemberWhoseWriteFailed(t *testing.T) {
	n := testNetwork(t)
	peer := joinAs(t, n, "5a:94:ef:e4:0c:a1", "10.87.0.3")
	broken := newBrokenConn()
	brokenMAC := mustMAC(t, testGuestMA)

	ctx, cancel := context.WithCancel(context.Background())
	accepted := make(chan error, 1)
	go func() { accepted <- n.AcceptVfkit(ctx, broken) }()
	t.Cleanup(func() {
		cancel()
		broken.end()
	})

	// The switch learns both MACs. A pipe write returns once the switch has
	// read the frame, before it has learned the sender, so wait for that.
	peer.send(t, frameBetween(peer.mac, mustMAC(t, "5a:94:ef:e4:0c:b0")))
	awaitLearned(t, n, peer.mac)
	broken.reads <- frameBetween(brokenMAC, peer.mac)
	peer.await(t, "the broken member's first frame", isFrameFrom(brokenMAC, peer.mac))

	// A frame to the member fails to write.
	peer.send(t, frameBetween(peer.mac, brokenMAC))
	broken.awaitWrite(t)

	// The member's reader hands over a frame it read before the write failed,
	// and the switch learns the member's MAC again.
	broken.reads <- frameBetween(brokenMAC, peer.mac)
	peer.await(t, "the frame the broken member read before", isFrameFrom(brokenMAC, peer.mac))

	// The next frame to that MAC has to be dropped.
	peer.send(t, frameBetween(peer.mac, brokenMAC))

	// The gateway still answers.
	peer.send(t, arpRequest(t, peer, net.ParseIP(testGatewayIP)))
	peer.await(t, "an ARP reply after the broken member's frames", func(frame []byte) bool {
		return len(frame) >= header.EthernetMinimumSize+header.ARPSize &&
			header.Ethernet(frame).Type() == header.ARPProtocolNumber &&
			header.ARP(frame[header.EthernetMinimumSize:]).Op() == header.ARPReply
	})

	select {
	case <-broken.closed:
	case <-time.After(replyWait):
		t.Fatal("the broken member's connection is still open after a write to it failed")
	}

	// The member's reader ends on the closed connection, and Accept returns.
	broken.end()
	select {
	case err := <-accepted:
		if err == nil || !errors.Is(err, io.EOF) {
			t.Fatalf("Accept returned %v, want the reader's EOF", err)
		}
	case <-time.After(replyWait):
		t.Fatal("Accept did not return after the broken member's reader ended")
	}
}

// ENOBUFS means the socket is full, not broken: the writer writes the same
// frame again and keeps the member.
func TestMemberConnRetriesAFullSocket(t *testing.T) {
	inner := &fullConn{full: 3, wrote: make(chan []byte, 1)}
	c := newMemberConn(inner, 0, nil)
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte("frame")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case got := <-inner.wrote:
		if string(got) != "frame" {
			t.Fatalf("wrote %q, want %q", got, "frame")
		}
	case <-time.After(replyWait):
		t.Fatal("the frame never reached a socket that was full three times")
	}
	if inner.isClosed() {
		t.Fatal("a full socket was closed")
	}
}

// A write that takes part of a frame and then answers ENOBUFS has sent those
// bytes. The writer sends the rest, not the whole frame again: on a stream
// protocol the repeat would start with the length prefix and break framing.
func TestMemberConnResumesAPartialWrite(t *testing.T) {
	frames := [][]byte{
		[]byte("\x00\x00\x00\x0bfirst frame"),
		[]byte("\x00\x00\x00\x0csecond frame"),
	}
	var want []byte
	for _, f := range frames {
		want = append(want, f...)
	}
	inner := &partialConn{partial: 7, got: make(chan []byte, 8)}
	c := newMemberConn(inner, 0, nil)
	defer func() { _ = c.Close() }()
	for _, f := range frames {
		if _, err := c.Write(f); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	var got []byte
	deadline := time.After(replyWait)
	for len(got) < len(want) {
		select {
		case b := <-inner.got:
			got = append(got, b...)
		case <-deadline:
			t.Fatalf("the peer got %q, want %q", got, want)
		}
	}
	select {
	case b := <-inner.got:
		got = append(got, b...)
	case <-time.After(50 * time.Millisecond):
	}
	if string(got) != string(want) {
		t.Fatalf("the peer got %q, want each byte once: %q", got, want)
	}
}

// partialConn takes the first partial bytes of its first write and answers
// ENOBUFS, then takes every write whole. got receives what it took.
type partialConn struct {
	net.Conn
	mu      sync.Mutex
	partial int
	done    bool
	got     chan []byte
}

func (c *partialConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.done {
		c.done = true
		c.got <- append([]byte(nil), b[:c.partial]...)
		return c.partial, syscall.ENOBUFS
	}
	c.got <- append([]byte(nil), b...)
	return len(b), nil
}

func (c *partialConn) Close() error { return nil }

// A frame longer than the MTU and its headers is dropped and counted, and
// the frames around it still go out.
func TestMemberConnDropsAnOversizeFrame(t *testing.T) {
	limit := maxMemberFrame(1500)
	inner := &partialConn{done: true, got: make(chan []byte, 4)}
	c := newMemberConn(inner, limit, nil)
	defer func() { _ = c.Close() }()
	for _, size := range []int{limit, limit + 1, 64} {
		if _, err := c.Write(make([]byte, size)); err != nil {
			t.Fatalf("Write of %d bytes: %v", size, err)
		}
	}
	for _, want := range []int{limit, 64} {
		select {
		case b := <-inner.got:
			if len(b) != want {
				t.Fatalf("the peer got a %d-byte frame, want %d", len(b), want)
			}
		case <-time.After(replyWait):
			t.Fatalf("the %d-byte frame never arrived", want)
		}
	}
	if got := c.dropped.Load(); got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}
}

// fullConn answers ENOBUFS to its first full writes, then takes them.
type fullConn struct {
	net.Conn
	mu     sync.Mutex
	full   int
	closed bool
	wrote  chan []byte
}

func (c *fullConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.full > 0 {
		c.full--
		return 0, syscall.ENOBUFS
	}
	c.wrote <- append([]byte(nil), b...)
	return len(b), nil
}

func (c *fullConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fullConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// One member never reads its socket. Another keeps sending broadcasts, which
// the switch forwards to every member. The silent member loses its frames once
// its socket and queue are full, and the gateway keeps taking the other
// member's frames (#174).
func TestMemberThatStopsReadingHoldsTheOthers(t *testing.T) {
	n := testNetwork(t)
	talker := join(t, n)

	// macOS caps a unix socket path at 104 bytes, which t.TempDir() can pass.
	dir, err := os.MkdirTemp("", "gw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "gw.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = n.AcceptQemu(ctx, conn)
	}()
	silent, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	deadline := time.Now().Add(replyWait)
	for len(n.Members()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the silent member never joined")
		}
		time.Sleep(5 * time.Millisecond)
	}

	frame := make([]byte, 1500)
	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: talker.mac,
		DstAddr: header.EthernetBroadcastAddress,
		Type:    header.IPv4ProtocolNumber,
	})
	// Without the queue a write blocks for good once the silent member is
	// full. Under -race on a busy runner one write can take seconds, so the
	// deadline is the package-wide replyWait rather than anything tighter.
	for i := 0; i < 2000; i++ {
		_ = talker.conn.SetWriteDeadline(time.Now().Add(replyWait))
		if _, err := talker.conn.Write(frame); err != nil {
			t.Fatalf("the gateway stopped taking the talker's frames after %d broadcasts (%d bytes): %v",
				i, i*len(frame), err)
		}
	}

	// The gateway still answers the talker.
	talker.send(t, arpRequest(t, talker, net.ParseIP(testGatewayIP)))
	talker.await(t, "an ARP reply while a member is not reading", func(frame []byte) bool {
		return len(frame) >= header.EthernetMinimumSize+header.ARPSize &&
			header.Ethernet(frame).Type() == header.ARPProtocolNumber &&
			header.ARP(frame[header.EthernetMinimumSize:]).Op() == header.ARPReply
	})
}
