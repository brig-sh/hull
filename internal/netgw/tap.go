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
	"net"
	"os"
	"time"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// tapTransport is the Member.Transport of a tap device.
const tapTransport = "tap"

// AcceptTap serves a tap device's descriptor as a member until a read on it
// fails or ctx is done. hull's OCI hook on Linux creates the tap in a process
// instance's network namespace and hands it over the control socket.
//
// A tap opened with IFF_NO_PI delivers one whole Ethernet frame per read and
// takes one per write, which is the vfkit framing, so the switch serves it as
// a vfkit member: its reader takes a frame of up to 128 KiB per read.
//
// The descriptor must be non-blocking before the caller wraps it in os.NewFile.
// Only then is the File pollable, so that closing it ends a pending read; a
// blocking one would hold the member's reader in the kernel after ctx is done.
//
// AcceptTap owns f: it closes it when ctx is done and before it returns. The
// member ends when a read fails, which the kernel does for a tap whose device
// was deleted or whose network namespace died.
func (n *Network) AcceptTap(ctx context.Context, f *os.File) error {
	conn := newTapConn(f)
	defer func() { _ = conn.Close() }()
	// The switch checks ctx only between frames, and waits for the next one
	// in a read on f. Closing f makes that read fail.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	defer n.forgetDeparted()
	id := n.members.add(tapTransport)
	defer n.members.remove(id)
	// See memberConn for why the switch never writes to the member itself.
	return n.networkSwitch.Accept(ctx, newMemberConn(conn, n.maxMemberFrame), gvntypes.VfkitProtocol)
}

// tapConn is a tap device's descriptor as a net.Conn, which is what the
// switch takes. Reads, writes and deadlines go to the file.
type tapConn struct {
	f *os.File
}

func newTapConn(f *os.File) *tapConn {
	return &tapConn{f: f}
}

// Read returns the next frame of at least an Ethernet header. A shorter read
// is dropped: the switch of gvisor-tap-vsock v0.8.9 reads a frame's MACs
// without checking its length, and does it holding the lock that its
// disconnect takes, so a runt would panic there and wedge the switch for
// every member. A tap delivers none, but the gateway does not count on it.
func (c *tapConn) Read(b []byte) (int, error) {
	for {
		n, err := c.f.Read(b)
		if err != nil || n >= header.EthernetMinimumSize {
			return n, err
		}
	}
}

func (c *tapConn) Write(b []byte) (int, error)        { return c.f.Write(b) }
func (c *tapConn) Close() error                       { return c.f.Close() }
func (c *tapConn) LocalAddr() net.Addr                { return tapAddr(c.f.Name()) }
func (c *tapConn) RemoteAddr() net.Addr               { return tapAddr(c.f.Name()) }
func (c *tapConn) SetDeadline(t time.Time) error      { return c.f.SetDeadline(t) }
func (c *tapConn) SetReadDeadline(t time.Time) error  { return c.f.SetReadDeadline(t) }
func (c *tapConn) SetWriteDeadline(t time.Time) error { return c.f.SetWriteDeadline(t) }

// tapAddr names a tap member's end of the link, for the switch's log.
type tapAddr string

func (a tapAddr) Network() string { return tapTransport }
func (a tapAddr) String() string  { return string(a) }
