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
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// hostAddrCheck holds a flow to one of the host's addresses to an allow CIDR
// narrower than /0, and leaves every other address to the policy alone.
func TestHostAddrCheck(t *testing.T) {
	f := &flakyList{}
	f.set(false, "192.0.2.5/24")
	h := newHostAddrSet(f.list)

	if also := hostAddrCheck(h, netip.MustParseAddr("192.0.2.6")); also != nil {
		t.Fatal("an address the host does not have got a further check")
	}
	for _, a := range []string{"0.0.0.0", "::", "127.0.0.1", "224.0.0.251"} {
		if hostAddrCheck(h, netip.MustParseAddr(a)) == nil {
			t.Errorf("%s got no further check", a)
		}
	}
	also := hostAddrCheck(h, netip.MustParseAddr("192.0.2.5"))
	if also == nil {
		t.Fatal("the host's own address got no further check")
	}
	for _, tc := range []struct {
		def   string
		allow []string
		deny  []string
		want  bool
	}{
		{"allow", nil, nil, false},
		{"deny", []string{"cidr=0.0.0.0/0"}, nil, false},
		{"deny", []string{"host=lan.example.test"}, nil, false},
		{"deny", []string{"cidr=192.0.2.5/32"}, nil, true},
		{"allow", []string{"cidr=192.0.2.0/24"}, []string{"cidr=192.0.2.5/32"}, false},
	} {
		if got := also(mustPolicy(t, tc.def, tc.allow, tc.deny)); got != tc.want {
			t.Errorf("default %s allow %v deny %v: %v, want %v", tc.def, tc.allow, tc.deny, got, tc.want)
		}
	}
	if also(nil) {
		t.Error("an unfiltered gateway admits the host's own address")
	}
}

// The forwarders dial from the host as the proxy does, so a guest's
// connection to an address of the host's own interfaces is reset under a
// default-allow policy, and goes through when an allow CIDR names it.
func TestEgressRefusesHostAddress(t *testing.T) {
	host := hostIPv4(t)
	server := newEchoServer(t, host)
	for i, tc := range []struct {
		name  string
		def   string
		allow []string
		list  func() ([]net.Addr, error)
		want  bool
	}{
		{"default allow", "allow", nil, nil, false},
		{"cidr 0.0.0.0/0", "deny", []string{"cidr=0.0.0.0/0"}, nil, false},
		{"a cidr that names it", "allow", []string{"cidr=" + host + "/32"}, nil, true},
		{"no listing yet", "allow", nil, func() ([]net.Addr, error) { return nil, errors.New("no") }, false},
		{"not the host's", "allow", nil, noHostAddrs, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := newTestNetwork(t, Config{
				MTU:               1500,
				Subnet:            testSubnet,
				GatewayIP:         testGatewayIP,
				GatewayMacAddress: testGatewayMA,
				Egress:            mustPolicy(t, tc.def, tc.allow, nil),
				interfaceAddrs:    tc.list,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			m := join(t, n)
			before := server.accepted.Load()
			c := newTCPClient(m, host, server.port(), uint16(41000+i))
			if got := c.connect(t); got != tc.want {
				t.Fatalf("connect to the host's %s = %v, want %v", host, got, tc.want)
			}
			if tc.want {
				if got := c.say(t, "host"); got != "host" {
					t.Fatalf("echo returned %q", got)
				}
				return
			}
			if got := server.accepted.Load(); got != before {
				t.Fatalf("the server accepted %d connections, want none", got-before)
			}
		})
	}
}

// countingList is a host interface listing that counts its calls.
type countingList struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (c *countingList) list() ([]net.Addr, error) {
	c.calls.Add(1)
	if c.fail.Load() {
		return nil, errors.New("listing failed")
	}
	_, ipnet, _ := net.ParseCIDR("192.0.2.5/32")
	return []net.Addr{ipnet}, nil
}

// The forwarders ask on every refused datagram, so recent lists the host's
// interfaces once per hostAddrMaxAge, however often it is asked, and still
// fails closed until one listing has succeeded. contains, the proxy's check,
// lists on every call.
func TestHostAddrSetRecentListsOncePerMaxAge(t *testing.T) {
	c := &countingList{}
	c.fail.Store(true)
	h := newHostAddrSet(c.list)
	now := time.Unix(1000, 0)
	h.now = func() time.Time { return now }

	for range 100 {
		if !h.recent(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("recent with no listing yet admitted an address")
		}
	}
	if got := c.calls.Load(); got != 1 {
		t.Fatalf("100 checks with a failing listing listed %d times, want 1", got)
	}

	c.fail.Store(false)
	if !h.recent(netip.MustParseAddr("198.51.100.1")) {
		t.Fatal("recent dropped the fail-closed answer before hostAddrMaxAge passed")
	}
	now = now.Add(hostAddrMaxAge)
	for range 100 {
		if h.recent(netip.MustParseAddr("198.51.100.1")) || !h.recent(netip.MustParseAddr("192.0.2.5")) {
			t.Fatal("recent does not answer by the listing")
		}
	}
	if got := c.calls.Load(); got != 2 {
		t.Fatalf("checks after hostAddrMaxAge listed %d times in all, want 2", got)
	}

	for range 3 {
		h.contains(netip.MustParseAddr("192.0.2.5"))
	}
	if got := c.calls.Load(); got != 5 {
		t.Fatalf("3 contains listed %d times, want 3", got-2)
	}
}

// A guest's flow to a loopback, unspecified or multicast address is refused
// unless an allow CIDR narrower than /0 names it, and a gateway with no
// policy refuses it too. The stack drops most of them before a forwarder
// sees them: TCP to any of them, and UDP to loopback or multicast. UDP to
// 0.0.0.0 reaches the UDP forwarder, which refuses it by hostAddrCheck.
func TestForwarderRefusesSpecialAddresses(t *testing.T) {
	allow := []string{"cidr=127.0.0.1/32", "cidr=0.0.0.0/32", "cidr=224.0.0.0/4"}
	for _, tc := range []struct {
		name   string
		policy *Policy
		want   string
	}{
		{"unfiltered", nil, ""},
		{"default allow", mustPolicy(t, "allow", nil, nil), ""},
		{"allow cidrs that name them", mustPolicy(t, "allow", allow, nil), "0.0.0.0:53"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, dials := filteredNetwork(t, tc.policy)
			m := join(t, n)
			m.send(t, tcpSYN4(t, m, "127.0.0.1", 80))
			m.send(t, tcpSYN4(t, m, "0.0.0.0", 80))
			m.send(t, tcpSYN4(t, m, "224.0.0.1", 80))
			m.send(t, udpDatagram4(t, m, "127.0.0.1", 53))
			m.send(t, udpDatagram4(t, m, "224.0.0.251", 5353))
			m.send(t, udpDatagram4(t, m, "0.0.0.0", 53))
			if tc.want != "" {
				if got := awaitDial(t, dials); got.address != tc.want {
					t.Fatalf("dialed %v, want %s", got, tc.want)
				}
			}
			// A flow to an ordinary address after them is dialed, so the
			// frames above were taken in and turned away.
			m.send(t, udpDatagram4(t, m, testDst4, 53))
			if got := awaitDial(t, dials); got.address != testDst4+":53" {
				t.Fatalf("dialed %v, want %s:53", got, testDst4)
			}
			expectNoDial(t, dials)
		})
	}
}
