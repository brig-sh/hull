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
	broken.awaitWrite(t)

	// The gateway still answers.
	peer.send(t, arpRequest(t, peer, net.ParseIP(testGatewayIP)))
	peer.await(t, "an ARP reply after the broken member's frames", func(frame []byte) bool {
		return len(frame) >= header.EthernetMinimumSize+header.ARPSize &&
			header.Ethernet(frame).Type() == header.ARPProtocolNumber &&
			header.ARP(frame[header.EthernetMinimumSize:]).Op() == header.ARPReply
	})

	select {
	case <-broken.closed:
	default:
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

// ENOBUFS means the socket is full, not broken: the switch retries the same
// frame, so it has to reach the switch unchanged.
func TestMemberConnPassesENOBUFSThrough(t *testing.T) {
	c := &memberConn{Conn: &errConn{err: syscall.ENOBUFS}}
	if _, err := c.Write([]byte("frame")); !errors.Is(err, syscall.ENOBUFS) {
		t.Fatalf("Write returned %v, want ENOBUFS", err)
	}
	if c.Conn.(*errConn).closed {
		t.Fatal("a full socket was closed")
	}
}

type errConn struct {
	net.Conn
	err    error
	closed bool
}

func (c *errConn) Write([]byte) (int, error) { return 0, c.err }
func (c *errConn) Close() error              { c.closed = true; return nil }
