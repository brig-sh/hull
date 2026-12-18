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
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// hasIPv6Loopback reports whether this host can listen on ::1.
func hasIPv6Loopback(t *testing.T) bool {
	t.Helper()
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// A proxy member's port is held on ::1 too, where the host has IPv6, and
// what connects there is closed.
func TestListenProxyGuardsIPv6Loopback(t *testing.T) {
	ln, guard, err := listenProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if guard == nil {
		if hasIPv6Loopback(t) {
			t.Fatal("no guard on a host that listens on ::1")
		}
		t.Skip("no IPv6 loopback")
	}
	defer func() { _ = guard.Close() }()
	if ln.Addr().(*net.TCPAddr).Port != guard.Addr().(*net.TCPAddr).Port {
		t.Fatalf("guard on %s, proxy on %s", guard.Addr(), ln.Addr())
	}
	c, err := net.Dial("tcp", guard.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if n, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatalf("the guard served %d bytes", n)
	}
}

// When the port the kernel picks on 127.0.0.1 is taken on ::1, listenProxy
// gives it back and takes another. The ::1 port is held by a real listener,
// so the error is the one this system's socket layer returns for a taken
// address, WSAEADDRINUSE on Windows.
func TestListenProxyRetriesATakenIPv6Port(t *testing.T) {
	if !hasIPv6Loopback(t) {
		t.Skip("no IPv6 loopback")
	}
	// A port free on 127.0.0.1 whose ::1 side another listener holds.
	var squat net.Listener
	var port int
	for range 16 {
		l, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		if v4, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p))); err == nil {
			_ = v4.Close()
			squat, port = l, p
			break
		}
		_ = l.Close()
	}
	if squat == nil {
		t.Fatal("found no port free on 127.0.0.1 and held on ::1")
	}
	defer func() { _ = squat.Close() }()

	first := true
	var given net.Listener
	listen := func(network, address string) (net.Listener, error) {
		if address == "127.0.0.1:0" && first {
			first = false
			l, err := net.Listen(network, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			given = l
			return l, err
		}
		return net.Listen(network, address)
	}
	ln, guard, err := listenProxyWith(listen)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if guard == nil {
		t.Fatal("no guard after a retry")
	}
	defer func() { _ = guard.Close() }()
	got := ln.Addr().(*net.TCPAddr).Port
	if first || got == port || guard.Addr().(*net.TCPAddr).Port != got {
		t.Fatalf("proxy on %s, guard on %s; the taken port was %d", ln.Addr(), guard.Addr(), port)
	}
	// The listener on the taken port was given back.
	again, err := net.Listen("tcp", given.Addr().String())
	if err != nil {
		t.Fatalf("the listener on the taken port is still open: %v", err)
	}
	_ = again.Close()
}

// fakeListener is a listener on a port that only records its close.
type fakeListener struct {
	port   int
	closed bool
}

func (f *fakeListener) Accept() (net.Conn, error) { return nil, errors.New("fake") }
func (f *fakeListener) Close() error              { f.closed = true; return nil }
func (f *fakeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: f.port}
}

// listenErr is the error net.Listen returns for a bind that failed with
// errno.
func listenErr(errno error) error {
	return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
}

// Only "in use" retries and only "no IPv6 loopback" goes without a guard.
// Any other error from ::1, such as running out of descriptors, fails the
// join, so a port is never handed out unguarded on a host that has ::1.
func TestListenProxyIPv6Errors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantGuard bool
		wantErr   string
		wantTries int
	}{
		{"in use every time", listenErr(errAddrInUse), false, "no loopback port is free", proxyPortTries},
		{"no IPv6", listenErr(errsNoIPv6Loopback[0]), false, "", 1},
		{"no ::1", listenErr(errsNoIPv6Loopback[1]), false, "", 1},
		{"out of descriptors", listenErr(syscall.EMFILE), false, "on ::1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var given []*fakeListener
			listen := func(_, address string) (net.Listener, error) {
				if strings.HasPrefix(address, "127.0.0.1:") {
					l := &fakeListener{port: 40000 + len(given)}
					given = append(given, l)
					return l, nil
				}
				return nil, tc.err
			}
			ln, guard, err := listenProxyWith(listen)
			if guard != nil {
				t.Errorf("a guard from a failing listen: %v", guard)
			}
			if len(given) != tc.wantTries {
				t.Errorf("tried %d ports, want %d", len(given), tc.wantTries)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || ln != nil {
					t.Fatalf("listenProxy = %v, %v; want an error with %q", ln, err, tc.wantErr)
				}
				for _, l := range given {
					if !l.closed {
						t.Errorf("the listener on %d was left open", l.port)
					}
				}
				return
			}
			if err != nil || ln != given[0] || given[0].closed {
				t.Fatalf("listenProxy = %v, %v; want the open listener on %d", ln, err, given[0].port)
			}
		})
	}
}
