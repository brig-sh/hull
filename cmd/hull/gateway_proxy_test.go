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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/brig-sh/hull/internal/netgw"
)

// upstreamGreeting is what proxyTestUpstream writes to every connection.
const upstreamGreeting = "upstream-here"

var (
	proxyNetOnce sync.Once
	proxyNet     *netgw.Network
	proxyNetErr  error
)

// proxyTestNetwork returns a network whose policy allows 127.0.0.1 alone.
// The tests share one: netgw keeps the stack of a network it made running
// until the process exits, and a stack costs CPU under the race detector.
func proxyTestNetwork(t *testing.T) *netgw.Network {
	t.Helper()
	proxyNetOnce.Do(func() {
		var policy *netgw.Policy
		policy, proxyNetErr = netgw.ParseEgressPolicy("deny", []string{"cidr=127.0.0.1/32"}, nil)
		if proxyNetErr != nil {
			return
		}
		proxyNet, proxyNetErr = netgw.New(netgw.Config{
			MTU:               1500,
			Subnet:            "10.87.0.0/24",
			GatewayIP:         "10.87.0.1",
			GatewayMacAddress: "5a:94:ef:e4:0c:dd",
			Egress:            policy,
		})
	})
	if proxyNetErr != nil {
		t.Fatalf("netgw.New: %v", proxyNetErr)
	}
	return proxyNet
}

// proxyTestControlSocket claims a control socket and serves each connection
// to it with handleGatewayMember on vn, as the gateway does, until the test
// ends. It returns the socket's path.
func proxyTestControlSocket(t *testing.T, vn *netgw.Network) string {
	t.Helper()
	sock, _ := proxyTestGateway(t, vn)
	return sock
}

// proxyTestGateway is proxyTestControlSocket that also returns a function
// which stops the gateway as its exit would: the socket closes and every
// member's connection with it.
func proxyTestGateway(t *testing.T, vn *netgw.Network) (string, func()) {
	t.Helper()
	sock := socketPath(t, shortSocketDir(t), "gw.sock")
	l, err := claimUnixSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	stop := sync.OnceFunc(func() {
		_ = l.Close()
		cancel()
		wg.Wait()
	})
	t.Cleanup(stop)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				handleGatewayMember(ctx, vn, c.(*net.UnixConn))
			}()
		}
	}()
	return sock, stop
}

// proxyTestUpstream listens on 127.0.0.1 and writes upstreamGreeting to
// every connection. It returns the listener's address.
func proxyTestUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, upstreamGreeting)
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

// connectThrough opens a CONNECT tunnel to target through the proxy at
// proxy and returns what the target wrote, or an error with the status of a
// refusal.
func connectThrough(proxy, target string) (string, error) {
	c, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return "", err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("CONNECT %s: %s", target, resp.Status)
	}
	got, err := io.ReadAll(br)
	return string(got), err
}

// proxyMembersNamed returns the proxy members named name that GET /members
// on the gateway's API lists for vn.
func proxyMembersNamed(t *testing.T, vn *netgw.Network, name string) []netgw.Member {
	t.Helper()
	rec := httptest.NewRecorder()
	membersHandler(vn).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/members", nil))
	var members []netgw.Member
	if err := json.NewDecoder(rec.Body).Decode(&members); err != nil {
		t.Fatalf("decode /members: %v", err)
	}
	var named []netgw.Member
	for _, m := range members {
		if m.Transport == "proxy" && m.Name == name {
			named = append(named, m)
		}
	}
	return named
}

// awaitProxyMembers waits until GET /members lists want proxy members named
// name.
func awaitProxyMembers(t *testing.T, vn *netgw.Network, name string, want int, within time.Duration) []netgw.Member {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got := proxyMembersNamed(t, vn, name)
		if len(got) == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway lists %d proxy members named %s, want %d: %+v", len(got), name, want, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// lockedBuffer is a bytes.Buffer that the gateway's goroutines can log to
// while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureGatewayLog sends the log to the buffer it returns until the test
// ends.
func captureGatewayLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := logrus.StandardLogger().Out
	prevLevel := logrus.GetLevel()
	logrus.SetOutput(buf)
	logrus.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		logrus.SetOutput(prev)
		logrus.SetLevel(prevLevel)
	})
	return buf
}

func TestGatewayProxyJoin(t *testing.T) {
	sock := proxyTestControlSocket(t, proxyTestNetwork(t))
	upstream := proxyTestUpstream(t)

	conn, addr, err := joinGatewayProxy(sock, "proc-join")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("proxy address = %q, want one on 127.0.0.1", addr)
	}
	got, err := connectThrough(addr, upstream)
	if err != nil || got != upstreamGreeting {
		t.Fatalf("CONNECT through the proxy read %q, %v; want %q", got, err, upstreamGreeting)
	}
	// The policy allows 127.0.0.1/32 alone, so another loopback address is
	// refused before the proxy dials it.
	_, port, _ := net.SplitHostPort(upstream)
	if _, err := connectThrough(addr, net.JoinHostPort("127.0.0.2", port)); err == nil ||
		!strings.Contains(err.Error(), "403") {
		t.Fatalf("CONNECT to a target outside the policy got %v, want 403", err)
	}
}

func TestGatewayProxyListedInMembers(t *testing.T) {
	vn := proxyTestNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	conn, addr, err := joinGatewayProxy(sock, "proc-listed")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	defer func() { _ = conn.Close() }()

	got := awaitProxyMembers(t, vn, "proc-listed", 1, 5*time.Second)
	if got[0].Addr != addr {
		t.Fatalf("proxy member = %+v, want it on %s", got[0], addr)
	}
}

func TestGatewayProxyMemberLeavesOnClose(t *testing.T) {
	vn := proxyTestNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	conn, addr, err := joinGatewayProxy(sock, "proc-leaving")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	awaitProxyMembers(t, vn, "proc-leaving", 1, 5*time.Second)

	_ = conn.Close()
	awaitProxyMembers(t, vn, "proc-leaving", 0, time.Second)
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatalf("the proxy on %s still accepts after its member left", addr)
	}
}

func TestGatewayProxyBadName(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "gw.sock")
	for _, name := range []string{"", "../x", "a/b"} {
		conn, addr, err := joinGatewayProxy(sock, name)
		if err == nil || conn != nil || addr != "" {
			t.Errorf("joinGatewayProxy(%q) = %v, %q, %v; want an error", name, conn, addr, err)
		}
	}

	// joinGatewayProxy refuses a bad name before it dials, so the gateway's
	// side is driven by hand. The network is nil: a refused join must not
	// reach it.
	sock = proxyTestControlSocket(t, nil)
	c, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, string(proxyJoinByte)+"../x\n"); err != nil {
		t.Fatal(err)
	}
	reply, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.HasPrefix(reply, "error ") {
		t.Fatalf("a proxy join with a bad name got %q, %v; want an error line", reply, err)
	}
}

func TestGatewayControlUnknownByte(t *testing.T) {
	sock := proxyTestControlSocket(t, nil)
	logs := captureGatewayLog(t)

	c, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "X"); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatalf("the gateway answered an unknown join byte with %d bytes and kept the connection", n)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "control socket") {
		if time.Now().After(deadline) {
			t.Fatalf("log %q does not warn about the connection to the control socket", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
