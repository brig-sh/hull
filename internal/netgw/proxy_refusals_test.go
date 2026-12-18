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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
)

// connectBody is proxyConnect for a refused CONNECT: it returns the status
// and the body of the answer.
func connectBody(t *testing.T, proxy, target string) (int, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, replyWait)
	if err != nil {
		t.Fatalf("dial the proxy: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(replyWait))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("CONNECT %s = 200, want a refusal", target)
	}
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

// The gateway's own address and the link-local block are refused whatever
// the policy says, as the forwarders refuse them: no allow CIDR, however
// narrow, opens them.
func TestProxyRefusesGatewayAndLinkLocalWhateverThePolicy(t *testing.T) {
	up := newProxyUpstream(t)
	zones := []gvntypes.Zone{{
		Name:    "internal.",
		Records: []gvntypes.Record{{Name: "brig", IP: []byte{10, 87, 0, 1}}},
	}}
	allow := []string{"cidr=169.254.0.0/16", "cidr=10.87.0.1/32", "host=brig.internal"}
	n, d := proxyNetwork(t, mustPolicy(t, "allow", allow, nil), nil, zones)
	d.route("169.254.169.254:80", up.addr())
	d.route(testGatewayIP+":8080", up.addr())
	p := serveProxy(t, n, "web")

	for _, target := range []string{
		"169.254.169.254:80",
		testGatewayIP + ":8080",
		"brig.internal:8080",
	} {
		if status := connectStatus(t, p.addr, target); status != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, status)
		}
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

// A gateway address outside the gateway's subnet is still the gateway's own,
// and never dialed.
func TestProxyRefusesGatewayOutsideItsSubnet(t *testing.T) {
	d := newDialRecorder()
	n, err := newTestNetwork(t, Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         "198.51.100.1",
		GatewayMacAddress: testGatewayMA,
		Egress:            mustPolicy(t, "allow", []string{"cidr=198.51.100.1/32"}, nil),
		resolve:           newFakeResolver(nil),
		dial:              d.dial,
	})
	if err != nil {
		t.Skipf("the gateway does not start with its address outside the subnet: %v", err)
	}
	up := newProxyUpstream(t)
	d.route("198.51.100.1:8080", up.addr())
	p := serveProxy(t, n, "web")
	if status := connectStatus(t, p.addr, "198.51.100.1:8080"); status != http.StatusForbidden {
		t.Errorf("CONNECT 198.51.100.1:8080 = %d, want 403", status)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}
}

// A zone's name resolves whatever the policy says, as the gateway's DNS
// server answers it, and the policy judges the address it resolves to.
func TestProxyAnswersZoneNamesFirst(t *testing.T) {
	owner := newSocketOwner(t)
	up := newProxyUpstream(t)
	zones := []gvntypes.Zone{{
		Name: "internal.",
		Records: []gvntypes.Record{
			{Name: "brig", IP: []byte{10, 87, 0, 1}},
			{Name: "db", IP: []byte{192, 0, 2, 5}},
		},
	}}

	// Under deny, a divert of the gateway's address, written as an address,
	// takes brig.internal:443 as it does a VM guest's connection.
	n, d := proxyDivertNetwork(t, mustPolicy(t, "deny", nil, nil), nil, zones, testGatewayIP+":443="+owner.path)
	p := serveProxy(t, n, "web")
	status, c := proxyConnect(t, p.addr, "brig.internal:443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT brig.internal:443 under deny with a divert = %d, want 200", status)
	}
	got := owner.next(t)
	if want := fmt.Sprintf("BRIG-DIVERT/1 %s 443 %s %d\n", testGatewayIP, proxyGuest(1), clientPort(t, c)); got.preamble != want {
		t.Errorf("preamble = %q, want %q", got.preamble, want)
	}
	// The zone answers db.internal, and the policy refuses its address.
	if status := connectStatus(t, p.addr, "db.internal:5432"); status != http.StatusForbidden {
		t.Errorf("CONNECT db.internal:5432 under deny = %d, want 403", status)
	}
	if got := d.dialed(); len(got) != 0 {
		t.Errorf("the gateway dialed %q, want nothing", got)
	}

	// An allow CIDR for the record's address lets it through.
	n, d = proxyNetwork(t, mustPolicy(t, "deny", []string{"cidr=192.0.2.5/32"}, nil), nil, zones)
	d.route("192.0.2.5:5432", up.addr())
	p = serveProxy(t, n, "web")
	status, c = proxyConnect(t, p.addr, "db.internal:5432")
	if status != http.StatusOK {
		t.Fatalf("CONNECT db.internal:5432 with its address allowed = %d, want 200", status)
	}
	echo(t, c, "zone")
}

// The client learns only that the policy refused a target or that it could
// not be reached: no resolver or dial error, and no divert socket's path.
func TestProxyErrorBodiesAreFixed(t *testing.T) {
	gone := filepath.Join(shortDir(t), "gone.sock")
	res := newFakeResolver(map[string][]net.IPAddr{"broker.example.test": v4addrs("192.0.2.9")})
	n, d := proxyDivertNetwork(t, mustPolicy(t, "deny", []string{"host=*.example.test", "cidr=192.0.2.0/24"}, nil),
		res, nil, "192.0.2.9:443="+gone)
	d.route("192.0.2.10:443", "127.0.0.1:1")
	p := serveProxy(t, n, "web")

	for _, tc := range []struct {
		target string
		status int
		body   string
	}{
		{"broker.example.test:443", http.StatusBadGateway, proxyUpstreamBody},
		{"missing.example.test:443", http.StatusBadGateway, proxyUpstreamBody},
		{"192.0.2.10:443", http.StatusBadGateway, proxyUpstreamBody},
		{"denied.other.test:443", http.StatusForbidden, proxyDeniedBody},
		{"198.51.100.7:443", http.StatusForbidden, proxyDeniedBody},
	} {
		status, body := connectBody(t, p.addr, tc.target)
		if status != tc.status || body != tc.body {
			t.Errorf("CONNECT %s = %d %q, want %d %q", tc.target, status, body, tc.status, tc.body)
		}
		if strings.Contains(body, gone) || strings.Contains(body, "dial") {
			t.Errorf("CONNECT %s answered the client %q", tc.target, body)
		}
	}

	// An absolute-URI request's failure is answered the same way.
	resp, err := proxyClient(t, p.addr).Get("http://192.0.2.10:443/")
	if err != nil {
		t.Fatalf("GET through the proxy: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || strings.TrimSpace(string(b)) != proxyUpstreamBody {
		t.Errorf("GET http://192.0.2.10:443/ = %d %q, want 502 %q", resp.StatusCode, b, proxyUpstreamBody)
	}
}

// flakyList is a host interface listing a test can make fail.
type flakyList struct {
	mu    sync.Mutex
	fail  bool
	addrs []net.Addr
}

func (f *flakyList) set(fail bool, cidrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
	f.addrs = nil
	for _, c := range cidrs {
		ip, ipnet, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		ipnet.IP = ip
		f.addrs = append(f.addrs, ipnet)
	}
}

func (f *flakyList) list() ([]net.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("listing failed")
	}
	return append([]net.Addr(nil), f.addrs...), nil
}

// Until one listing succeeds every address counts as the host's own, so the
// refusal fails closed. Once one has, a failed listing keeps it.
func TestHostAddrSetFailsClosed(t *testing.T) {
	f := &flakyList{}
	f.set(true)
	h := newHostAddrSet(f.list)
	for _, a := range []string{"192.0.2.5", "198.51.100.1"} {
		if !h.contains(netip.MustParseAddr(a)) {
			t.Errorf("contains(%s) with no listing yet = false, want true", a)
		}
	}

	f.set(false, "192.0.2.5/24")
	if !h.contains(netip.MustParseAddr("192.0.2.5")) || h.contains(netip.MustParseAddr("198.51.100.1")) {
		t.Fatal("a successful listing is not what contains answers by")
	}

	f.set(true)
	if !h.contains(netip.MustParseAddr("192.0.2.5")) {
		t.Error("a failed listing dropped the host's address it had listed")
	}
	if h.contains(netip.MustParseAddr("198.51.100.1")) {
		t.Error("a failed listing after a good one refuses every address")
	}
}
