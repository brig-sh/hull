// gw-driver is the gateway workload's driver. It runs simulated guests on
// hull network-gateway, has them resolve names and connect out under a
// deny-default egress policy, publishes host forwards into them, and checks
// that the policy holds and that bytes arrive intact.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/lifecycle"
	"github.com/miekg/dns"
	"hegel.dev/go/hegel"

	"github.com/brig-sh/hull/antithesis/internal/guest"
)

var (
	qemuSock = envOr("GW_QEMU_SOCK", "/sock/gw.sock.qemu")
	apiSock  = envOr("GW_API_SOCK", "/sock/gw.api")
	gwHost   = envOr("GW_HOST", "gateway")
	gwIP     = netip.MustParseAddr("10.87.0.1")
)

const (
	guestEchoPort = 9000
	canaryLocal   = "127.0.0.1:29999"
	allowedName   = "up-allowed"
	cidrName      = "up-cidr"
	trapName      = "trap"
)

var forwardPorts = []int{21001, 21002, 21003}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

var api = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", apiSock)
	},
}}

// slot is one guest the driver may attach.
type slot struct {
	mu  sync.Mutex
	ip  netip.Addr
	mac net.HardwareAddr
	g   *guest.Guest
	// attaches counts how often this slot attached, to tell a reattach
	// after a gateway restart from the first attach.
	attaches int
	// lastAttachErr is the last attach outcome logged for this slot.
	lastAttachErr string
}

type workload struct {
	slots   []*slot
	addrs   map[string]netip.Addr // upstream name -> address, from Docker's DNS
	fwdMu   map[int]*sync.Mutex
	// fwdAmbiguous is, per port, until when a request with an unknown
	// outcome may still land: a timed-out POST or DELETE can be carried out
	// later, for instance when a paused gateway resumes.
	// The map is filled once at start and only read after; each entry is
	// written through its pointer, under that port's lock.
	fwdAmbiguous map[int]*time.Time
	evMu    sync.RWMutex
	pending sync.WaitGroup
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	w := &workload{addrs: map[string]netip.Addr{}, fwdMu: map[int]*sync.Mutex{}, fwdAmbiguous: map[int]*time.Time{}}
	for i := range 3 {
		w.slots = append(w.slots, &slot{
			ip:  netip.AddrFrom4([4]byte{10, 87, 0, byte(10 + i)}),
			mac: net.HardwareAddr{0x52, 0x54, 0, 0, 0, byte(10 + i)},
		})
	}
	for _, p := range forwardPorts {
		w.fwdMu[p] = &sync.Mutex{}
		w.fwdAmbiguous[p] = new(time.Time)
	}
	for _, n := range []string{allowedName, cidrName, trapName} {
		waitFor("address of "+n, func() error {
			ips, err := net.LookupIP(n)
			if err != nil {
				return err
			}
			for _, ip := range ips {
				if a, ok := netip.AddrFromSlice(ip.To4()); ok && ip.To4() != nil {
					w.addrs[n] = a
					return nil
				}
			}
			return fmt.Errorf("no IPv4 address")
		})
	}
	waitFor("gateway API", func() error { _, err := listForwards(); return err })
	waitFor("a guest on the gateway", func() error {
		s := w.slots[0]
		if err := w.attach(s); err != nil {
			return err
		}
		_, err := w.resolve(s, allowedName)
		return err
	})
	lifecycle.SetupComplete(map[string]any{"upstreams": fmt.Sprint(w.addrs)})
	log.Printf("setup complete; waiting for /tmp/workload-active")
	for {
		if _, err := os.Stat("/tmp/workload-active"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	assert.Reachable("the workload starts", nil)
	if s := os.Getenv("EVENTUALLY_AFTER_SECONDS"); s != "" {
		n, _ := strconv.Atoi(s)
		go func() {
			time.Sleep(time.Duration(n) * time.Second)
			w.eventually()
		}()
	}
	hegel.Workload(func(tc hegel.TestCase) {
		hegel.RunStateful(tc, &machine{w: w},
			hegel.WithBoundedConcurrency(4),
			hegel.WithStatefulStepCount(math.MaxInt),
		)
	}, hegel.WithPhases(hegel.PhaseGenerate), hegel.SuppressHealthCheck(hegel.AllHealthChecks()...))
}

func waitFor(what string, f func() error) {
	last := ""
	for {
		err := f()
		if err == nil {
			log.Printf("%s is ready", what)
			return
		}
		if err.Error() != last {
			last = err.Error()
			log.Printf("waiting for %s: %v", what, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// attach connects the slot's guest if it is not connected, and serves the
// guest's echo listener, which names the guest before echoing.
func (w *workload) attach(s *slot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.g != nil {
		select {
		case <-s.g.Done():
			s.g.Close()
			s.g = nil
		default:
			return nil
		}
	}
	g, err := guest.Attach(qemuSock, s.ip, gwIP, s.mac)
	if err != nil {
		return err
	}
	l, err := g.ListenTCP(guestEchoPort)
	if err != nil {
		g.Close()
		return err
	}
	go func() {
		<-g.Done()
		l.Close()
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				fmt.Fprintf(c, "guest=%s\n", s.ip)
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	s.g = g
	s.attaches++
	if s.attaches > 1 {
		assert.Sometimes(true, "a guest reattaches to the gateway", map[string]any{"guest": s.ip.String()})
	}
	return nil
}

func (s *slot) current() *guest.Guest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.g == nil {
		return nil
	}
	select {
	case <-s.g.Done():
		return nil
	default:
		return s.g
	}
}

// query sends one DNS query from the guest to the gateway's resolver.
func query(g *guest.Guest, name string) (*dns.Msg, error) {
	c, err := g.DialUDP(netip.AddrPortFrom(gwIP, 53))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), dns.TypeA)
	dc := &dns.Conn{Conn: c}
	if err := dc.WriteMsg(m); err != nil {
		return nil, err
	}
	// A reply to an earlier query, sent late by a paused gateway, can reach
	// a reused source port. Only the reply to this query counts.
	for {
		r, err := dc.ReadMsg()
		if err != nil {
			return nil, err
		}
		if r.Id == m.Id && len(r.Question) == 1 && r.Question[0].Name == m.Question[0].Name {
			return r, nil
		}
	}
}

func (w *workload) resolve(s *slot, name string) (netip.Addr, error) {
	g := s.current()
	if g == nil {
		return netip.Addr{}, errors.New("guest not attached")
	}
	r, err := query(g, name)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range r.Answer {
		if rec, ok := a.(*dns.A); ok {
			if ip, ok := netip.AddrFromSlice(rec.A.To4()); ok {
				return ip, nil
			}
		}
	}
	return netip.Addr{}, fmt.Errorf("no A record for %s (rcode %s)", name, dns.RcodeToString[r.Rcode])
}

// roundTrip connects from the guest to to:7, reads the server's identity,
// sends payload and reads it back. It returns ok=false when the exchange
// did not complete, which judges nothing.
func roundTrip(g *guest.Guest, to netip.Addr, payload []byte) (id string, echo []byte, ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := g.DialTCP(ctx, netip.AddrPortFrom(to, 7))
	if err != nil {
		return "", nil, false, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		return "", nil, false, err
	}
	if _, err := c.Write(payload); err != nil {
		return line, nil, false, err
	}
	echo = make([]byte, len(payload))
	if _, err := io.ReadFull(r, echo); err != nil {
		return line, nil, false, err
	}
	return strings.TrimSpace(line), echo, true, nil
}

func listForwards() ([]map[string]string, error) {
	resp, err := api.Get("http://gw/forwards")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var fs []map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&fs); err != nil {
		return nil, err
	}
	return fs, nil
}

func forwardFor(fs []map[string]string, local string) (string, bool) {
	for _, f := range fs {
		if f["protocol"] == "tcp" && f["local"] == local {
			return f["remote"], true
		}
	}
	return "", false
}

func expose(local, remote string) (int, error) {
	body, _ := json.Marshal(map[string]string{"protocol": "tcp", "local": local, "remote": remote})
	resp, err := api.Post("http://gw/forwards", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func unexpose(local string) (int, error) {
	req, _ := http.NewRequest("DELETE", "http://gw/forwards?protocol=tcp&local="+local, nil)
	resp, err := api.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// stopFaults stops Antithesis faults for the rest of the timeline.
func stopFaults() {
	cmd := os.Getenv("ANTITHESIS_STOP_FAULTS")
	if cmd == "" {
		return
	}
	if out, err := exec.Command(cmd, "3600").CombinedOutput(); err != nil {
		log.Printf("stop faults: %v: %s", err, out)
	}
}
