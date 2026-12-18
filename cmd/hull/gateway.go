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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/brig-sh/hull/internal/netgw"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/urfave/cli/v3"
)

// networkGatewayCommand runs a user-mode network gateway (gvisor netstack)
// that gives each guest its single NIC: service-to-service switching, NAT
// egress to the outside world, DNS, and host-side port forwarding — all in
// one userspace process, with no entitlements and no root.
//
// This exists because Apple's NAT attachment isolates guests from each other
// (kernel bridge PRIVATE ports) and bridged mode needs the Apple-managed
// com.apple.vm.networking entitlement.
//
// Members connect to a UNIX stream control socket and pass one end of a
// socketpair(AF_UNIX, SOCK_DGRAM) via SCM_RIGHTS; each datagram is one
// Ethernet frame (the vfkit transport). The member's port lives until the
// control connection closes, which ties it to the VMM process lifetime. A
// process instance's OCI hook on Linux passes a tap device the same way; it
// carries the same frames and lives as long as the device does.
//
// With --project it is also the project supervisor: the same process already
// has the right lifetime for restart policies, so it polls the project's
// instances and re-runs the ones that disappeared.
func networkGatewayCommand() *cli.Command {
	return &cli.Command{
		Name:   "network-gateway",
		Usage:  "run the user-mode network gateway that compose and hull run --gateway-sock use",
		Hidden: true,
		Description: strings.TrimSpace(`
Egress filtering is off unless --egress-default is given. With it, every
connection a guest opens to the outside world is checked: deny rules beat
allow rules beat the default.

A cidr rule is matched against the address the connection is opened to. A
host rule is a glob matched against the name the guest asks this gateway's
resolver for, and is enforced on the addresses that resolver hands back.

Under --egress-default deny the resolver answers only names an allow glob
covers, and refuses the rest. A guest can then reach nothing it did not
resolve here, which is also why traffic sent straight to an IP,
DNS-over-HTTPS and DNS-over-TLS do not get out.

Under --egress-default allow, a host deny is best effort: traffic sent
straight to an IP never asks for a name, so it is not covered. A cidr deny
is airtight.

A rule naming one host is re-resolved every --egress-refresh, so a name whose
addresses rotate keeps working for a guest that cached one of them. A glob
cannot be resolved ahead of a query and stays driven by what guests ask for.

Rules are checked at startup and the gateway refuses to start on one it
cannot parse, rather than enforce part of what was asked for.

A policy belongs to this gateway, not to a guest. Every microVM behind it
answers to all of these rules, and no rule can name one member. A sandbox
that needs an egress policy of its own needs a gateway of its own, so run
one gateway per sandbox.

Two things this does not do. It does not separate one guest from another:
guests share a switch, and traffic between them never reaches the filter.
And --forward is ingress, not egress; it exposes a guest port on the host
and no egress rule applies to it.

With --api the gateway serves /forwards on that socket, which publishes a
guest port and withdraws it again while the guest is running. GET lists what
is published, POST takes {protocol, local, remote}, and DELETE takes protocol
and local as query parameters.

With --api the gateway also serves /egress, which puts another egress policy
in force until a deadline and then goes back to the one it started with. PUT
takes {default, allow, deny, until}: the rules are spelled as --egress-allow
and --egress-deny are, and until is an RFC 3339 time in the future and no
more than 24 hours ahead. A second PUT replaces the first, deadline and all.
DELETE goes back now. Diverts stay as the gateway started with them. At each
change every open connection is judged again under the policy now in force
and closed if it does not allow it. A gateway started without
--egress-default refuses PUT /egress with 409. Everything else about a
running gateway is read once at startup.

IPv6 is dropped outright. The netstack does not forward IPv6 yet, so no
guest reaches the outside world over it, with or without a policy.

--divert host:port=socket hands every guest TCP connection to one of the
host's addresses on that port to the Unix socket, and never dials it. The
gateway writes one line first,
"BRIG-DIVERT/1 <dst-ip> <dst-port> <src-ip> <src-port>", then relays the
guest's bytes both ways unchanged. The host's addresses are every address
this gateway resolved it to: at start, every --egress-refresh, and on each
guest query. A diverted connection skips the egress policy, and a diverted
name is answered even under --egress-default deny. If the socket cannot be
connected, the guest connection is reset. UDP to a diverted destination is
dropped. With --api, GET /diverts lists the diverts and their counters.

The gateway's own address (--gateway-ip) is never dialed. Its DNS port and
the ports a --divert names are served, and every other connection to it is
reset (TCP) or dropped (UDP).`),
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "socket", Required: true, Usage: "control socket path (required)"},
			&cli.StringFlag{Name: "api", Usage: "HTTP API socket path (probe, leases, /forwards, /diverts, /members and /egress)"},
			&cli.StringFlag{Name: "qemu-socket", Usage: "unix socket for the QEMU stream netdev, used by both the QEMU and HVI backends (default: --socket plus .qemu)"},
			&cli.StringFlag{Name: "subnet", Value: "10.87.0.0/24", Usage: "virtual subnet CIDR"},
			&cli.StringFlag{Name: "gateway-ip", Value: "10.87.0.1", Usage: "gateway IP on the subnet"},
			&cli.StringSliceFlag{Name: "forward", Usage: "host port forward, hostaddr:port=guestip:port (repeatable)"},
			&cli.StringSliceFlag{Name: "host", Usage: "static DNS A record served by the gateway, name=ip (repeatable)"},
			&cli.StringFlag{Name: "egress-default", Usage: "verdict for a connection no egress rule matches, allow or deny; without it egress is unfiltered"},
			&cli.StringSliceFlag{Name: "egress-allow", Usage: "egress allow rule, host=<glob> or cidr=<cidr> (repeatable)"},
			&cli.StringSliceFlag{Name: "egress-deny", Usage: "egress deny rule, host=<glob> or cidr=<cidr> (repeatable)"},
			&cli.DurationFlag{Name: "egress-refresh", Value: egressRefreshDefault, Usage: "how often to re-resolve the named hosts in the egress rules, so a name whose addresses rotate keeps working; 0 disables"},
			&cli.StringSliceFlag{Name: "divert", Usage: "hand guest TCP connections to host:port to a unix socket instead of dialing them, host:port=/abs/socket (repeatable)"},
			&cli.StringFlag{Name: "project", Usage: "compose project to supervise (enables restart policies)"},
			&cli.DurationFlag{Name: "supervise-interval", Value: supervisorPollInterval, Usage: "liveness poll interval of the supervision loop"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			// Parse the policy before anything else starts: a rule the
			// gateway cannot make sense of has to stop it, not degrade it.
			policy, err := netgw.ParseEgressPolicy(cmd.String("egress-default"), cmd.StringSlice("egress-allow"), cmd.StringSlice("egress-deny"))
			if err != nil {
				return err
			}
			diverts, err := netgw.ParseDiverts(cmd.StringSlice("divert"))
			if err != nil {
				return err
			}
			for _, d := range diverts {
				if err := checkUnixSocketPathRemedy("--divert", d.Socket, "pass a shorter --divert socket path"); err != nil {
					return err
				}
			}
			var forwards []netgw.Forward
			for _, f := range cmd.StringSlice("forward") {
				forward, err := netgw.ParseForward(f)
				if err != nil {
					return err
				}
				forwards = append(forwards, forward)
			}
			// Restart policies are honored only for a project: a gateway
			// started by hand has no project state to supervise.
			var sup *supervisor
			if project := cmd.String("project"); project != "" {
				s, err := newProjectSupervisor(cmd, project, cmd.Duration("supervise-interval"))
				if err != nil {
					return fmt.Errorf("failed to start supervision of project %q: %w", project, err)
				}
				sup = s
			}
			// hull run dials qemuGatewaySock(--gateway-sock) for qemu and hvi
			// members, so a gateway that does not listen there by default
			// cannot be joined by those backends at all.
			qemuSock := cmd.String("qemu-socket")
			if qemuSock == "" {
				qemuSock = qemuGatewaySock(cmd.String("socket"))
			}
			return runGateway(ctx, cmd.String("socket"), cmd.String("api"), qemuSock, cmd.String("subnet"), cmd.String("gateway-ip"), forwards, cmd.StringSlice("host"), policy, cmd.Duration("egress-refresh"), diverts, sup)
		},
	}
}

// gatewayShutdownGrace bounds how long the daemon waits for an in-flight
// restart to finish before exiting anyway. A restart is one VM boot, so a
// few seconds beyond the usual boot time suffices; exceeding it is reported
// rather than waited out, because the caller has its own deadline.
const gatewayShutdownGrace = 20 * time.Second

// egressRefreshDefault is how often a named host in the egress rules is
// re-resolved. Short enough to follow a rotating record set well inside the
// window a guest might hold an address for, long enough that a gateway with a
// handful of rules is not a source of DNS traffic worth noticing.
const egressRefreshDefault = 30 * time.Second

func runGateway(ctx context.Context, sockPath, apiPath, qemuSockPath, subnet, gatewayIP string, forwards []netgw.Forward, hosts []string, policy *netgw.Policy, egressRefresh time.Duration, diverts []netgw.Divert, sup *supervisor) error {
	// Serve service names from the gateway's DNS in addition to the
	// /etc/hosts injection, so images that bypass /etc/hosts keep working.
	// Non-matching queries fall through to the host resolver.
	//
	// This reaches a guest only if the guest resolves against the gateway.
	// Unikernels placed by urunc do not: NetDevParams carries no DNS field,
	// so urunc renders a fixed 8.8.8.8 and the records below are invisible
	// to them. run warns when it sees that rendering. Giving them these
	// records needs a DNS field on urunc's NetDevParams defaulting to the
	// gateway address.
	// The directory of the API socket is settled before any socket is
	// bound, so a refusal leaves no half-started gateway behind.
	if err := prepareAPISocketDir(apiPath); err != nil {
		return err
	}
	var records []gvntypes.Record
	for _, h := range hosts {
		parts := strings.SplitN(h, "=", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid --host %q, expected name=ip", h)
		}
		ip := net.ParseIP(parts[1])
		if ip == nil {
			return fmt.Errorf("invalid --host %q: %q is not an IP", h, parts[1])
		}
		records = append(records, gvntypes.Record{Name: parts[0], IP: ip})
	}
	dns := []gvntypes.Zone{}
	if len(records) > 0 {
		dns = append(dns, gvntypes.Zone{Name: ".", Records: records})
	}

	vn, err := netgw.New(netgw.Config{
		MTU:               1500,
		Subnet:            subnet,
		GatewayIP:         gatewayIP,
		GatewayMacAddress: "5a:94:ef:e4:0c:dd",
		Forwards:          forwards,
		DNSZones:          dns,
		Egress:            policy,
		EgressRefresh:     egressRefresh,
		Diverts:           diverts,
	})
	if err != nil {
		return fmt.Errorf("failed to create virtual network: %w", err)
	}

	// Keep the named hosts in the rules resolved for as long as the gateway
	// runs, so the policy follows a name whose addresses rotate.
	netCtx, stopNet := context.WithCancel(ctx)
	defer stopNet()
	vn.Start(netCtx)

	l, err := claimUnixSocket(sockPath)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	log.Infof("network-gateway on %s (subnet %s, gw %s, %d forwards, %d diverts, %s)", sockPath, subnet, gatewayIP, len(forwards), len(diverts), policy.Summary())

	// Probe API: the gateway is the only process that can dial into the
	// virtual network, so TCP healthchecks run here.
	if apiPath != "" {
		apiL, err := claimOwnerOnlyUnixSocket(apiPath)
		if err != nil {
			return err
		}
		defer func() { _ = apiL.Close() }()
		mux := http.NewServeMux()
		mux.HandleFunc("/probe/tcp", func(w http.ResponseWriter, r *http.Request) {
			addr := r.URL.Query().Get("addr")
			if addr == "" {
				http.Error(w, "missing addr", http.StatusBadRequest)
				return
			}
			dialCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			conn, err := vn.DialContextTCP(dialCtx, addr)
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			_ = conn.Close()
			w.WriteHeader(http.StatusOK)
		})
		// Leases, as gvisor-tap-vsock's own mux serves them: the address a
		// guest was given, keyed by address. A runtime that configured a
		// guest statically reads this to find out whether the guest agreed.
		mux.HandleFunc("/leases", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(vn.Leases())
		})
		mux.Handle("/forwards", forwardsHandler(vn))
		mux.HandleFunc("/diverts", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(vn.Diverts())
		})
		mux.Handle("GET /members", membersHandler(vn))
		mux.Handle("/egress", egressHandler(vn))
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.Serve(apiL) }()
	}

	// QEMU members connect directly with a stream netdev
	// (-netdev stream,addr.type=unix,addr.path=...) — length-prefixed
	// Ethernet frames, no fd passing; the member lives until QEMU closes
	// the connection.
	// Note the lifetime asymmetry with vfkit members: a vfkit member's port
	// is pinned by the control-connection fd held by its VMM process, while
	// a QEMU stream member is tracked only by connection state — a wedged
	// QEMU holding the connection open keeps a dead member in the switch.
	if qemuSockPath != "" {
		qemuL, err := claimUnixSocket(qemuSockPath)
		if err != nil {
			return err
		}
		defer func() { _ = qemuL.Close() }()
		go func() {
			for {
				conn, err := qemuL.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					m, ok := memberConn(c, probeWindow)
					if !ok {
						log.Debug("gateway: a connection to the qemu socket closed before its first frame")
						return
					}
					log.Debug("gateway: qemu member joined")
					err := vn.AcceptQemu(ctx, m)
					if err != nil && ctx.Err() == nil {
						log.WithError(err).Debug("gateway: qemu member ended")
					}
					log.Debug("gateway: qemu member left")
				}(conn)
			}
		}()
	}

	// Supervision starts only once the switch is serving: a service restarted
	// before that would have nothing to join.
	//
	// Shutdown runs through one ctx for both the supervised and unsupervised
	// cases, so runGateway's defers (the probe API socket among them, which
	// nothing else removes) always run, and a second TERM is not swallowed by
	// a handler blocked in the grace.
	sigCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	if sup != nil {
		// A restart mid-flight must not be abandoned: the child 'run' is
		// setpgid, so it would survive and leave an orphan VM that teardown
		// can no longer see, and its deterministic instance name would then
		// make the project's next 'up' fail on a duplicate. Cancel the
		// supervisor and wait for the boot it started, so its own post-boot
		// undo runs; on expiry, kill the child rather than leave it running.
		done := make(chan struct{})
		log.Infof("network-gateway: supervising project instances every %s", sup.interval)
		go func() {
			defer close(done)
			sup.run(sigCtx)
		}()
		defer func() {
			select {
			case <-done:
			case <-time.After(gatewayShutdownGrace):
				log.Warn("network-gateway: supervision did not stop within the grace period; killing the restart in flight")
				sup.killInFlight()
			}
		}()
	}

	go func() {
		<-sigCtx.Done()
		// Unblock Accept so the loop below returns and every defer runs.
		// Close removes the socket before it gives up the claim, so nothing
		// is left for the defers to remove once another gateway can claim
		// the path.
		_ = l.Close()
	}()

	for {
		conn, err := l.Accept()
		if err != nil {
			// The goroutine above closes the listener to unblock this Accept,
			// so a closed listener after a signal is the shutdown working.
			// Returned as an error it leaves every clean stop reporting
			// "use of closed network connection" and a non-zero exit.
			if sigCtx.Err() != nil && errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go handleGatewayMember(ctx, vn, conn.(*net.UnixConn))
	}
}

// probeWindow is how long the gateway waits for the first byte of a
// connection to its QEMU socket before it hands the connection to the switch.
// A guest's VMM connects well before the guest's kernel sends a frame, so a
// member is served from the end of the window at the latest, before it has
// anything to send or to be sent.
var probeWindow = 500 * time.Millisecond

// memberConn tells a member's connection to the QEMU socket from a readiness
// probe, which hull run, brig and anything else that checks the gateway is up
// make: they connect and close without sending a frame. gvisor-tap-vsock's
// switch logs every stream that ends before its first frame as an error, and
// lists it as a member until then, so a probe would put an error in the
// gateway's log on every boot and a member that is not one in /members.
//
// It reads the first byte, for window at most, and reports false when the
// connection ends before one arrives. Otherwise it returns a connection that
// reads that byte first, or c itself when none came in the window.
func memberConn(c net.Conn, window time.Duration) (net.Conn, bool) {
	err := c.SetReadDeadline(time.Now().Add(window))
	if err != nil {
		return c, true
	}
	first := make([]byte, 1)
	n, err := c.Read(first)
	_ = c.SetReadDeadline(time.Time{})
	if n == 1 {
		return &replayConn{Conn: c, r: io.MultiReader(bytes.NewReader(first), c)}, true
	}
	if errors.Is(err, io.EOF) {
		return nil, false
	}
	return c, true
}

// replayConn is a connection whose reads come from r, which starts with what
// memberConn read ahead of the switch.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// memberLister is what membersHandler asks of the gateway, so a test can
// stand in for a netgw.Network.
type memberLister interface {
	Members() []netgw.Member
}

// membersHandler answers GET /members with the guests on the gateway, which
// a caller that shares one gateway between guests reads to tell whether it
// can stop it. The process table cannot answer that; netgw.Member says why.
func membersHandler(src memberLister) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(src.Members())
	})
}

// qemuGatewaySock derives the QEMU stream socket path from the control
// socket path — the one place this convention lives.
func qemuGatewaySock(controlSock string) string {
	return controlSock + ".qemu"
}

// forwardsHandler serves the gateway's host port forwards: what is published,
// and the two verbs that change it.
//
//	GET    /forwards                              every forward, as JSON
//	POST   /forwards  {protocol, local, remote}   publish one
//	DELETE /forwards?protocol=tcp&local=addr:port withdraw one
//
// A forward can change on a running gateway, as can the egress policy for a
// while (see egressHandler). The network is read once at startup, so a caller
// that wants it changed restarts the gateway; a caller that wants a port
// published does not, because restarting drops every member of the network
// and the guest whose port this is would be one of them.
//
// Publishing a port is widening the boundary of the sandbox behind it, so the
// endpoint reports what it did rather than only that it worked: the forward
// comes back on the response, and the conflict cases are told apart. A local
// address already taken is 409, one nothing holds is 404, and a request the
// gateway cannot parse is 400.
func forwardsHandler(vn forwarder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(vn.Forwards())
		case http.MethodPost:
			var f netgw.Forward
			if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			installed, err := vn.Expose(f)
			if err != nil {
				http.Error(w, err.Error(), forwardStatus(err))
				return
			}
			// What was installed, not what was asked for: a request that left
			// the protocol out is answered with the tcp it actually got, so
			// this and a later GET cannot describe one forward two ways.
			log.Infof("network-gateway: published %s", installed)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(installed)
		case http.MethodDelete:
			gone, err := vn.Unexpose(r.URL.Query().Get("protocol"), r.URL.Query().Get("local"))
			if err != nil {
				http.Error(w, err.Error(), forwardStatus(err))
				return
			}
			log.Infof("network-gateway: withdrew %s", gone)
			_ = json.NewEncoder(w).Encode(gone)
		default:
			http.Error(w, "use GET, POST or DELETE", http.StatusMethodNotAllowed)
		}
	})
}

// forwarder is what the endpoint needs of a gateway's network: the three
// operations on its host port forwards, and nothing else.
//
// An interface rather than *netgw.Network, so that a test of this handler does
// not stand up a netstack. Building one starts the DHCP and DNS servers and
// their goroutines, and those live as long as the test binary -- enough of
// them in one package to perturb a test elsewhere in it that measures elapsed
// time, which is what happened to the sampler test.
type forwarder interface {
	Expose(netgw.Forward) (netgw.Forward, error)
	Unexpose(protocol, local string) (netgw.Forward, error)
	Forwards() []netgw.Forward
}

// forwardStatus maps a forwarding failure to the status a caller can act on.
// Anything that is neither a conflict nor a miss is the gateway's own
// failure to install a forward it accepted.
func forwardStatus(err error) int {
	switch {
	case errors.Is(err, netgw.ErrForwardExists):
		return http.StatusConflict
	case errors.Is(err, netgw.ErrForwardNotFound):
		return http.StatusNotFound
	case errors.Is(err, netgw.ErrForwardInvalid):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// egressSwap is the body of PUT /egress. The rules are spelled as the
// --egress-allow and --egress-deny values are, and until is RFC 3339.
type egressSwap struct {
	Default string   `json:"default"`
	Allow   []string `json:"allow"`
	Deny    []string `json:"deny"`
	Until   string   `json:"until"`
}

// egressSwapper is what the endpoint needs of a gateway's network. An
// interface for the reason forwarder is one.
type egressSwapper interface {
	SwapEgress(def string, allow, deny []string, until time.Time) error
	RevertEgress()
}

// egressBodyLimit bounds a PUT /egress body. A policy is a handful of rules.
const egressBodyLimit = 1 << 20

// egressHandler serves the gateway's egress swap.
//
//	PUT    /egress  {default, allow, deny, until}  put a policy in force until until
//	DELETE /egress                                 go back to the policy at start, now
//
// The gateway keeps the deadline and the policy it started with itself, and
// goes back on its own when the deadline comes. A refusal is a 4xx with a
// one-line reason in the body: 409 for a gateway started with no egress
// policy, which has nothing to go back to, and 400 for a request it will not
// take. A field the gateway does not know is refused rather than ignored, so
// a misspelled rule list is not quietly dropped from a policy.
func egressHandler(vn egressSwapper) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			var req egressSwap
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, egressBodyLimit))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				http.Error(w, "cannot parse the egress swap: "+err.Error(), http.StatusBadRequest)
				return
			}
			if err := dec.Decode(&struct{}{}); err != io.EOF {
				http.Error(w, "cannot parse the egress swap: more than one JSON value in the body", http.StatusBadRequest)
				return
			}
			if req.Until == "" {
				http.Error(w, "the egress swap has no until", http.StatusBadRequest)
				return
			}
			until, err := time.Parse(time.RFC3339, req.Until)
			if err != nil {
				http.Error(w, fmt.Sprintf("until %q is not an RFC 3339 time", req.Until), http.StatusBadRequest)
				return
			}
			if err := vn.SwapEgress(req.Default, req.Allow, req.Deny, until); err != nil {
				http.Error(w, err.Error(), egressStatus(err))
				return
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			vn.RevertEgress()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "use PUT or DELETE", http.StatusMethodNotAllowed)
		}
	})
}

// egressStatus maps a refused swap to the status a caller can act on.
func egressStatus(err error) int {
	switch {
	case errors.Is(err, netgw.ErrEgressUnfiltered):
		return http.StatusConflict
	case errors.Is(err, netgw.ErrEgressInvalid):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}
