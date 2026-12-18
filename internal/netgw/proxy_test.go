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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
)

// dialRecorder is the gateway's dial in these tests. It records every
// address asked of it. An address with a route goes to the route's real
// listener, a loopback address is dialed as it is, and anything else fails,
// so no test reaches beyond the host.
type dialRecorder struct {
	mu     sync.Mutex
	calls  []string
	routes map[string]string
}

func newDialRecorder() *dialRecorder {
	return &dialRecorder{routes: map[string]string{}}
}

func (d *dialRecorder) route(from, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.routes[from] = to
}

func (d *dialRecorder) dial(network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.calls = append(d.calls, address)
	real, ok := d.routes[address]
	d.mu.Unlock()
	if !ok {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !ap.Addr().IsLoopback() {
			return nil, fmt.Errorf("no route to %s", address)
		}
		real = address
	}
	return net.DialTimeout(network, real, replyWait)
}

func (d *dialRecorder) dialed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

// proxyUpstream is an upstream on 127.0.0.1 that echoes what it reads and
// counts the connections it accepts.
type proxyUpstream struct {
	ln       net.Listener
	accepted atomic.Int32
}

func newProxyUpstream(t *testing.T) *proxyUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	e := &proxyUpstream{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.accepted.Add(1)
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return e
}

func (e *proxyUpstream) addr() string { return e.ln.Addr().String() }

func (e *proxyUpstream) port() string {
	_, port, _ := net.SplitHostPort(e.addr())
	return port
}

// proxyNetwork is a gateway with the given policy, resolver and zones, whose
// dial is the returned recorder.
func proxyNetwork(t *testing.T, policy *Policy, res resolver, zones []gvntypes.Zone) (*Network, *dialRecorder) {
	t.Helper()
	if res == nil {
		res = newFakeResolver(nil)
	}
	d := newDialRecorder()
	n, err := newTestNetwork(t, Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		Egress:            policy,
		DNSZones:          zones,
		resolve:           res,
		dial:              d.dial,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if policy != nil {
		t.Cleanup(n.RevertEgress)
	}
	return n, d
}

// runningProxy is a proxy member a test started.
type runningProxy struct {
	addr   string
	cancel context.CancelFunc
	done   chan error
}

func serveProxy(t *testing.T, n *Network, name string) *runningProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &runningProxy{addr: ln.Addr().String(), cancel: cancel, done: make(chan error, 1)}
	go func() { p.done <- n.AcceptProxy(ctx, ln, name) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(replyWait):
			t.Error("AcceptProxy did not return after its context was cancelled")
		}
	})
	return p
}

// tunnelConn is the client's end of a CONNECT tunnel. Reads go through the
// reader that took the proxy's reply.
type tunnelConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *tunnelConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// proxyConnect asks the proxy for a tunnel to target. It returns the status
// and, for a 200, the tunnel.
func proxyConnect(t *testing.T, proxy, target string) (int, *tunnelConn) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, replyWait)
	if err != nil {
		t.Fatalf("dial the proxy: %v", err)
	}
	_ = c.SetDeadline(time.Now().Add(replyWait))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = c.Close()
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		_ = c.Close()
		return resp.StatusCode, nil
	}
	tc := &tunnelConn{Conn: c, r: br}
	t.Cleanup(func() { _ = tc.Close() })
	return resp.StatusCode, tc
}

// connectStatus is proxyConnect for a test that only wants the status.
func connectStatus(t *testing.T, proxy, target string) int {
	t.Helper()
	status, _ := proxyConnect(t, proxy, target)
	return status
}

// echo writes msg into the tunnel and reads it back.
func echo(t *testing.T, c *tunnelConn, msg string) {
	t.Helper()
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read through the tunnel: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("tunnel echoed %q, want %q", got, msg)
	}
}

func proxyClient(t *testing.T, proxy string) *http.Client {
	t.Helper()
	u, err := url.Parse("http://" + proxy)
	if err != nil {
		t.Fatalf("proxy URL: %v", err)
	}
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true},
		Timeout:   replyWait,
	}
}

func TestProxyConnectAllowed(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{"api.example.test": v4addrs("192.0.2.10")})
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"host=api.example.test"}, nil), res, nil)
	d.route("192.0.2.10:443", up.addr())
	p := serveProxy(t, n, "web")

	status, c := proxyConnect(t, p.addr, "api.example.test:443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT api.example.test:443 = %d, want 200", status)
	}
	echo(t, c, "ping")

	// A client that sends its first bytes in the same write as the CONNECT
	// gets them through.
	raw, err := net.DialTimeout("tcp", p.addr, replyWait)
	if err != nil {
		t.Fatalf("dial the proxy: %v", err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(replyWait))
	if _, err := io.WriteString(raw, "CONNECT api.example.test:443 HTTP/1.1\r\nHost: api.example.test:443\r\n\r\nearly"); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(raw)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT with early bytes = %v, %v; want 200", resp, err)
	}
	got := make([]byte, len("early"))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "early" {
		t.Fatalf("early bytes echoed %q (%v), want %q", got, err, "early")
	}
}

func TestProxyAbsoluteURIAllowed(t *testing.T) {
	var gotHeaders http.Header
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		_, _ = io.WriteString(w, "hello "+r.Host+r.URL.Path)
	}))
	t.Cleanup(up.Close)
	res := newFakeResolver(map[string][]net.IPAddr{"web.example.test": v4addrs("192.0.2.20")})
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"host=web.example.test"}, nil), res, nil)
	d.route("192.0.2.20:80", up.Listener.Addr().String())
	p := serveProxy(t, n, "web")

	req, err := http.NewRequest(http.MethodGet, "http://web.example.test/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Proxy-Foo", "secret")
	req.Header.Set("X-Kept", "yes")
	resp, err := proxyClient(t, p.addr).Do(req)
	if err != nil {
		t.Fatalf("GET through the proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "hello web.example.test/path" {
		t.Fatalf("GET = %d %q, want 200 %q", resp.StatusCode, body, "hello web.example.test/path")
	}
	mu.Lock()
	defer mu.Unlock()
	if gotHeaders.Get("Proxy-Foo") != "" {
		t.Errorf("the upstream got Proxy-Foo %q, want it stripped", gotHeaders.Get("Proxy-Foo"))
	}
	if gotHeaders.Get("X-Kept") != "yes" {
		t.Errorf("the upstream got X-Kept %q, want yes", gotHeaders.Get("X-Kept"))
	}
}

func TestProxyDeniedHost403(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{"blocked.example.test": v4addrs("192.0.2.30")})
	n, d := proxyNetwork(t, mustPolicy(t, "deny", nil, nil), res, nil)
	d.route("192.0.2.30:443", up.addr())
	d.route("192.0.2.30:80", up.addr())
	p := serveProxy(t, n, "web")

	if status := connectStatus(t, p.addr, "blocked.example.test:443"); status != http.StatusForbidden {
		t.Fatalf("CONNECT blocked.example.test:443 = %d, want 403", status)
	}
	if status := connectStatus(t, p.addr, "192.0.2.30:443"); status != http.StatusForbidden {
		t.Fatalf("CONNECT 192.0.2.30:443 = %d, want 403", status)
	}
	resp, err := proxyClient(t, p.addr).Get("http://blocked.example.test/")
	if err != nil {
		t.Fatalf("GET through the proxy: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET http://blocked.example.test/ = %d, want 403", resp.StatusCode)
	}
	if got := up.accepted.Load(); got != 0 {
		t.Errorf("the upstream accepted %d connections, want 0", got)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

func TestProxyDenyGlob(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{
		"a.blocked.test":  v4addrs("192.0.2.40"),
		"ok.example.test": v4addrs("192.0.2.41"),
	})
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, []string{"host=*.blocked.test"}), res, nil)
	d.route("192.0.2.40:443", up.addr())
	d.route("192.0.2.41:443", up.addr())
	p := serveProxy(t, n, "web")

	if status := connectStatus(t, p.addr, "a.blocked.test:443"); status != http.StatusForbidden {
		t.Fatalf("CONNECT a.blocked.test:443 = %d, want 403", status)
	}
	if status, c := proxyConnect(t, p.addr, "ok.example.test:443"); status != http.StatusOK {
		t.Fatalf("CONNECT ok.example.test:443 = %d, want 200", status)
	} else {
		echo(t, c, "ok")
	}
	for _, addr := range d.dialed() {
		if addr == "192.0.2.40:443" {
			t.Errorf("the gateway dialed %s, which a deny glob covers", addr)
		}
	}
}

func TestProxyCIDRRules(t *testing.T) {
	up := newProxyUpstream(t)
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"cidr=192.0.2.0/24"}, []string{"cidr=192.0.2.66/32"}), nil, nil)
	d.route("192.0.2.10:443", up.addr())
	d.route("192.0.2.66:443", up.addr())
	p := serveProxy(t, n, "web")

	for _, tc := range []struct {
		target string
		want   int
	}{
		{"192.0.2.10:443", http.StatusOK},
		{"192.0.2.66:443", http.StatusForbidden},
		{"198.51.100.1:443", http.StatusForbidden},
	} {
		if status := connectStatus(t, p.addr, tc.target); status != tc.want {
			t.Errorf("CONNECT %s = %d, want %d", tc.target, status, tc.want)
		}
	}
	if got := up.accepted.Load(); got != 1 {
		t.Errorf("the upstream accepted %d connections, want 1", got)
	}
}

func TestProxyZoneRecord(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(nil)
	zones := []gvntypes.Zone{{
		Name:    "internal.test.",
		Records: []gvntypes.Record{{Name: "db", IP: net.ParseIP("192.0.2.50")}},
	}}
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"host=db.internal.test"}, nil), res, zones)
	d.route("192.0.2.50:5432", up.addr())
	p := serveProxy(t, n, "web")

	status, c := proxyConnect(t, p.addr, "db.internal.test:5432")
	if status != http.StatusOK {
		t.Fatalf("CONNECT db.internal.test:5432 = %d, want 200", status)
	}
	echo(t, c, "select")
	select {
	case name := <-res.asked:
		t.Errorf("the host's resolver was asked for %s, want the zone to answer", name)
	default:
	}
}

func TestProxySwapAppliesToNewConnect(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{"api.example.test": v4addrs("192.0.2.10")})
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), res, nil)
	d.route("192.0.2.10:443", up.addr())
	p := serveProxy(t, n, "web")

	if status := connectStatus(t, p.addr, "api.example.test:443"); status != http.StatusOK {
		t.Fatalf("CONNECT before the swap = %d, want 200", status)
	}
	if err := n.SwapEgress("deny", nil, nil, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	if status := connectStatus(t, p.addr, "api.example.test:443"); status != http.StatusForbidden {
		t.Fatalf("CONNECT under the swap = %d, want 403", status)
	}
	n.RevertEgress()
	if status := connectStatus(t, p.addr, "api.example.test:443"); status != http.StatusOK {
		t.Fatalf("CONNECT after the revert = %d, want 200", status)
	}
}

func TestProxySwapClosesRefusedTunnel(t *testing.T) {
	up := newProxyUpstream(t)
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"cidr=192.0.2.0/24"}, nil), nil, nil)
	d.route("192.0.2.10:443", up.addr())
	p := serveProxy(t, n, "web")

	status, c := proxyConnect(t, p.addr, "192.0.2.10:443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT 192.0.2.10:443 = %d, want 200", status)
	}
	echo(t, c, "before")

	if err := n.SwapEgress("deny", nil, nil, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(replyWait))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the tunnel is still open under a policy that refuses it")
	} else if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		t.Fatalf("the tunnel was not closed by the swap: %v", err)
	}
}

// A tunnel to a special address is open by an allow rule that only the swap
// carried. When the base comes back its default allows the address, but a
// fresh CONNECT would be refused, so the tunnel must not outlive the swap.
func TestProxyRevertClosesSpecialTunnel(t *testing.T) {
	up := newProxyUpstream(t)
	n, _ := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), nil, nil)
	p := serveProxy(t, n, "web")

	if err := n.SwapEgress("deny", []string{"cidr=127.0.0.1/32"}, nil, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	status, c := proxyConnect(t, p.addr, up.addr())
	if status != http.StatusOK {
		t.Fatalf("CONNECT %s under the swap = %d, want 200", up.addr(), status)
	}
	echo(t, c, "before")

	n.RevertEgress()
	_ = c.SetReadDeadline(time.Now().Add(replyWait))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the loopback tunnel is still open after the swap ended")
	} else if isTimeout(err) {
		t.Fatalf("the loopback tunnel was not closed by the revert: %v", err)
	}
	if status := connectStatus(t, p.addr, up.addr()); status != http.StatusForbidden {
		t.Errorf("CONNECT %s after the revert = %d, want 403", up.addr(), status)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestProxyRefusesLoopbackLinkLocalGateway(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{
		"local.example.test": v4addrs("127.0.0.1"),
		"meta.example.test":  v4addrs("169.254.169.254"),
	})
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), res, nil)
	p := serveProxy(t, n, "web")

	for _, target := range []string{
		up.addr(),
		net.JoinHostPort("::1", up.port()),
		net.JoinHostPort("0.0.0.0", up.port()),
		net.JoinHostPort("local.example.test", up.port()),
		"169.254.169.254:80",
		"meta.example.test:80",
		"[fe80::1]:80",
		"224.0.0.1:80",
		net.JoinHostPort(testGatewayIP, "80"),
	} {
		if status := connectStatus(t, p.addr, target); status != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, status)
		}
	}
	if got := up.accepted.Load(); got != 0 {
		t.Errorf("the upstream on loopback accepted %d connections, want 0", got)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

func TestProxyExplicitAllowLoopback(t *testing.T) {
	up := newProxyUpstream(t)
	zones := []gvntypes.Zone{{
		Name:    "test.",
		Records: []gvntypes.Record{{Name: "allowed", IP: net.ParseIP("127.0.0.1")}},
	}}
	for _, tc := range []struct {
		name   string
		allow  []string
		target string
		want   int
	}{
		{"zone record for an allowed name", []string{"host=allowed.test"}, net.JoinHostPort("allowed.test", up.port()), http.StatusOK},
		{"cidr 127.0.0.0/8", []string{"cidr=127.0.0.0/8"}, up.addr(), http.StatusOK},
		{"cidr 0.0.0.0/0", []string{"cidr=0.0.0.0/0"}, up.addr(), http.StatusForbidden},
		{"host * with a zone record", []string{"host=*"}, net.JoinHostPort("allowed.test", up.port()), http.StatusForbidden},
		{"host ?* with a zone record", []string{"host=?*"}, net.JoinHostPort("allowed.test", up.port()), http.StatusForbidden},
		{"host *.test with a zone record", []string{"host=*.test"}, net.JoinHostPort("allowed.test", up.port()), http.StatusForbidden},
		{"host allowed.t?st with a zone record", []string{"host=allowed.t?st"}, net.JoinHostPort("allowed.test", up.port()), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, _ := proxyNetwork(t, mustPolicy(t, "deny", tc.allow, nil), nil, zones)
			p := serveProxy(t, n, "web")
			status, c := proxyConnect(t, p.addr, tc.target)
			if status != tc.want {
				t.Fatalf("CONNECT %s = %d, want %d", tc.target, status, tc.want)
			}
			if c != nil {
				echo(t, c, "loop")
			}
		})
	}
}

// A name an allow glob matches is not enough to reach a special address:
// the records behind it are not the operator's.
func TestProxyRefusesRebindToLoopback(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{
		"evil.allowed.test": v4addrs("127.0.0.1", "169.254.169.254"),
	})
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"host=*.allowed.test"}, nil), res, nil)
	p := serveProxy(t, n, "web")

	target := net.JoinHostPort("evil.allowed.test", up.port())
	if status := connectStatus(t, p.addr, target); status != http.StatusForbidden {
		t.Fatalf("CONNECT %s = %d, want 403", target, status)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Fatalf("the gateway dialed %q, want nothing", got)
	}
	if got := up.accepted.Load(); got != 0 {
		t.Fatalf("the upstream on loopback accepted %d connections, want 0", got)
	}
}

func TestProxyRefusesOwnAddress(t *testing.T) {
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"cidr=127.0.0.0/8"}, nil), nil, nil)
	p := serveProxy(t, n, "web")

	if status := connectStatus(t, p.addr, p.addr); status != http.StatusForbidden {
		t.Fatalf("CONNECT %s, the proxy itself, = %d, want 403", p.addr, status)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Fatalf("the gateway dialed %q, want nothing", got)
	}
}

func TestProxyOriginForm400(t *testing.T) {
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), nil, nil)
	p := serveProxy(t, n, "web")

	for _, line := range []string{
		"GET / HTTP/1.1",
		"GET https://example.test/ HTTP/1.1",
		"CONNECT example.test HTTP/1.1",
	} {
		c, err := net.DialTimeout("tcp", p.addr, replyWait)
		if err != nil {
			t.Fatalf("dial the proxy: %v", err)
		}
		_ = c.SetDeadline(time.Now().Add(replyWait))
		if _, err := fmt.Fprintf(c, "%s\r\nHost: example.test\r\n\r\n", line); err != nil {
			t.Fatalf("write: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		_ = c.Close()
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", line, resp.StatusCode)
		}
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

func TestProxyMemberLifetime(t *testing.T) {
	up := newProxyUpstream(t)
	n, d := proxyNetwork(t, mustPolicy(t, "deny", []string{"cidr=192.0.2.0/24"}, nil), nil, nil)
	d.route("192.0.2.10:443", up.addr())
	p := serveProxy(t, n, "web")

	members := awaitTransports(t, n, proxyTransport)
	if members[0].Name != "web" || members[0].Addr != p.addr {
		t.Fatalf("member = %+v, want Name web and Addr %s", members[0], p.addr)
	}
	status, c := proxyConnect(t, p.addr, "192.0.2.10:443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT = %d, want 200", status)
	}
	echo(t, c, "alive")

	p.cancel()
	select {
	case err := <-p.done:
		if err != nil {
			t.Fatalf("AcceptProxy = %v, want nil once its context is done", err)
		}
	case <-time.After(replyWait):
		t.Fatal("AcceptProxy did not return after its context was cancelled")
	}
	p.done <- nil
	if got := n.Members(); len(got) != 0 {
		t.Fatalf("members after the end = %+v, want none", got)
	}
	_ = c.SetReadDeadline(time.Now().Add(replyWait))
	if _, err := c.Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Fatalf("read on a tunnel of an ended member = %v, want it closed", err)
	}
	if conn, err := net.DialTimeout("tcp", p.addr, time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("the proxy's listener is still open")
	}
}

func TestProxyUnfilteredRefusesLoopback(t *testing.T) {
	up := newProxyUpstream(t)
	n, d := proxyNetwork(t, nil, nil, nil)
	d.route("192.0.2.10:443", up.addr())
	p := serveProxy(t, n, "web")

	if status, c := proxyConnect(t, p.addr, "192.0.2.10:443"); status != http.StatusOK {
		t.Fatalf("CONNECT 192.0.2.10:443 = %d, want 200", status)
	} else {
		echo(t, c, "public")
	}
	if status := connectStatus(t, p.addr, up.addr()); status != http.StatusForbidden {
		t.Fatalf("CONNECT %s = %d, want 403", up.addr(), status)
	}
	if got := up.accepted.Load(); got != 1 {
		t.Fatalf("the upstream accepted %d connections, want 1", got)
	}
}

func TestProxyGuestAddress(t *testing.T) {
	for _, id := range []uint64{1, 2, 1 << 40} {
		g := proxyGuest(id)
		if !proxyGuestPrefix.Contains(g) {
			t.Errorf("proxyGuest(%d) = %s, outside %s", id, g, proxyGuestPrefix)
		}
		if want := "fd68:756c:6c::" + strconv.FormatUint(id, 16); id < 1<<16 && g.String() != want {
			t.Errorf("proxyGuest(%d) = %s, want %s", id, g, want)
		}
	}
}

// hostList is a stand-in for the host's interface list that a test changes.
type hostList struct {
	mu    sync.Mutex
	addrs []net.Addr
}

func (h *hostList) add(t *testing.T, cidr string) {
	t.Helper()
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	ipnet.IP = ip
	h.mu.Lock()
	defer h.mu.Unlock()
	h.addrs = append(h.addrs, ipnet)
}

func (h *hostList) list() ([]net.Addr, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]net.Addr(nil), h.addrs...), nil
}

// The proxy dials from the host, so an address of the host's own interfaces
// is refused as loopback is: a default-allow policy or an allow-all CIDR does
// not open it, an allow CIDR narrower than /0 does.
func TestProxyRefusesHostAddresses(t *testing.T) {
	up := newProxyUpstream(t)
	res := newFakeResolver(map[string][]net.IPAddr{"lan.example.test": v4addrs("192.0.2.5")})
	for _, tc := range []struct {
		name   string
		def    string
		allow  []string
		target string
		want   int
	}{
		{"default allow", "allow", nil, "192.0.2.5:8080", http.StatusForbidden},
		{"its IPv6 address", "allow", nil, "[2001:db8::5]:8080", http.StatusForbidden},
		{"a name that resolves to it", "allow", nil, "lan.example.test:8080", http.StatusForbidden},
		{"cidr 0.0.0.0/0", "deny", []string{"cidr=0.0.0.0/0"}, "192.0.2.5:8080", http.StatusForbidden},
		{"a cidr that contains it", "deny", []string{"cidr=192.0.2.0/24"}, "192.0.2.5:8080", http.StatusOK},
		{"another address of its subnet", "allow", nil, "192.0.2.6:8080", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, d := proxyNetwork(t, mustPolicy(t, tc.def, tc.allow, nil), res, nil)
			host := &hostList{}
			host.add(t, "192.0.2.5/24")
			host.add(t, "2001:db8::5/64")
			n.hostAddrs = newHostAddrSet(host.list)
			d.route("192.0.2.5:8080", up.addr())
			d.route("192.0.2.6:8080", up.addr())
			p := serveProxy(t, n, "web")
			status, c := proxyConnect(t, p.addr, tc.target)
			if status != tc.want {
				t.Fatalf("CONNECT %s = %d, want %d", tc.target, status, tc.want)
			}
			if c != nil {
				echo(t, c, "host")
				return
			}
			if got := d.dialed(); len(got) != 0 {
				t.Errorf("the gateway dialed %q, want nothing", got)
			}
		})
	}
}

// An address the host gains while the proxy runs is refused from the next
// CONNECT on.
func TestProxyHostAddressesFollowTheHost(t *testing.T) {
	up := newProxyUpstream(t)
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), nil, nil)
	host := &hostList{}
	host.add(t, "192.0.2.5/24")
	n.hostAddrs = newHostAddrSet(host.list)
	d.route("192.0.2.7:8080", up.addr())
	p := serveProxy(t, n, "web")

	status, c := proxyConnect(t, p.addr, "192.0.2.7:8080")
	if status != http.StatusOK {
		t.Fatalf("CONNECT 192.0.2.7:8080 before the host has it = %d, want 200", status)
	}
	echo(t, c, "before")
	host.add(t, "192.0.2.7/24")
	if status := connectStatus(t, p.addr, "192.0.2.7:8080"); status != http.StatusForbidden {
		t.Fatalf("CONNECT 192.0.2.7:8080 once the host has it = %d, want 403", status)
	}
	if got := up.accepted.Load(); got != 1 {
		t.Errorf("the upstream accepted %d connections, want 1", got)
	}
}

// proxyDivertNetwork is proxyNetwork with the given --divert values.
func proxyDivertNetwork(t *testing.T, policy *Policy, res resolver, zones []gvntypes.Zone,
	divs ...string) (*Network, *dialRecorder) {
	t.Helper()
	parsed, err := ParseDiverts(divs)
	if err != nil {
		t.Fatalf("ParseDiverts: %v", err)
	}
	if res == nil {
		res = newFakeResolver(nil)
	}
	d := newDialRecorder()
	n, err := newTestNetwork(t, Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		Egress:            policy,
		DNSZones:          zones,
		Diverts:           parsed,
		resolve:           res,
		dial:              d.dial,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return n, d
}

// clientPort returns the port of the client's end of c.
func clientPort(t *testing.T, c net.Conn) uint16 {
	t.Helper()
	ap, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	return ap.Port()
}

// A CONNECT to a diverted host and port goes to the divert's socket, as a
// guest's connection does: before the policy, which refuses the name, and
// before the special-address rule, which refuses the gateway's own address
// the zone gives it. Nothing is dialed.
func TestProxyDivertsAZoneName(t *testing.T) {
	owner := newSocketOwner(t)
	zones := []gvntypes.Zone{{
		Name:    "internal.",
		Records: []gvntypes.Record{{Name: "brig", IP: net.ParseIP(testGatewayIP)}},
	}}
	n, d := proxyDivertNetwork(t, mustPolicy(t, "deny", nil, nil), nil, zones,
		"brig.internal:443="+owner.path)
	p := serveProxy(t, n, "web")

	status, c := proxyConnect(t, p.addr, "brig.internal:443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT brig.internal:443 = %d, want 200", status)
	}
	got := owner.next(t)
	want := fmt.Sprintf("BRIG-DIVERT/1 %s 443 %s %d\n", testGatewayIP, proxyGuest(1), clientPort(t, c))
	if got.preamble != want {
		t.Errorf("preamble = %q, want %q", got.preamble, want)
	}
	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}
	if s := got.readN(t, 5); s != "hello" {
		t.Errorf("the socket read %q, want hello", s)
	}
	if _, err := io.WriteString(got.conn, "world"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "world" {
		t.Errorf("the client read %q, %v; want world", buf, err)
	}

	// Another port of the name is not diverted, and the policy refuses it.
	if status := connectStatus(t, p.addr, "brig.internal:80"); status != http.StatusForbidden {
		t.Errorf("CONNECT brig.internal:80 = %d, want 403", status)
	}
	// A name of the zone with no record does not resolve, as the gateway's
	// DNS server answers NXDOMAIN for it.
	if status := connectStatus(t, p.addr, "other.internal:443"); status != http.StatusBadGateway {
		t.Errorf("CONNECT other.internal:443 = %d, want 502", status)
	}
	// A name no zone holds and no divert covers is refused by the policy.
	if status := connectStatus(t, p.addr, "other.example.test:443"); status != http.StatusForbidden {
		t.Errorf("CONNECT other.example.test:443 = %d, want 403", status)
	}
	owner.expectNone(t)
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
	if s := n.Diverts(); len(s) != 1 || s[0].Diverted != 1 || s[0].Failed != 0 {
		t.Errorf("divert status = %+v, want one diverted", s)
	}
}

// Under a policy that allows the name, its resolved address is diverted
// instead of dialed, an address literal is diverted by its own rule, and a
// plain HTTP request goes to the socket as a CONNECT does.
func TestProxyDivertsBeforeDialing(t *testing.T) {
	owner := newSocketOwner(t)
	res := newFakeResolver(map[string][]net.IPAddr{"broker.example.test": v4addrs("192.0.2.9")})
	n, d := proxyDivertNetwork(t, mustPolicy(t, "allow", nil, nil), res, nil,
		"broker.example.test:443="+owner.path, "192.0.2.77:8443="+owner.path)
	p := serveProxy(t, n, "web")

	for _, tc := range []struct{ target, dst string }{
		{"broker.example.test:443", "192.0.2.9 443"},
		{"192.0.2.77:8443", "192.0.2.77 8443"},
	} {
		status, c := proxyConnect(t, p.addr, tc.target)
		if status != http.StatusOK {
			t.Fatalf("CONNECT %s = %d, want 200", tc.target, status)
		}
		got := owner.next(t)
		want := fmt.Sprintf("BRIG-DIVERT/1 %s %s %d\n", tc.dst, proxyGuest(1), clientPort(t, c))
		if got.preamble != want {
			t.Errorf("CONNECT %s: preamble = %q, want %q", tc.target, got.preamble, want)
		}
	}

	// Plain HTTP: the socket owner answers the forwarded request.
	served := make(chan string, 1)
	go func() {
		c := <-owner.conns
		defer func() { _ = c.conn.Close() }()
		_ = c.conn.SetDeadline(time.Now().Add(replyWait))
		line, _ := c.r.ReadString('\n')
		served <- line
		_, _ = io.WriteString(c.conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}()
	resp, err := proxyClient(t, p.addr).Get("http://broker.example.test:443/token")
	if err != nil {
		t.Fatalf("GET through the proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("GET = %d %q, want 200 ok from the socket", resp.StatusCode, body)
	}
	if line := <-served; line != "GET /token HTTP/1.1\r\n" {
		t.Errorf("the socket read %q, want the request line", line)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

// A divert whose socket cannot be reached answers 502, counts a failure and
// dials nothing, so the request never goes around the socket.
func TestProxyDivertSocketUnavailable(t *testing.T) {
	res := newFakeResolver(map[string][]net.IPAddr{"broker.example.test": v4addrs("192.0.2.9", "192.0.2.10")})
	gone := filepath.Join(shortDir(t), "gone.sock")
	n, d := proxyDivertNetwork(t, mustPolicy(t, "allow", nil, nil), res, nil, "192.0.2.9:443="+gone)
	p := serveProxy(t, n, "web")

	if status := connectStatus(t, p.addr, "broker.example.test:443"); status != http.StatusBadGateway {
		t.Fatalf("CONNECT broker.example.test:443 = %d, want 502", status)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
	if s := n.Diverts(); len(s) != 1 || s[0].Failed != 1 || s[0].Diverted != 0 {
		t.Errorf("divert status = %+v, want one failure", s)
	}
}

func TestProxyRefusesIPv6AndSubnet(t *testing.T) {
	res := newFakeResolver(map[string][]net.IPAddr{
		"v6.example.test": {{IP: net.ParseIP("fd12::5")}},
	})
	zones := []gvntypes.Zone{{
		Name:    "internal.",
		Records: []gvntypes.Record{{Name: "db", IP: net.ParseIP("10.87.0.3")}},
	}}
	n, d := proxyNetwork(t, mustPolicy(t, "allow", nil, nil), res, zones)
	p := serveProxy(t, n, "web")

	for _, target := range []string{
		"[fd12::5]:22",
		"[2001:db8::1]:443",
		"v6.example.test:445",
		"db.internal:5432",
		"10.87.0.3:5432",
	} {
		if status := connectStatus(t, p.addr, target); status != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, status)
		}
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}
