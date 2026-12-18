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

//go:build darwin || linux || windows

package main

import (
	"net"
	"testing"
	"time"
)

// The proxy member's listener lives as long as the instance holds the
// connection: it keeps answering after a while, not only for the request
// that came first.
func TestProxyMemberListenerLivesWithTheConnection(t *testing.T) {
	sock := proxyTestControlSocket(t, proxyTestNetwork(t))
	upstream := proxyTestUpstream(t)
	conn, addr, err := joinGatewayProxy(sock, "proc-long")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	for i := range 3 {
		if got, err := connectThrough(addr, upstream); err != nil || got != upstreamGreeting {
			t.Fatalf("CONNECT %d through the proxy read %q, %v", i, got, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// watchProxyMember tells the holder when the gateway ends the member, and
// says nothing when the holder leaves it.
func TestWatchProxyMember(t *testing.T) {
	vn := proxyTestNetwork(t)
	sock, stop := proxyTestGateway(t, vn)

	conn, addr, err := joinGatewayProxy(sock, "proc-watched")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	lost := make(chan struct{})
	leave := watchProxyMember(conn, func() { close(lost) })
	defer leave()
	select {
	case <-lost:
		t.Fatal("lost while the gateway runs")
	case <-time.After(200 * time.Millisecond):
	}
	stop()
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway's end was not reported")
	}
	// The listener went with the member.
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Errorf("the proxy %s still listens after the gateway ended", addr)
	}

	sock2, _ := proxyTestGateway(t, vn)
	conn2, _, err := joinGatewayProxy(sock2, "proc-leaving-watch")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	called := make(chan struct{}, 1)
	leave2 := watchProxyMember(conn2, func() { called <- struct{}{} })
	leave2()
	select {
	case <-called:
		t.Fatal("leaving the member was reported as the gateway's end")
	case <-time.After(300 * time.Millisecond):
	}
	awaitProxyMembers(t, vn, "proc-leaving-watch", 0, 5*time.Second)
}
