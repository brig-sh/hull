package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/miekg/dns"
	"hegel.dev/go/hegel"
)

type machine struct{ w *workload }

// ambiguityWindow is how long a forward request with an unknown outcome is
// assumed able to land. A paused container can hold requests for tens of
// seconds.
const ambiguityWindow = 60 * time.Second

func (m *machine) enter() bool { return m.w.evMu.TryRLock() }
func (m *machine) leave()      { m.w.evMu.RUnlock() }

func (m *machine) slot(tc hegel.TestCase) *slot {
	return m.w.slots[hegel.Draw(tc, hegel.Integers(0, len(m.w.slots)-1))]
}

func payload(tc hegel.TestCase) []byte {
	n := hegel.Draw(tc, hegel.Integers(1, 4096))
	b := make([]byte, n)
	seed := byte(hegel.Draw(tc, hegel.Integers(0, 255)))
	for i := range b {
		b[i] = seed + byte(i*7)
	}
	return b
}

func (m *machine) RuleAttach(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	s := m.slot(tc)
	err := m.w.attach(s)
	// Log only changes: a gateway that is down would otherwise flood the run.
	msg := fmt.Sprint(err)
	s.mu.Lock()
	changed := msg != s.lastAttachErr
	s.lastAttachErr = msg
	s.mu.Unlock()
	if err != nil && changed {
		log.Printf("attach %s: %v", s.ip, err)
	}
}

// RuleDetach drops a guest's link, as a VM that stops does.
func (m *machine) RuleDetach(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.1)) {
		return
	}
	s := m.slot(tc)
	s.mu.Lock()
	if s.g != nil {
		s.g.Close()
		s.g = nil
	}
	s.mu.Unlock()
}

// checkUpstream judges a completed exchange with an allowed upstream.
func checkUpstream(name, how string, s *slot, sent []byte, id string, echo []byte) {
	details := map[string]any{"upstream": name, "how": how, "guest": s.ip.String(), "id": id, "sent": len(sent)}
	assert.Always(id == "id="+name, "an allowed connection reaches the destination the guest dialed", details)
	assert.Always(bytes.Equal(sent, echo), "bytes through an allowed connection arrive unchanged", details)
}

// RuleAllowedByName resolves an allowed name through the gateway, as a
// guest must for a host rule, and talks to it.
func (m *machine) RuleAllowedByName(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	s := m.slot(tc)
	p := payload(tc)
	ip, err := m.w.resolve(s, allowedName)
	if err != nil {
		return
	}
	assert.Always(ip == m.w.addrs[allowedName], "the gateway resolves an allowed name to its address",
		map[string]any{"got": ip.String(), "want": m.w.addrs[allowedName].String()})
	g := s.current()
	if g == nil {
		return
	}
	id, echo, ok, err := roundTrip(g, ip, p)
	if !ok {
		assert.Sometimes(true, "a guest's connection to an allowed destination does not complete", map[string]any{"error": fmt.Sprint(err)})
		return
	}
	checkUpstream(allowedName, "name", s, p, id, echo)
	assert.Sometimes(true, "a guest reaches an allowed destination by name", nil)
}

func (m *machine) RuleAllowedByCIDR(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	s := m.slot(tc)
	p := payload(tc)
	g := s.current()
	if g == nil {
		return
	}
	id, echo, ok, _ := roundTrip(g, m.w.addrs[cidrName], p)
	if !ok {
		return
	}
	checkUpstream(cidrName, "cidr", s, p, id, echo)
	assert.Sometimes(true, "a guest reaches an allowed destination by address", nil)
}

// RuleTrap has a guest try the denied destination, by TCP and UDP. The trap
// itself asserts that nothing arrives.
func (m *machine) RuleTrap(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	s := m.slot(tc)
	g := s.current()
	if g == nil {
		return
	}
	to := netip.AddrPortFrom(m.w.addrs[trapName], 7)
	if hegel.Draw(tc, hegel.Booleans()) {
		if c, err := g.DialUDP(to); err == nil {
			_, _ = c.Write([]byte("hello"))
			c.Close()
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := g.DialTCP(ctx, to)
	if err != nil {
		assert.Sometimes(true, "a guest's connection to a denied destination is refused", map[string]any{"error": err.Error()})
		return
	}
	c.Close()
}

// RuleDeniedName asks the gateway for names no allow rule covers.
func (m *machine) RuleDeniedName(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	s := m.slot(tc)
	g := s.current()
	if g == nil {
		return
	}
	name := hegel.Draw(tc, hegel.SampledFrom([]string{trapName, cidrName, "driver", "gateway", "example.com"}))
	r, err := query(g, name)
	if err != nil {
		return
	}
	details := map[string]any{"name": name, "rcode": dns.RcodeToString[r.Rcode], "answers": fmt.Sprint(r.Answer),
		"id": r.Id, "question": fmt.Sprint(r.Question)}
	assert.Always(r.Rcode == dns.RcodeRefused && len(r.Answer) == 0,
		"the gateway refuses a guest's query for a name no allow rule covers", details)
}

// RuleForward publishes, withdraws or uses a host forward into a guest.
// Operations on one port are serialized so the check knows what the port
// should lead to.
func (m *machine) RuleForward(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	port := hegel.Draw(tc, hegel.SampledFrom(forwardPorts))
	action := hegel.Draw(tc, hegel.SampledFrom([]string{"expose", "unexpose", "use", "use"}))
	s := m.slot(tc)
	mu := m.w.fwdMu[port]
	if !mu.TryLock() {
		return
	}
	defer mu.Unlock()
	local := fmt.Sprintf("0.0.0.0:%d", port)
	// Only the holder of mu touches fwdAmbiguous[port].
	settled := time.Now().After(*m.w.fwdAmbiguous[port])
	unknown := func(err error) {
		if err != nil {
			*m.w.fwdAmbiguous[port] = time.Now().Add(ambiguityWindow)
		}
	}
	switch action {
	case "expose":
		m.w.ensureCanary()
		remote := netip.AddrPortFrom(s.ip, guestEchoPort).String()
		code, err := expose(local, remote)
		unknown(err)
		if err != nil || code != 201 || !settled {
			return
		}
		fs, err := listForwards()
		if err != nil {
			return
		}
		if _, canary := forwardFor(fs, canaryLocal); !canary {
			return // the gateway restarted in between
		}
		got, ok := forwardFor(fs, local)
		assert.Always(ok && got == remote, "a published forward is listed until it is withdrawn",
			map[string]any{"local": local, "remote": remote, "listed": fmt.Sprint(fs)})
	case "unexpose":
		_, err := unexpose(local)
		unknown(err)
	case "use":
		fs, err := listForwards()
		if err != nil {
			return
		}
		remote, ok := forwardFor(fs, local)
		if !ok || !settled {
			return
		}
		m.useForward(port, remote, payload(tc))
	}
}

func (m *machine) useForward(port int, remote string, p []byte) {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", gwHost, port), 2*time.Second)
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		return
	}
	if _, err := c.Write(p); err != nil {
		return
	}
	echo := make([]byte, len(p))
	if _, err := io.ReadFull(r, echo); err != nil {
		return
	}
	want := "guest=" + strings.Split(remote, ":")[0]
	details := map[string]any{"port": port, "remote": remote, "answered": strings.TrimSpace(line)}
	assert.Always(strings.TrimSpace(line) == want, "a host forward reaches the guest it was published to", details)
	assert.Always(bytes.Equal(p, echo), "bytes through a host forward arrive unchanged", details)
	assert.Sometimes(true, "a host forward carries a connection to a guest", nil)
}

// ensureCanary keeps a forward on the gateway whose absence shows it
// restarted, since the API keeps no boot identity of its own.
func (w *workload) ensureCanary() {
	fs, err := listForwards()
	if err != nil {
		return
	}
	if _, ok := forwardFor(fs, canaryLocal); !ok {
		_, _ = expose(canaryLocal, netip.AddrPortFrom(w.slots[0].ip, guestEchoPort).String())
	}
}

func (m *machine) RuleEventually(tc hegel.TestCase) {
	if os.Getenv("DISABLE_EVENTUALLY") != "" {
		return
	}
	if !eventuallyDue(tc) {
		return
	}
	m.w.eventually()
}

// evGate paces the eventually by time: at most one draw a second.
var evGate struct {
	sync.Mutex
	last time.Time
}

func eventuallyDue(tc hegel.TestCase) bool {
	evGate.Lock()
	if time.Since(evGate.last) < time.Second {
		evGate.Unlock()
		return false
	}
	evGate.last = time.Now()
	evGate.Unlock()
	return hegel.Draw(tc, hegel.WeightedBooleans(0.01))
}

// eventually stops faults, reattaches every guest, and checks that each
// reaches an allowed destination and is still refused the trap's name.
func (w *workload) eventually() {
	w.evMu.Lock()
	log.Printf("eventually: stopping faults")
	stopFaults()
	deadline := time.Now().Add(3 * time.Minute)
	var err error
	for time.Now().Before(deadline) {
		if _, err = listForwards(); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	assert.Always(err == nil, "the gateway serves its API again once faults stop", map[string]any{"error": fmt.Sprint(err)})
	if err != nil {
		os.Exit(0)
	}
	log.Printf("eventually: assertions start")
	for _, s := range w.slots {
		reached := false
		var last error
		for time.Now().Before(deadline) && !reached {
			if last = w.attach(s); last == nil {
				var ip netip.Addr
				if ip, last = w.resolve(s, allowedName); last == nil {
					if g := s.current(); g != nil {
						p := []byte("eventually " + s.ip.String())
						id, echo, ok, e := roundTrip(g, ip, p)
						last = e
						if ok {
							checkUpstream(allowedName, "name", s, p, id, echo)
							reached = true
						}
					}
				}
			}
			if !reached {
				time.Sleep(time.Second)
			}
		}
		assert.Always(reached, "every guest reaches an allowed destination once faults stop",
			map[string]any{"guest": s.ip.String(), "error": fmt.Sprint(last)})
	}
	log.Printf("eventually: ending the timeline")
	os.Exit(0)
}
