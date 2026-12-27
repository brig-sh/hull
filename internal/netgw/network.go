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

// Package netgw builds the user-mode network the gateway serves: one gvisor
// netstack, one L2 switch, and the services a guest needs (DHCP, DNS, NAT
// egress, host port forwarding).
//
// It composes the same building blocks as gvisor-tap-vsock's
// virtualnetwork.New rather than calling it. Egress filtering has to sit
// between the guest's SYN and the host's net.Dial, and between a guest's DNS
// query and the answer; upstream exposes no hook at either point and keeps
// the stack unexported, so hull owns the composition instead of forking the
// library.
package netgw

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/containers/gvisor-tap-vsock/pkg/services/dhcp"
	"github.com/containers/gvisor-tap-vsock/pkg/services/forwarder"
	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/miekg/dns"
	log "github.com/sirupsen/logrus"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// nicID is the single NIC every guest and every service shares.
const nicID = 1

// Config is what the gateway hands the netstack. It carries only the fields
// hull sets: an upstream Configuration has more, and a field accepted but
// ignored is worse than one that does not exist.
type Config struct {
	// Debug prints every packet on stderr.
	Debug bool
	// MTU of the virtual link.
	MTU int
	// Subnet the guests live on, in CIDR form.
	Subnet string
	// GatewayIP is the gateway's address on Subnet.
	GatewayIP string
	// GatewayMacAddress is the gateway's MAC on the virtual switch.
	GatewayMacAddress string
	// Forwards are the host listeners the gateway starts with. More can be
	// installed on a running gateway; see forward.go.
	Forwards []Forward
	// ListenUnix binds the socket of a unix forward at path. It must refuse a
	// path that something holds, and give the socket its owner's mode before it
	// answers at path. Nil refuses every unix forward.
	ListenUnix func(path string) (net.Listener, error)
	// DNSZones are records the gateway's own resolver answers from.
	DNSZones []gvntypes.Zone
	// Egress is the policy every connection out of the virtual network is
	// checked against. A nil policy forwards everything. It is the base: a
	// policy swapped in with SwapEgress goes back to it. See egressswap.go.
	Egress *Policy
	// EgressRefresh is how often the literal host rules are re-resolved so
	// the policy follows a name whose addresses rotate. Zero turns it off.
	EgressRefresh time.Duration
	// Diverts are the destinations whose guest connections go to a Unix
	// socket instead of being dialed. See divert.go.
	Diverts []Divert
	// Cut starts the network cut, as Network.Cut leaves it.
	Cut bool

	// dial opens the host-side connection. Tests replace it; nil means
	// net.Dial.
	dial dialFunc
	// resolve is the host-side resolver the gateway forwards to. Tests
	// replace it; nil means the host's own.
	resolve resolver
	// clock keeps the deadline of a swapped egress policy. Tests replace
	// it; nil means the system's.
	clock clock
}

// Network is a running user-mode network. Members join it by handing over a
// socket that carries their Ethernet frames.
type Network struct {
	stack         *stack.Stack
	networkSwitch *tap.Switch
	ipPool        *tap.IPPool
	forwards      *forwards
	egress        *egressState
	resolver      resolver
	egressRefresh time.Duration
	diverts       *diverts
	members       memberSet
	// maxMemberFrame is the longest write a member takes, 0 for no limit.
	maxMemberFrame int
	// closed is set before the stack stops, so that the servers on it end
	// without reporting an error.
	closed *atomic.Bool
}

func New(cfg Config) (*Network, error) {
	_, subnet, err := net.ParseCIDR(cfg.Subnet)
	if err != nil {
		return nil, fmt.Errorf("cannot parse subnet cidr: %w", err)
	}
	if cfg.MTU < 0 || cfg.MTU > math.MaxInt32 {
		return nil, errors.New("mtu is out of range")
	}

	ipPool := tap.NewIPPool(subnet)
	ipPool.Reserve(net.ParseIP(cfg.GatewayIP), cfg.GatewayMacAddress)

	endpoint, err := tap.NewLinkEndpoint(cfg.Debug, uint32(cfg.MTU), cfg.GatewayMacAddress, cfg.GatewayIP, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot create tap endpoint: %w", err)
	}
	networkSwitch := tap.NewSwitch(cfg.Debug)
	endpoint.Connect(networkSwitch)
	egress := newEgressState(cfg.Egress, cfg.clock, upstreamResolver(cfg), cfg.EgressRefresh)
	egress.cut.Store(cfg.Cut)
	networkSwitch.Connect(cutDevice{VirtualDevice: endpoint, cut: &egress.cut})

	s, err := createStack(cfg, endpoint)
	if err != nil {
		return nil, fmt.Errorf("cannot create network stack: %w", err)
	}
	divs := newDiverts(cfg.Diverts)
	closed := new(atomic.Bool)
	fwd, err := addServices(cfg, s, ipPool, divs, egress, closed)
	if err != nil {
		closed.Store(true)
		s.Close()
		return nil, fmt.Errorf("cannot add network services: %w", err)
	}

	return &Network{
		stack:          s,
		networkSwitch:  networkSwitch,
		ipPool:         ipPool,
		forwards:       fwd,
		egress:         egress,
		resolver:       upstreamResolver(cfg),
		egressRefresh:  cfg.EgressRefresh,
		diverts:        divs,
		maxMemberFrame: maxMemberFrame(cfg.MTU),
		closed:         closed,
	}, nil
}

// Close stops the network's stack: it aborts the guests' connections and ends
// the goroutines that process TCP, which otherwise run until the process
// exits. Idle, they cost nothing in a release build. Built with -race for
// arm64 they never sleep and keep every CPU busy, because the pinned gVisor's
// race-only compare-and-swap always fails there. gVisor 1b2946c4fa59 fixes it.
//
// It does not wait for those goroutines, and it does not close the host
// listeners of the forwards. The network cannot be used afterwards.
func (n *Network) Close() {
	n.closed.Store(true)
	n.stack.Close()
}

// Leases returns the DHCP leases the gateway has handed out, keyed by address
// with the MAC that holds each one. The gateway's own reservation is in there.
//
// A guest given a static address never asks, so an address here for a guest
// the runtime configured statically means the guest ignored what it was told.
func (n *Network) Leases() map[string]string {
	return n.ipPool.Leases()
}

// Start runs the network's background work until ctx is done. It is separate
// from New so the caller owns the lifetime, and starts nothing when no literal
// host rule or named divert needs to be kept current.
//
// The named diverts are resolved before Start returns. A guest that joins
// later and connects to a cached address is diverted without asking the
// gateway's resolver first.
func (n *Network) Start(ctx context.Context) {
	resolveCtx, cancel := context.WithTimeout(ctx, divertResolveTimeout)
	n.diverts.resolve(resolveCtx, n.resolver)
	cancel()
	go n.diverts.watch(ctx, n.resolver, n.egressRefresh)
	n.egress.start(ctx)
}

// SwapEgress puts the policy def, allow and deny describe in force until
// until, then goes back to the policy the network was created with. The rules
// are spelled as --egress-allow and --egress-deny are. A second swap before
// the deadline replaces the first, deadline and all. Every flow open at the
// swap is judged again under the new policy, and closed if it does not allow
// it.
//
// It returns ErrEgressUnfiltered when the network has no policy to go back
// to, and an error wrapping ErrEgressInvalid when the policy or the deadline
// is refused.
func (n *Network) SwapEgress(def string, allow, deny []string, until time.Time) error {
	return n.egress.swap(def, allow, deny, until)
}

// RevertEgress puts the policy the network was created with back in force
// now, closing the flows it does not allow. It does nothing when no swap is
// in force.
func (n *Network) RevertEgress() {
	n.egress.revert("asked to")
}

// Diverts returns every divert with its counters.
func (n *Network) Diverts() []DivertStatus {
	return n.diverts.status()
}

// AcceptVfkit serves a member that speaks the vfkit protocol: one Ethernet
// frame per datagram.
func (n *Network) AcceptVfkit(ctx context.Context, conn net.Conn) error {
	return n.accept(ctx, conn, gvntypes.VfkitProtocol)
}

// AcceptQemu serves a member that speaks the QEMU stream protocol:
// length-prefixed Ethernet frames.
func (n *Network) AcceptQemu(ctx context.Context, conn net.Conn) error {
	return n.accept(ctx, conn, gvntypes.QemuProtocol)
}

// accept serves a member until it disconnects, then forgets the addresses
// that resolved to it. Members lists it for as long as it is served.
func (n *Network) accept(ctx context.Context, conn net.Conn, protocol gvntypes.Protocol) error {
	defer n.forgetDeparted()
	id := n.members.add(string(protocol))
	defer n.members.remove(id)
	// See memberConn for why the switch never writes to the member itself.
	return n.networkSwitch.Accept(ctx, newMemberConn(conn, n.maxMemberFrame, &n.egress.cut), protocol)
}

// maxMemberFrame is the longest write a member takes on a network of the
// given MTU. An MTU of 0 sets no limit.
func maxMemberFrame(mtu int) int {
	if mtu <= 0 {
		return 0
	}
	return mtu + memberFrameOverhead
}

// forgetDeparted drops the ARP entries that point at a MAC no member holds.
//
// The switch forgets a member's MACs when it disconnects, but the netstack's
// ARP cache keeps the address it resolved to them. A guest that restarts
// keeps its address but not its MAC, which each run picks anew. The
// netstack then sends the guest's frames to the old MAC, and the switch
// drops them without an error. The entry recovers only when the guest sends
// an ARP request, or when it ages out under gvisor's default timers: 15 to
// 45 seconds, then about 8 seconds of probes to the old MAC, which the switch
// drops as well. A quiet guest behind a published port sends nothing, so a
// connection to it can time out for most of a minute.
//
// The switch learns a member's MACs from its frames and does not say which
// ones a departed member held, so the entries are found by the MACs the
// switch still has instead. The neighbours are read before the switch's
// table: the switch records a frame's source MAC before the netstack sees the
// frame, so an entry that already points at a joining member is kept. An
// entry still resolving has no MAC and is left alone.
//
// RemoveNeighbor removes by address, and gvisor has no compare-and-remove. A
// guest that rejoins on the address while this runs can have its entry, just
// pointed at its new MAC, removed with the old one. That costs only another
// ARP exchange: the netstack resolves the address again on its next packet.
func (n *Network) forgetDeparted() {
	entries, tcpErr := n.stack.Neighbors(nicID, ipv4.ProtocolNumber)
	if tcpErr != nil {
		log.Errorf("cannot list the gateway's ARP entries: %s", tcpErr)
		return
	}
	held := n.networkSwitch.CAM()
	for _, e := range entries {
		if e.LinkAddr == "" {
			continue
		}
		_, ok := held[e.LinkAddr.String()]
		if ok {
			continue
		}
		// Another member's departure may have removed the entry already,
		// and a missing entry is the outcome wanted here.
		_ = n.stack.RemoveNeighbor(nicID, ipv4.ProtocolNumber, e.Addr)
	}
}

// DialContextTCP opens a TCP connection from inside the virtual network. The
// gateway is the only process that can reach a guest's listening port, so
// this is how healthchecks are run.
func (n *Network) DialContextTCP(ctx context.Context, addr string) (net.Conn, error) {
	return dialFromStack(ctx, n.stack, addr)
}

func dialFromStack(ctx context.Context, s *stack.Stack, addr string) (net.Conn, error) {
	host, portString, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portString, 10, 16)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil {
		return nil, errors.New("invalid address, must be an IPv4 address")
	}
	return gonet.DialContextTCP(ctx, s, tcpip.FullAddress{
		NIC:  nicID,
		Addr: tcpip.AddrFrom4Slice(ip.To4()),
		Port: uint16(port),
	}, ipv4.ProtocolNumber)
}

// createStack registers IPv4 and ARP only. IPv6 is deliberately absent: with
// no IPv6 network protocol the stack discards every IPv6 frame a guest sends,
// which is the behaviour we want until IPv6 forwarding is wired up.
func createStack(cfg Config, endpoint stack.LinkEndpoint) (*stack.Stack, error) {
	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocol,
			arp.NewProtocol,
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
			icmp.NewProtocol4,
		},
	})

	if err := s.CreateNIC(nicID, endpoint); err != nil {
		return nil, errors.New(err.String())
	}
	if err := s.AddProtocolAddress(nicID, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFrom4Slice(net.ParseIP(cfg.GatewayIP).To4()).WithPrefix(),
	}, stack.AddressProperties{}); err != nil {
		return nil, errors.New(err.String())
	}

	// The stack answers for addresses it does not own: that is how a guest's
	// packet for the outside world reaches the forwarder at all.
	s.SetSpoofing(nicID, true)
	s.SetPromiscuousMode(nicID, true)

	_, parsedSubnet, err := net.ParseCIDR(cfg.Subnet)
	if err != nil {
		return nil, fmt.Errorf("cannot parse cidr: %w", err)
	}
	subnet, err := tcpip.NewSubnet(tcpip.AddrFromSlice(parsedSubnet.IP), tcpip.MaskFromBytes(parsedSubnet.Mask))
	if err != nil {
		return nil, fmt.Errorf("cannot parse subnet: %w", err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: subnet, NIC: nicID}})

	return s, nil
}

func addServices(cfg Config, s *stack.Stack, ipPool *tap.IPPool, divs *diverts, egress *egressState, closed *atomic.Bool) (*forwards, error) {
	dial := cfg.dial
	if dial == nil {
		dial = net.Dial
	}
	rejects := newRejectLog()
	gateway := tcpip.AddrFrom4Slice(net.ParseIP(cfg.GatewayIP).To4())
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpForwarder(s, egress, divs, gateway, dial, rejects).HandlePacket)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpForwarder(s, egress, divs, gateway, dial, rejects).HandlePacket)

	if err := dnsServer(cfg, s, divs, egress, rejects, closed); err != nil {
		return nil, err
	}
	if err := dhcpServer(cfg, s, ipPool, closed); err != nil {
		return nil, err
	}
	return forwardHostVM(cfg, s)
}

func dnsServer(cfg Config, s *stack.Stack, divs *diverts, egress *egressState, rejects *rejectLog, closed *atomic.Bool) error {
	gatewayAddr := tcpip.AddrFrom4Slice(net.ParseIP(cfg.GatewayIP).To4())
	udpConn, err := gonet.DialUDP(s, &tcpip.FullAddress{NIC: nicID, Addr: gatewayAddr, Port: 53}, nil, ipv4.ProtocolNumber)
	if err != nil {
		return err
	}
	tcpLn, err := gonet.ListenTCP(s, tcpip.FullAddress{NIC: nicID, Addr: gatewayAddr, Port: 53}, ipv4.ProtocolNumber)
	if err != nil {
		return err
	}

	handler := &dnsHandler{zones: cfg.DNSZones, upstream: upstreamResolver(cfg), policy: egress, diverts: divs, rejects: rejects}
	serve := func(srv *dns.Server, maxSize int) {
		mux := dns.NewServeMux()
		mux.HandleFunc(".", func(w dns.ResponseWriter, r *dns.Msg) { handler.handle(w, r, maxSize) })
		srv.Handler = mux
		go func() {
			if err := srv.ActivateAndServe(); err != nil && !closed.Load() {
				log.Errorf("dns: %v", err)
			}
		}()
	}
	serve(&dns.Server{PacketConn: udpConn}, dns.MinMsgSize)
	serve(&dns.Server{Listener: tcpLn}, dns.MaxMsgSize)
	return nil
}

// upstreamResolver is the host-side resolver, or the one a test supplied.
func upstreamResolver(cfg Config) resolver {
	if cfg.resolve != nil {
		return cfg.resolve
	}
	return &net.Resolver{PreferGo: false}
}

func dhcpServer(cfg Config, s *stack.Stack, ipPool *tap.IPPool, closed *atomic.Bool) error {
	// dhcp.New reads the subnet, the gateway address and the MTU off an
	// upstream Configuration, so build one for it rather than widen Config.
	server, err := dhcp.New(&gvntypes.Configuration{
		Subnet:    cfg.Subnet,
		GatewayIP: cfg.GatewayIP,
		MTU:       cfg.MTU,
	}, s, ipPool)
	if err != nil {
		return err
	}
	go func() {
		err := server.Serve()
		if !closed.Load() {
			log.Error(err)
		}
	}()
	return nil
}

// forwardHostVM installs the forwards the gateway was started with, and hands
// back the set so more can be installed while it runs.
func forwardHostVM(cfg Config, s *stack.Stack) (*forwards, error) {
	dial := func(ctx context.Context, addr string) (net.Conn, error) { return dialFromStack(ctx, s, addr) }
	set := newForwards(forwarder.NewPortsForwarder(s), dial, cfg.ListenUnix)
	for _, f := range cfg.Forwards {
		if _, err := set.expose(f); err != nil {
			set.closeAllUnix()
			return nil, err
		}
	}
	return set, nil
}
