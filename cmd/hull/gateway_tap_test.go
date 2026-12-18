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

package main

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/netgw"

	"golang.org/x/sys/unix"
)

func tapTestNetwork(t *testing.T) *netgw.Network {
	t.Helper()
	vn, err := netgw.New(netgw.Config{
		MTU:               1500,
		Subnet:            "10.87.0.0/24",
		GatewayIP:         "10.87.0.1",
		GatewayMacAddress: "5a:94:ef:e4:0c:dd",
	})
	if err != nil {
		t.Fatalf("netgw.New: %v", err)
	}
	return vn
}

// unixConnPair returns both ends of a socketpair of the given type as
// *net.UnixConn.
func unixConnPair(t *testing.T, typ int) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, typ, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	conns := make([]*net.UnixConn, 2)
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "pair")
		c, err := net.FileConn(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("FileConn: %v", err)
		}
		conns[i] = c.(*net.UnixConn)
		t.Cleanup(func() { _ = c.Close() })
	}
	return conns[0], conns[1]
}

// startMember runs handleGatewayMember on one end of a control socketpair,
// sends it f over the other end the way vz-runner and the OCI hook do, and
// returns that end and a channel closed when handleGatewayMember returns.
func startMember(t *testing.T, ctx context.Context, vn *netgw.Network, f *os.File) (*net.UnixConn, <-chan struct{}) {
	t.Helper()
	gatewayEnd, memberEnd := unixConnPair(t, unix.SOCK_STREAM)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleGatewayMember(ctx, vn, gatewayEnd)
	}()
	if _, _, err := memberEnd.WriteMsgUnix([]byte{0}, unix.UnixRights(int(f.Fd())), nil); err != nil {
		t.Fatalf("send member fd: %v", err)
	}
	return memberEnd, done
}

// awaitMemberCount waits until vn lists want members.
func awaitMemberCount(t *testing.T, vn *netgw.Network, want int, within time.Duration) []netgw.Member {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got := vn.Members()
		if len(got) == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway lists %d members, want %d: %+v", len(got), want, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A descriptor that is not a socket is a tap device sent by the OCI hook,
// which exits as soon as it has sent it. The member outlives the control
// connection and ends when a read on the descriptor fails.
func TestGatewayMemberServesANonSocketFd(t *testing.T) {
	vn := tapTestNetwork(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	control, done := startMember(t, ctx, vn, r)
	_ = control.Close()

	members := awaitMemberCount(t, vn, 1, 10*time.Second)
	if members[0].Transport != "tap" {
		t.Fatalf("member transport = %q, want tap", members[0].Transport)
	}
	// The closed control connection must not end the member.
	time.Sleep(200 * time.Millisecond)
	if got := vn.Members(); len(got) != 1 || got[0].Transport != "tap" {
		t.Fatalf("after the control connection closed the gateway lists %+v, want the tap member", got)
	}

	// The descriptor's reads fail once nothing can write to it.
	_ = w.Close()
	awaitMemberCount(t, vn, 0, 2*time.Second)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handleGatewayMember did not return after the tap member ended")
	}
}

// A socket keeps today's behaviour: it is served as a vfkit member, not as a
// tap.
func TestGatewayMemberStillServesADatagramSocket(t *testing.T) {
	vn := tapTestNetwork(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	ours := os.NewFile(uintptr(fds[0]), "vm-port-peer")
	theirs := os.NewFile(uintptr(fds[1]), "vm-port")
	defer func() { _ = ours.Close() }()

	_, _ = startMember(t, ctx, vn, theirs)
	_ = theirs.Close()

	members := awaitMemberCount(t, vn, 1, 10*time.Second)
	if members[0].Transport != "vfkit" {
		t.Fatalf("member transport = %q, want vfkit", members[0].Transport)
	}
}
