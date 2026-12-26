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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// fakeClock is a clock the test moves. Advance runs the timers that come due;
// set moves the time without running any, as a host sleep does to a timer
// that runs on elapsed time.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	at   time.Time
	f    func()
	done bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeTimer{at: c.now.Add(d), f: f}
	c.timers = append(c.timers, timer)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		pending := !timer.done
		timer.done = true
		return pending
	}
}

func (c *fakeClock) set(now time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for _, timer := range c.timers {
		if !timer.done && !timer.at.After(c.now) {
			timer.done = true
			due = append(due, timer.f)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

var (
	swapGuest   = netip.MustParseAddr(testGuestIP)
	swapBaseDst = netip.MustParseAddr("192.0.2.1")
	swapWideDst = netip.MustParseAddr("198.51.100.1")
)

// swapState is egress state whose base allows swapBaseDst and nothing else.
func swapState(t *testing.T) (*egressState, *fakeClock) {
	t.Helper()
	c := newFakeClock()
	base := mustPolicy(t, "deny", []string{"cidr=192.0.2.0/24"}, nil)
	e := newEgressState(base, c, newFakeResolver(nil), 0)
	t.Cleanup(func() { e.revert("test over") })
	return e, c
}

// allows reads the policy installed, not the one inForce would act on, so a
// test sees what the timer did rather than what the lazy check does.
func allows(e *egressState, dst netip.Addr) bool {
	return e.current.Load().AllowsConnection(swapGuest, dst)
}

func TestEgressSwapRevertsAtTheDeadline(t *testing.T) {
	e, c := swapState(t)
	wide := []string{"cidr=192.0.2.0/24", "cidr=198.51.100.0/24"}
	if err := e.swap("deny", wide, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if !allows(e, swapWideDst) || !allows(e, swapBaseDst) {
		t.Fatal("the swapped policy is not in force")
	}

	c.Advance(59 * time.Second)
	if !allows(e, swapWideDst) {
		t.Fatal("reverted before the deadline")
	}
	c.Advance(time.Second)
	if allows(e, swapWideDst) {
		t.Fatal("the swapped policy is still in force at the deadline")
	}
	if e.current.Load() != e.base || !allows(e, swapBaseDst) {
		t.Fatal("the base policy is not back in force")
	}
}

// A timer that fires late, as one on elapsed time does across a host sleep,
// does not leave the relaxation in force: the next check reverts.
func TestEgressSwapRevertsOnTheFirstCheckPastTheDeadline(t *testing.T) {
	e, c := swapState(t)
	if err := e.swap("allow", nil, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	c.set(c.Now().Add(time.Hour))
	if e.inForce().AllowsConnection(swapGuest, swapWideDst) {
		t.Fatal("a check past the deadline was made under the swapped policy")
	}
}

func TestEgressRevertIsImmediate(t *testing.T) {
	e, c := swapState(t)
	if err := e.swap("allow", nil, nil, c.Now().Add(time.Hour)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	e.revert("asked to")
	if allows(e, swapWideDst) || e.current.Load() != e.base {
		t.Fatal("revert left the swapped policy in force")
	}
	if e.deadline.Load() != 0 {
		t.Fatal("revert left the deadline set")
	}
	// Reverting with nothing swapped in is not an error.
	e.revert("asked to")
	c.Advance(2 * time.Hour)
	if e.current.Load() != e.base {
		t.Fatal("the base is not in force")
	}
}

// A second swap replaces the first, deadline and all: the first deadline
// passing does nothing.
func TestEgressSecondSwapReplacesTheFirst(t *testing.T) {
	e, c := swapState(t)
	if err := e.swap("allow", nil, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("first swap: %v", err)
	}
	second := []string{"cidr=192.0.2.0/24", "cidr=198.51.100.0/24"}
	if err := e.swap("deny", second, nil, c.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("second swap: %v", err)
	}
	c.Advance(2 * time.Minute)
	if !allows(e, swapWideDst) || allows(e, netip.MustParseAddr("203.0.113.1")) {
		t.Fatal("the second swap is not the one in force")
	}
	c.Advance(8 * time.Minute)
	if e.current.Load() != e.base {
		t.Fatal("the second deadline did not revert")
	}
}

func TestEgressSwapRefusals(t *testing.T) {
	e, c := swapState(t)
	for _, tc := range []struct {
		what  string
		def   string
		allow []string
		until time.Time
	}{
		{"a deadline in the past", "allow", nil, c.Now().Add(-time.Second)},
		{"a deadline of now", "allow", nil, c.Now()},
		{"no default", "", nil, c.Now().Add(time.Minute)},
		{"a default other than allow or deny", "maybe", nil, c.Now().Add(time.Minute)},
		{"a rule that does not parse", "deny", []string{"cidr=not-a-cidr"}, c.Now().Add(time.Minute)},
		{"a rule of no kind", "deny", []string{"example.com"}, c.Now().Add(time.Minute)},
	} {
		err := e.swap(tc.def, tc.allow, nil, tc.until)
		if !errors.Is(err, ErrEgressInvalid) {
			t.Fatalf("%s: err = %v, want ErrEgressInvalid", tc.what, err)
		}
		if e.current.Load() != e.base || e.deadline.Load() != 0 {
			t.Fatalf("%s: a refused swap changed the policy in force", tc.what)
		}
	}

	unfiltered := newEgressState(nil, c, newFakeResolver(nil), 0)
	if err := unfiltered.swap("allow", nil, nil, c.Now().Add(time.Minute)); !errors.Is(err, ErrEgressUnfiltered) {
		t.Fatalf("swap on an unfiltered gateway: err = %v, want ErrEgressUnfiltered", err)
	}
}

// A deadline more than a day off is refused, including one so far off that
// its UnixNano would wrap negative and expire the swap on the next check.
func TestEgressSwapRefusesADeadlineTooFarAhead(t *testing.T) {
	e, c := swapState(t)
	for _, tc := range []struct {
		what  string
		until time.Time
	}{
		{"the year 9999", time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)},
		{"25 hours ahead", c.Now().Add(25 * time.Hour)},
	} {
		if err := e.swap("allow", nil, nil, tc.until); !errors.Is(err, ErrEgressInvalid) {
			t.Fatalf("%s: err = %v, want ErrEgressInvalid", tc.what, err)
		}
		if e.current.Load() != e.base || e.deadline.Load() != 0 {
			t.Fatalf("%s: a refused swap changed the policy in force", tc.what)
		}
	}

	if err := e.swap("allow", nil, nil, c.Now().Add(time.Hour)); err != nil {
		t.Fatalf("an hour ahead: %v", err)
	}
	if e.inForce() == e.base || !allows(e, netip.MustParseAddr("198.51.100.7")) {
		t.Fatal("a swap an hour ahead is not in force")
	}
}

// An answer pinned under a swapped-in policy goes with it, unless the base
// would have pinned it too. Same for an answer pinned before the swap.
func TestEgressSwapJudgesPinsByName(t *testing.T) {
	c := newFakeClock()
	base := mustPolicy(t, "deny", []string{"host=api.example.com"}, nil)
	e := newEgressState(base, c, newFakeResolver(nil), 0)
	t.Cleanup(func() { e.revert("test over") })
	api, other := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.20")
	expiry := time.Now().Add(time.Minute)
	base.pinAnswer(swapGuest, "api.example.com", []netip.Addr{api}, false, expiry)

	if err := e.swap("deny", []string{"host=*.example.com"}, nil, c.Now().Add(time.Hour)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if !allows(e, api) {
		t.Fatal("an answer both policies pin was dropped at the swap")
	}
	e.current.Load().pinAnswer(swapGuest, "other.example.com", []netip.Addr{other}, false, expiry)

	e.revert("asked to")
	if allows(e, other) {
		t.Fatal("an answer only the swapped policy allowed outlived it")
	}
	if !allows(e, api) {
		t.Fatal("an answer the base allows was dropped at the revert")
	}

	// A swap to a policy that would not answer the name drops its pin.
	if err := e.swap("deny", []string{"host=other.example.com"}, nil, c.Now().Add(time.Hour)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if allows(e, api) {
		t.Fatal("a pin the swapped policy would not make was carried into it")
	}
}

// The checks never see two policies at once. The base allows only
// swapBaseDst and the swap only swapWideDst, so a check under a mix of them
// allows both or neither. Every flow left open at the end is one the policy
// then in force allows. Run with -race.
func TestEgressSwapIsAtomicUnderConcurrentChecks(t *testing.T) {
	c := newFakeClock()
	base := mustPolicy(t, "deny", []string{"cidr=192.0.2.0/24"}, nil)
	e := newEgressState(base, c, newFakeResolver(nil), 0)
	t.Cleanup(func() { e.revert("test over") })

	type opened struct {
		dst    netip.Addr
		closed *atomic.Bool
	}
	var (
		mu    sync.Mutex
		flows []opened
		stop  atomic.Bool
		wg    sync.WaitGroup
		mixed atomic.Int64
	)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; !stop.Load(); n++ {
				p := e.inForce()
				if p.AllowsConnection(swapGuest, swapBaseDst) == p.AllowsConnection(swapGuest, swapWideDst) {
					mixed.Add(1)
				}
				dst := swapBaseDst
				if (n+i)%2 == 0 {
					dst = swapWideDst
				}
				closed := &atomic.Bool{}
				if _, ok := e.admit(swapGuest, dst, func() { closed.Store(true) }); ok {
					mu.Lock()
					flows = append(flows, opened{dst, closed})
					mu.Unlock()
				}
			}
		}()
	}
	for range 200 {
		if err := e.swap("deny", []string{"cidr=198.51.100.0/24"}, nil, c.Now().Add(time.Hour)); err != nil {
			t.Fatalf("swap: %v", err)
		}
		e.revert("asked to")
	}
	if err := e.swap("deny", []string{"cidr=198.51.100.0/24"}, nil, c.Now().Add(time.Hour)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	stop.Store(true)
	wg.Wait()

	if n := mixed.Load(); n != 0 {
		t.Fatalf("%d checks saw both policies or neither", n)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, f := range flows {
		if !f.closed.Load() && f.dst != swapWideDst {
			t.Fatalf("a flow to %s is open under a policy that does not allow it", f.dst)
		}
	}
}

// A real connection, opened under a relaxation, carrying real bytes, is
// closed at the deadline, and a new one is refused.
func TestEgressConnectionOpenedWhileRelaxedIsClosedAtTheRevert(t *testing.T) {
	host := hostIPv4(t)
	server := newEchoServer(t, host)
	c := newFakeClock()
	n, err := New(Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		Egress:            mustPolicy(t, "deny", nil, nil),
		clock:             c,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(n.Close)
	t.Cleanup(n.RevertEgress)
	m := join(t, n)

	if err := n.SwapEgress("deny", []string{"cidr=" + host + "/32"}, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	relaxed := newTCPClient(m, host, server.port(), 40101)
	if !relaxed.connect(t) {
		t.Fatal("the relaxation did not admit the connection")
	}
	if got := relaxed.say(t, "ping"); got != "ping" {
		t.Fatalf("echo returned %q, want %q", got, "ping")
	}

	c.Advance(time.Minute)
	if _, flags := relaxed.receiveUntil(t, header.TCPFlagFin|header.TCPFlagRst); flags&(header.TCPFlagFin|header.TCPFlagRst) == 0 {
		t.Fatalf("the connection was not closed at the revert, flags %v", flags)
	}
	after := newTCPClient(m, host, server.port(), 40102)
	if after.connect(t) {
		t.Fatal("a connection was admitted after the revert")
	}
}

// DNS follows the swap: a name the base refuses is answered while a swap
// allows it, and refused again once it is reverted.
func TestEgressSwapAppliesToDNS(t *testing.T) {
	c := newFakeClock()
	n, err := New(Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		Egress:            mustPolicy(t, "deny", nil, nil),
		resolve:           newFakeResolver(map[string][]net.IPAddr{"api.example.com": v4addrs("192.0.2.10")}),
		clock:             c,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(n.Close)
	t.Cleanup(n.RevertEgress)
	m := join(t, n)

	if err := n.SwapEgress("deny", []string{"host=api.example.com"}, nil, c.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SwapEgress: %v", err)
	}
	m.send(t, dnsQueryFrame(t, m, "api.example.com", dns.TypeA))
	if got := answerIPs(dnsReply(t, m)); len(got) != 1 || got[0] != "192.0.2.10" {
		t.Fatalf("A api.example.com under the swap = %v", got)
	}

	n.RevertEgress()
	m.send(t, dnsQueryFrame(t, m, "api.example.com", dns.TypeA))
	if reply := dnsReply(t, m); reply.Rcode != dns.RcodeRefused {
		t.Fatalf("rcode after the revert = %s, want REFUSED", dns.RcodeToString[reply.Rcode])
	}
	if n.egress.inForce().AllowsConnection(swapGuest, netip.MustParseAddr("192.0.2.10")) {
		t.Fatal("the address pinned under the swap is reachable after the revert")
	}
}
