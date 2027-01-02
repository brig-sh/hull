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

//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/brig-sh/hull/internal/netgw"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"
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
// control connection closes, which ties it to the VMM process lifetime.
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
and local as query parameters. With protocol unix, local is the absolute path
of a socket the gateway makes, mode 0600, and removes when it stops.

With --api the gateway also serves /egress, which puts another egress policy
in force until a deadline and then goes back to the one it started with. PUT
takes {default, allow, deny, until}: the rules are spelled as --egress-allow
and --egress-deny are, and until is an RFC 3339 time in the future and no
more than 24 hours ahead. A second PUT replaces the first, deadline and all.
DELETE goes back now. Diverts stay as the gateway started with them. At each
change every open connection is judged again under the policy now in force
and closed if it does not allow it. A gateway started without
--egress-default refuses PUT /egress with 409. Everything else about a
running gateway is read once at startup, but for the cut.

With --api the gateway also serves /cut, which takes the network away from
every guest and gives it back. PUT cuts, DELETE restores and GET asks; each
answers {"cut": true|false}. While cut no frame passes to or from a guest,
and the open connections out of the virtual network, diverted ones among them,
are closed. It works with no egress policy, and no egress swap, revert or
deadline lifts it. A restore removes only the cut. --cut starts the gateway
already cut. The gateway keeps no record of a cut across a restart. A
published port keeps its host listener, and bytes the gateway had already read
from a guest may still reach the host side of that connection.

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
		// urfave/cli splits a slice flag's value on commas unless told not
		// to, and a socket path may hold one. Split, the path loses its end
		// and the error quotes half of what was passed.
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "socket", Required: true, Usage: "control socket path (required)"},
			&cli.StringFlag{Name: "api", Usage: "HTTP API socket path (probe, leases, /forwards, /diverts, /members, /egress and /cut)"},
			&cli.StringFlag{Name: "qemu-socket", Usage: "unix socket for the QEMU stream netdev, used by both the QEMU and HVI backends (default: --socket plus .qemu)"},
			&cli.StringFlag{Name: "subnet", Value: "10.87.0.0/24", Usage: "virtual subnet CIDR"},
			&cli.StringFlag{Name: "gateway-ip", Value: "10.87.0.1", Usage: "gateway IP on the subnet"},
			&cli.StringSliceFlag{Name: "forward", Usage: "host port forward, hostaddr:port=guestip:port, or unix:/abs/socket=guestip:port for a socket only this user can open (repeatable)"},
			&cli.StringSliceFlag{Name: "host", Usage: "static DNS A record served by the gateway, name=ip (repeatable)"},
			&cli.StringFlag{Name: "egress-default", Usage: "verdict for a connection no egress rule matches, allow or deny; without it egress is unfiltered"},
			&cli.StringSliceFlag{Name: "egress-allow", Usage: "egress allow rule, host=<glob> or cidr=<cidr> (repeatable)"},
			&cli.StringSliceFlag{Name: "egress-deny", Usage: "egress deny rule, host=<glob> or cidr=<cidr> (repeatable)"},
			&cli.DurationFlag{Name: "egress-refresh", Value: egressRefreshDefault, Usage: "how often to re-resolve the named hosts in the egress rules, so a name whose addresses rotate keeps working; 0 disables"},
			&cli.StringSliceFlag{Name: "divert", Usage: "hand guest TCP connections to host:port to a unix socket instead of dialing them, host:port=/abs/socket (repeatable)"},
			&cli.BoolFlag{Name: "cut", Usage: "start with the network cut, before any guest joins; DELETE /cut on --api restores it"},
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
			return runGateway(ctx, cmd.String("socket"), cmd.String("api"), qemuSock, cmd.String("subnet"), cmd.String("gateway-ip"), forwards, cmd.StringSlice("host"), policy, cmd.Duration("egress-refresh"), diverts, cmd.Bool("cut"), sup)
		},
	}
}

// gatewayCapabilities is what this build's network-gateway can do, as
// `hull version --json` reports it under capabilities.gateway.
//
// Without it a caller reads --help for a flag name, or starts the gateway with
// a bad --divert and tells the errors apart, and rewording an error breaks
// it. Each value here is read from the gateway command and the code its flags
// feed, never written down on its own, so the report cannot say a build does
// what it does not.
//
// Keys are only ever added. A caller reads a missing key as false.
type gatewayCapabilities struct {
	// API is --api, the HTTP socket for the probe, the leases, /forwards and
	// /diverts. A gateway of this build also serves /members there, which
	// has no key of its own: a caller asks it of a gateway already running,
	// which an older hull may have started, so a key for this binary could
	// say yes to a gateway that answers 404. A caller reads that 404 as no
	// /members.
	API bool `json:"api"`
	// EgressDefault is --egress-default and the egress policy it turns on.
	EgressDefault bool `json:"egressDefault"`
	// Divert is --divert.
	Divert bool `json:"divert"`
	// DivertLinkLocal is a --divert of a 169.254.0.0/16 literal. An older
	// gateway reset link-local before it matched a divert, and its parser
	// refused such a divert for that reason. The value here is read from
	// the parser: it is true when the parser takes the literal. The
	// forwarder's ordering is not asked; it changed in the same commit as
	// the parser and has its own test in internal/netgw.
	DivertLinkLocal bool `json:"divertLinkLocal"`
	// Cut is --cut and the /cut route.
	Cut bool `json:"cut"`
	// ForwardUnix is a --forward, and a POST to /forwards, whose local end is
	// a Unix socket. The value is read from the parser both go through.
	ForwardUnix bool `json:"forwardUnix"`
}

// linkLocalDivert is the --divert the report asks the gateway's own parser
// about. 169.254.169.254 is the metadata service, the address the link-local
// reset exists for, so a parser that takes it takes the range.
const linkLocalDivert = "169.254.169.254:80=/divert.sock"

// unixForward is the --forward the report asks the gateway's own parser about.
const unixForward = "unix:/forward.sock=10.87.0.2:80"

// gatewayCapabilitiesOf reads the capabilities of gw, a network-gateway
// command. It parses one --divert and one --forward value and starts nothing.
func gatewayCapabilitiesOf(gw *cli.Command) gatewayCapabilities {
	has := func(name string) bool {
		for _, f := range gw.Flags {
			if slices.Contains(f.Names(), name) {
				return true
			}
		}
		return false
	}
	c := gatewayCapabilities{
		API:           has("api"),
		EgressDefault: has("egress-default"),
		Divert:        has("divert"),
		Cut:           has("cut"),
	}
	if c.Divert {
		_, err := netgw.ParseDiverts([]string{linkLocalDivert})
		c.DivertLinkLocal = err == nil
	}
	if has("forward") {
		_, err := netgw.ParseForward(unixForward)
		c.ForwardUnix = err == nil
	}
	return c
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

func runGateway(ctx context.Context, sockPath, apiPath, qemuSockPath, subnet, gatewayIP string, forwards []netgw.Forward, hosts []string, policy *netgw.Policy, egressRefresh time.Duration, diverts []netgw.Divert, cut bool, sup *supervisor) error {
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
		ListenUnix:        claimForwardSocket,
		DNSZones:          dns,
		Egress:            policy,
		EgressRefresh:     egressRefresh,
		Diverts:           diverts,
		Cut:               cut,
	})
	if err != nil {
		return fmt.Errorf("failed to create virtual network: %w", err)
	}
	defer vn.Close()
	defer vn.CloseUnixForwards()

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
	cutState := ""
	if cut {
		cutState = ", network cut"
	}
	log.Infof("network-gateway on %s (subnet %s, gw %s, %d forwards, %d diverts, %s%s)", sockPath, subnet, gatewayIP, len(forwards), len(diverts), policy.Summary(), cutState)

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
		mux.Handle("/cut", cutHandler(vn))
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

// handleGatewayMember receives the member's datagram socket via SCM_RIGHTS
// and serves it as a vfkit-protocol endpoint (one Ethernet frame per
// datagram) until the member disappears.
func handleGatewayMember(ctx context.Context, vn *netgw.Network, conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()

	dataFD, err := recvFD(conn)
	if err != nil {
		log.WithError(err).Warn("gateway: failed to receive member fd")
		return
	}
	f := os.NewFile(uintptr(dataFD), "vm-port")
	defer func() { _ = f.Close() }()
	fileConn, err := net.FileConn(f)
	if err != nil {
		log.WithError(err).Warn("gateway: fd is not a socket")
		return
	}
	defer func() { _ = fileConn.Close() }()
	log.Debug("gateway: member joined")

	memberCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The control connection closing (VMM exit) tears the member down.
	go func() {
		one := make([]byte, 1)
		for {
			if _, err := conn.Read(one); err != nil {
				break
			}
		}
		cancel()
	}()
	// Cancelling memberCtx does not interrupt the switch: it checks the
	// context only between frames, and waits for the next one in a read on
	// fileConn. A datagram socket has no end of stream, so that read need not
	// fail when vz-runner exits. Closing fileConn makes it fail, and
	// AcceptVfkit returns, which is when the gateway forgets the member's MAC.
	// A member kept past its VMM leaves the gateway sending a restarted
	// guest's frames to that MAC.
	stop := context.AfterFunc(memberCtx, func() { _ = fileConn.Close() })
	defer stop()

	if err := vn.AcceptVfkit(memberCtx, fileConn); err != nil && memberCtx.Err() == nil {
		log.WithError(err).Debug("gateway: member connection ended")
	}
	log.Debug("gateway: member left")
}

// recvFD reads one file descriptor passed via SCM_RIGHTS.
func recvFD(conn *net.UnixConn) (int, error) {
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return -1, err
	}
	if flags&unix.MSG_CTRUNC != 0 {
		return -1, fmt.Errorf("control message truncated")
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		return -1, fmt.Errorf("no control message: %v", err)
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) == 0 {
		return -1, fmt.Errorf("no fd in control message: %v", err)
	}
	syscall.CloseOnExec(fds[0])
	return fds[0], nil
}

// claimUnixSocket listens on path, refusing to steal it from a live process.
// Three dial outcomes are conclusive, and only these three:
//
//	nil            something answered, so another gateway owns the path
//	ECONNREFUSED   the socket file outlived its listener, so it is stale
//	ENOENT         nothing is at the path, so there is nothing to remove
//
// Every other outcome means only that we could not reach the socket, which
// is not the same as proof that nobody is listening — EACCES because a
// directory on the way is not searchable, or because the socket's own mode
// was changed; ENOTSOCK because something that is not a socket sits at the
// path; a dial that times out. A live gateway we cannot dial looks exactly
// like a stale file, so an outcome we cannot classify refuses instead of
// removing. Refusing is recoverable and says why; unlinking the socket a
// running gateway is serving is not, and it detaches that gateway from its
// own address while it keeps running.
//
// The honest limit of dialling: on BSD a full accept queue also refuses, so
// a wedged-but-live gateway can still read as stale. Narrowing "unreachable"
// to "refused" does not make dialling a sound liveness test.
func claimUnixSocket(path string) (net.Listener, error) {
	// Deciding a socket is stale, removing it and binding a new one are three
	// steps, and two gateways starting together on a crashed one's socket
	// could interleave them: the second removed the socket the first had just
	// bound, and both ended up listening, the first on a path nobody could
	// reach. The claim lock makes the three steps one, and is held for as long
	// as the listener is open.
	const remedy = "move the store to a shorter path (--store-dir) or use a shorter instance name"
	if err := checkClaimableSocketPath("gateway", path, remedy); err != nil {
		return nil, err
	}
	lock, err := lockSocketClaim(path)
	if err != nil {
		return nil, err
	}
	if err := clearStaleUnixSocket("gateway", path, remedy); err != nil {
		unlockSocketClaim(lock)
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		unlockSocketClaim(lock)
		return nil, fmt.Errorf("failed to listen on %s: %w", path, err)
	}
	return newClaimedListener(l.(*net.UnixListener), path, lock), nil
}

// claimedListener is a listener on a socket this process claimed. It holds
// the claim's lock until it is closed.
type claimedListener struct {
	*net.UnixListener
	path    string
	lock    *os.File
	keep    bool
	release sync.Once
}

// newClaimedListener wraps l, a listener whose socket is at path, with the
// claim lock. The listener's own unlink is turned off: l may be bound at a
// staging name, and Close removes path itself, by name, while it still holds
// the claim.
func newClaimedListener(l *net.UnixListener, path string, lock *os.File) *claimedListener {
	l.SetUnlinkOnClose(false)
	return &claimedListener{UnixListener: l, path: path, lock: lock}
}

// SetUnlinkOnClose sets whether Close removes the socket. It does by default.
func (l *claimedListener) SetUnlinkOnClose(unlink bool) { l.keep = !unlink }

// Close closes the listener, removes the socket and only then gives up the
// claim. Anything removed after the claim is free can be the socket of the
// next gateway to claim the path.
//
// It can be called more than once, and at once: an http.Server closes the
// API listener when it stops, and the gateway closes it again on its way out.
func (l *claimedListener) Close() error {
	err := l.UnixListener.Close()
	l.release.Do(func() {
		if !l.keep {
			if rmErr := os.Remove(l.path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && err == nil {
				err = rmErr
			}
		}
		unlockSocketClaim(l.lock)
		socketClaimReleased(l.path)
	})
	return err
}

// socketClaimReleased runs once a claimed listener has given up its claim.
// Tests replace it to claim the path again in that gap.
var socketClaimReleased = func(string) {}

// socketClaimSuffix names the claim file beside a socket. Not ".lock": brig
// takes a blocking flock on <gateway socket>.lock around starting and
// stopping its shared gateway, and a gateway holding that file for its whole
// life would have brig wait on it forever.
const socketClaimSuffix = ".claim"

// lockSocketClaim takes an exclusive lock on a file beside path, the socket's
// claim. The lock goes with the process, so a crashed gateway leaves nothing
// to clean up, and the file itself is never removed: removing it would let a
// claimant lock a new file while another still holds the old one.
func lockSocketClaim(path string) (*os.File, error) {
	lockPath := path + socketClaimSuffix
	f, err := openSocketClaim(lockPath)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w\n"+
			"remove %s if no gateway is using it, or pick another socket path", path, bareErr(err), lockPath)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("socket %s is in use by a running gateway", path)
		}
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w", path, err)
	}
	return f, nil
}

// openSocketClaim opens the claim file at lockPath, creating it 0600 when
// there is none. The mode is set after the create, so the umask does not
// change it.
//
// The file is the owner's alone. Anyone who can open it can flock it, and a
// claim file another user can hold is a socket path they can keep every
// gateway of yours off. One left by another user in a shared directory such
// as /tmp cannot be opened, and the error names it. So one socket path in a
// shared sticky directory, used by gateways of several users, is not
// supported: the first user's claim file keeps the others off it.
//
// An existing file is opened without O_CREAT. Linux's protected_regular
// refuses an O_CREAT open of a file another user owns in a sticky directory,
// even one that only opens it. It is opened read-write because flock on NFS
// is an fcntl lock, and an exclusive one needs a writable descriptor.
// O_NOFOLLOW keeps a planted symlink from aiming the lock elsewhere, and
// O_NONBLOCK keeps a planted FIFO from blocking the open; anything but a
// regular file is refused.
func openSocketClaim(lockPath string) (*os.File, error) {
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	for range 3 {
		fd, err := unix.Open(lockPath, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			fd, err = unix.Open(lockPath, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
			if errors.Is(err, unix.EEXIST) {
				continue // another claimant created it first; open theirs
			}
			if err == nil {
				if err = unix.Fchmod(fd, 0o600); err != nil {
					_ = unix.Close(fd)
				}
			}
		}
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: lockPath, Err: err}
		}
		f := os.NewFile(uintptr(fd), lockPath)
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return nil, &fs.PathError{Op: "open", Path: lockPath, Err: errors.New("not a regular file")}
		}
		return f, nil
	}
	return nil, &fs.PathError{Op: "open", Path: lockPath, Err: unix.EEXIST}
}

func unlockSocketClaim(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// claimOwnerOnlyUnixSocket claims path the way claimUnixSocket does, and
// leaves it readable and writable by its owner alone.
//
// The API socket takes this, and so does the socket of a unix forward; see
// claimForwardSocket. The API publishes host ports, so its mode is the gate on
// who may, and net.Listen leaves whatever the umask leaves -- under
// umask 000, any user on the machine. The control and QEMU sockets are what a
// member connects to, and what may reach those is not this function's to
// narrow.
//
// The socket is bound in a directory of this gateway's own, given its mode
// there, and hard-linked to path. Listening on path and chmodding after would
// leave a window where the socket answers at the name callers use with the
// mode the umask left.
//
// A crash between making that directory and removing it leaves one behind,
// three syscalls wide. Nothing sweeps it: a sweep would have to tell debris
// from the staging directory of a gateway claiming a path right now, and
// removing one of those breaks a claim that was going to succeed.
//
// Two things the staging name has to be, both learned by getting them wrong.
// It is a fresh directory rather than a name beside path, because a name
// derived from path can be a socket another gateway is serving, and claiming
// it would unlink a live one. And it is linked rather than renamed, because
// rename replaces whatever it lands on: a gateway that bound path while this
// one was staging would be silently displaced, where a plain Listen would
// have refused. link fails with EEXIST instead, so that gateway keeps it.
//
// # Errors
//
// Returns an error when another process holds path, when path or the staged
// name is too long for a socket, or when the socket cannot be bound,
// restricted or linked.
func claimOwnerOnlyUnixSocket(path string) (net.Listener, error) {
	return claimOwnerOnly("gateway API", path, "pass a shorter --api path",
		"pass an --api path in a shorter directory", "pass an --api path in a directory this user can write")
}

// claimForwardSocket claims the socket of a unix forward as the API socket is
// claimed. Whoever can open it reaches the guest's port, so it is its owner's
// alone, and a path that something else holds is refused.
//
// The path is the caller's own, so one that no gateway could bind is a forward
// that cannot be read rather than a failure of this gateway: 400 on /forwards,
// where a caller would retry a 500.
//
// # Errors
//
// Returns netgw.ErrForwardInvalid when the path or its staged name is too long
// for a socket, or when its directory does not exist. The other errors are
// those of claimOwnerOnlyUnixSocket.
func claimForwardSocket(path string) (net.Listener, error) {
	const what, shorten, inShorterDir = "forward", "use a shorter socket path", "use a socket path in a shorter directory"
	parent := filepath.Dir(path)
	err := checkUnixSocketPathRemedy(what, path, shorten)
	if err == nil {
		err = checkStagedSocketPath(what, path, parent, inShorterDir)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", netgw.ErrForwardInvalid, err)
	}
	// Without this the claim file fails first, and its error tells the caller
	// to remove a file that is not there.
	if _, err := os.Stat(parent); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: directory %s does not exist", netgw.ErrForwardInvalid, parent)
	}
	return claimOwnerOnly(what, path, shorten, inShorterDir, "use a socket path in a directory this user can write")
}

// claimOwnerOnly is claimOwnerOnlyUnixSocket for the socket what names in an
// error. The last three are what the caller can do about a path that is too
// long, one too long to stage, and a directory this user cannot write.
func claimOwnerOnly(what, path, shorten, inShorterDir, move string) (l net.Listener, err error) {
	// The same claim lock as claimUnixSocket: clearing a stale socket and
	// linking the new one are separate steps too.
	if err := checkClaimableSocketPath(what, path, shorten); err != nil {
		return nil, err
	}
	// Beside path rather than in TMPDIR: link works within one filesystem.
	parent := filepath.Dir(path)
	if err := checkStagedSocketPath(what, path, parent, inShorterDir); err != nil {
		return nil, err
	}
	lock, err := lockSocketClaim(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unlockSocketClaim(lock)
		}
	}()
	if err := clearStaleUnixSocket(what, path, shorten); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, stagingPrefix)
	if err != nil {
		// The directory, not the name inside it that MkdirTemp invented and
		// the caller cannot act on.
		return nil, fmt.Errorf("cannot stage the %s socket in %s: %w\n%s", what, parent, bareErr(err), move)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	staging := filepath.Join(dir, stagedSocketName)
	l, err = net.Listen("unix", staging)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", path, err)
	}
	if err := os.Chmod(staging, 0o600); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to restrict %s: %w", path, err)
	}
	if err := os.Link(staging, path); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to name %s: %w", path, err)
	}
	return newClaimedListener(l.(*net.UnixListener), path, lock), nil
}

// stagingPrefix names the directory an owner-only socket is bound in before it is
// linked to the path a caller gave.
const stagingPrefix = ".hull-api"

// stagedSocketName is the socket's name inside that directory.
const stagedSocketName = "s"

// stagedSocketOverhead is what staging adds to a socket's directory: the
// prefix, the ten digits MkdirTemp appends, the socket's own name and the two
// separators.
const stagedSocketOverhead = len(stagingPrefix) + 10 + len(stagedSocketName) + 2

// checkStagedSocketPath rejects the path of a staged socket whose directory
// leaves no room to stage it.
//
// The refusal names the path the caller gave and the length staging needs.
// Naming the staged path instead reports a directory this gateway invented
// and has already removed, and a byte count for a string the caller never
// typed.
//
// # Errors
//
// Returns an error when the staged path would exceed what the kernel binds.
func checkStagedSocketPath(what, path, parent, remedy string) error {
	staged := len(parent) + stagedSocketOverhead
	if staged <= unixSocketPathMax {
		return nil
	}
	return fmt.Errorf("%s socket path is %d bytes and staging it needs %d, "+
		"over the %d a unix socket takes on this OS: %s\n%s",
		what, len(path), staged, unixSocketPathMax, path, remedy)
}

// bareErr strips the path a syscall wrapper repeats back, leaving the reason.
// The paths in this file are ones the caller did not choose, so repeating
// them buries the part they can act on.
func bareErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// clearStaleUnixSocket reports whether path is free to bind, and removes the
// socket file when the last listener is gone.
//
// # Errors
//
// Returns an error when another process is listening, and when the outcome
// cannot be classified.
func clearStaleUnixSocket(what, path, remedy string) error {
	if err := checkUnixSocketPathRemedy(what, path, remedy); err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()
		return fmt.Errorf("socket %s is in use by a running gateway", path)
	case errors.Is(err, syscall.ECONNREFUSED):
		// Nobody is listening: the file the last gateway left behind is
		// ours to clear. Linux refuses a connection to a path that holds
		// a file other than a socket with ECONNREFUSED too, so only a
		// socket is removed: the path may be a file of the user's.
		staleSocketFound(path)
		info, statErr := os.Lstat(path)
		if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return fmt.Errorf("cannot tell whether %s is a stale socket: %w", path, statErr)
		}
		if statErr == nil && info.Mode().Type() != fs.ModeSocket {
			return notASocketError(what, path)
		}
		rmErr := os.Remove(path)
		if rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove stale socket %s: %w", path, rmErr)
		}
	case errors.Is(err, fs.ErrNotExist):
		// Nothing at the path. net.Listen creates it.
	default:
		return fmt.Errorf("cannot tell whether socket %s is in use: %w\n"+
			"refusing to remove it; if no gateway is running, remove the socket by hand", path, err)
	}
	return nil
}

// checkClaimableSocketPath refuses path before its claim file is made, so a
// path that can never be claimed leaves no <path>.claim behind: one too long
// to bind, or one that holds something other than a socket. An error from
// Lstat is left to the claim, which reports it. clearStaleUnixSocket checks
// the path again under the claim, where removing a stale socket is safe.
//
// # Errors
//
// Returns an error naming the path, for a path too long to bind or one that
// holds something other than a socket.
func checkClaimableSocketPath(what, path, remedy string) error {
	if err := checkUnixSocketPathRemedy(what, path, remedy); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().Type() != fs.ModeSocket {
		return notASocketError(what, path)
	}
	return nil
}

// notASocketError is the refusal of a socket path that holds something else.
func notASocketError(what, path string) error {
	return fmt.Errorf("%s is not a socket, so it is not a gateway's to remove; "+
		"pick another path for the %s socket", path, what)
}

// staleSocketFound runs once clearStaleUnixSocket has found nobody listening
// at path, before it removes the socket. Tests replace it to run a second
// claimant in that gap.
var staleSocketFound = func(string) {}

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

// cutter is what the /cut endpoint needs of a gateway's network. An interface
// for the reason forwarder is one.
type cutter interface {
	Cut() error
	Restore()
	IsCut() bool
}

// cutStatus is the body every /cut answer carries.
type cutStatus struct {
	Cut bool `json:"cut"`
}

// cutHandler serves the gateway's network cut.
//
//	GET    /cut  whether the network is cut
//	PUT    /cut  cut it
//	DELETE /cut  restore it
//
// PUT and DELETE answer with the state after the change. PUT reads no body:
// there is nothing to say about a cut, and refusing one over its body would
// leave the network open. An error from a cut is a 500, with the network cut.
func cutHandler(vn cutter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			if err := vn.Cut(); err != nil {
				http.Error(w, "the network is cut, but not every connection closed: "+
					strings.ReplaceAll(err.Error(), "\n", "; "), http.StatusInternalServerError)
				return
			}
		case http.MethodDelete:
			vn.Restore()
		default:
			http.Error(w, "use GET, PUT or DELETE", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cutStatus{Cut: vn.IsCut()})
	})
}
