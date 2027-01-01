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
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/containers/gvisor-tap-vsock/pkg/services/forwarder"
	"github.com/inetaf/tcpproxy"
	log "github.com/sirupsen/logrus"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The forwarders are where a guest's traffic leaves the virtual network for
// the host's, so they are where the egress policy is enforced. Everything
// else a guest can reach stops short of this point: the gateway's own DNS and
// DHCP are endpoints registered on the stack, and guest-to-guest traffic is
// switched at layer 2 and never reaches the stack at all.

// dialFunc opens the host-side connection. Tests replace it; in the gateway
// it is net.Dial.
type dialFunc func(network, address string) (net.Conn, error)

// errCut refuses a dial on a gateway that is cut.
var errCut = errors.New("the network is cut")

// linkLocalSubnet is the EC2 metadata service. Upstream blocks it because a
// CoreOS guest dials it on boot and the gateway is not that service.
const linkLocalSubnet = "169.254.0.0/16"

func linkLocal() tcpip.Subnet {
	_, parsed, _ := net.ParseCIDR(linkLocalSubnet)
	subnet, _ := tcpip.NewSubnet(tcpip.AddrFromSlice(parsed.IP), tcpip.MaskFromBytes(parsed.Mask))
	return subnet
}

// toNetip converts a stack address for the policy, which speaks netip.
func toNetip(a tcpip.Address) netip.Addr {
	addr, _ := netip.AddrFromSlice(a.AsSlice())
	return addr.Unmap()
}

// rejectLog keeps a rejected destination out of the log for a while after it
// is first reported. A blocked TCP connection is retried by the guest for as
// long as its stack keeps retransmitting the SYN, and a refused name is asked
// again by the guest's resolver, so one line per attempt buries everything
// else.
type rejectLog struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

const rejectLogInterval = 30 * time.Second

func newRejectLog() *rejectLog { return &rejectLog{seen: map[string]time.Time{}} }

func (l *rejectLog) report(protocol string, guest netip.Addr, dst netip.Addr, port uint16) {
	if !l.first(fmt.Sprintf("%s|%s|%s|%d", protocol, guest, dst, port), time.Now()) {
		return
	}
	log.Warnf("egress: rejected %s from %s to %s", protocol, guest, net.JoinHostPort(dst.String(), strconv.Itoa(int(port))))
}

// metadataService is the address a cloud serves a machine's credentials at.
var metadataService = netip.AddrFrom4([4]byte{169, 254, 169, 254})

// reportLinkLocal is report for a link-local destination. The whole range has
// one limit, so a guest that scans it writes one line and not one for each
// address. The metadata service has its own, so that no other probe hides one
// of it.
func (l *rejectLog) reportLinkLocal(protocol string, guest netip.Addr, dst netip.Addr, port uint16) {
	if !l.first(fmt.Sprintf("link-local|%s|%s|%t", protocol, guest, dst == metadataService), time.Now()) {
		return
	}
	log.Warnf("egress: rejected %s from %s to %s", protocol, guest, net.JoinHostPort(dst.String(), strconv.Itoa(int(port))))
}

// reportCut is report for a flow a cut refused, not the policy.
func (l *rejectLog) reportCut(protocol string, guest netip.Addr, dst netip.Addr, port uint16) {
	if !l.first(fmt.Sprintf("cut|%s|%s|%s|%d", protocol, guest, dst, port), time.Now()) {
		return
	}
	log.Warnf("refused %s from %s to %s: the network is cut, or was while the flow was opening", protocol, guest, net.JoinHostPort(dst.String(), strconv.Itoa(int(port))))
}

// first reports whether key is due a line at now, and if it is, starts its
// interval. A nil log holds nothing back, so a DNS handler built without one
// logs every refusal.
func (l *rejectLog) first(key string, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	last, ok := l.seen[key]
	if ok && now.Sub(last) < rejectLogInterval {
		return false
	}
	l.seen[key] = now
	for k, t := range l.seen {
		if now.Sub(t) > rejectLogInterval {
			delete(l.seen, k)
		}
	}
	return true
}

// tcpForwarder handles every TCP segment that matches no endpoint on the
// stack, which is every connection a guest opens to the outside world.
//
// A diverted destination is matched before the link-local reset and the
// policy, and is never dialed.
//
// The gateway's own address is never dialed either. It names this gateway,
// not a host: dialing it sent the guest's connection to whatever answers that
// address on the host's network. Its DNS port is an endpoint on the stack, a
// diverted port goes to its socket, and every other port is reset. brig
// answers brig.internal with this address and diverts its port 443, so
// nothing else answers on it.
//
// An admitted connection is recorded with the egress state, so a swap of the
// policy closes it if the policy swapped in does not allow it. A cut closes
// it too, from the moment it is dialed.
func tcpForwarder(s *stack.Stack, egress *egressState, divs *diverts, gateway tcpip.Address, dial dialFunc, rejects *rejectLog) *tcp.Forwarder {
	linkLocal := linkLocal()
	return tcp.NewForwarder(s, 0, 10, func(r *tcp.ForwarderRequest) {
		dst, port := r.ID().LocalAddress, r.ID().LocalPort
		guest := r.ID().RemoteAddress

		ticket := egress.cutTicket()
		if egress.cutSince(ticket) {
			r.Complete(true)
			return
		}

		// A divert is matched before the link-local reset: it names one
		// address and port and is never dialed, so it cannot reach the
		// metadata service the reset keeps the guest from.
		if rule := divs.match(toNetip(dst), port); rule != nil {
			rule.serve(r, egress, ticket)
			return
		}
		if linkLocal.Contains(dst) {
			rejects.reportLinkLocal("tcp", toNetip(guest), toNetip(dst), port)
			r.Complete(true)
			return
		}
		if dst == gateway {
			r.Complete(true)
			return
		}
		if !egress.inForce().AllowsConnection(toNetip(guest), toNetip(dst)) {
			rejects.report("tcp", toNetip(guest), toNetip(dst), port)
			r.Complete(true)
			return
		}

		outbound, err := dial("tcp", net.JoinHostPort(dst.String(), strconv.Itoa(int(port))))
		if err != nil {
			log.Tracef("dial() = %v", err)
			r.Complete(true)
			return
		}
		// Held from here, not from admit: the handshake with the guest
		// below can wait a long time, and a cut must not wait with it.
		unhold, ok := egress.hold(ticket, outbound.Close)
		if !ok {
			_ = outbound.Close()
			r.Complete(true)
			return
		}
		defer unhold()

		var wq waiter.Queue
		ep, tcpErr := r.CreateEndpoint(&wq)
		r.Complete(false)
		if tcpErr != nil {
			_ = outbound.Close()
			if _, ok := tcpErr.(*tcpip.ErrConnectionRefused); ok {
				log.Debugf("r.CreateEndpoint() = %v", tcpErr)
			} else {
				log.Errorf("r.CreateEndpoint() = %v", tcpErr)
			}
			return
		}

		inbound := gonet.NewTCPConn(&wq, ep)
		// The policy may have been swapped since the check above. Admitting
		// checks again under the swap's lock.
		release, ok := egress.admit(toNetip(guest), toNetip(dst), func() {
			_ = inbound.Close()
			_ = outbound.Close()
		})
		if !ok {
			if egress.cutSince(ticket) {
				rejects.reportCut("tcp", toNetip(guest), toNetip(dst), port)
			} else {
				rejects.report("tcp", toNetip(guest), toNetip(dst), port)
			}
			_ = inbound.Close()
			_ = outbound.Close()
			return
		}
		defer release()

		remote := tcpproxy.DialProxy{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) { return outbound, nil },
		}
		remote.HandleConn(inbound)
	})
}

// udpForwarder does for datagrams what tcpForwarder does for connections. The
// policy is applied per forwarder request, which is once per flow rather than
// once per datagram.
//
// UDP to a diverted destination is dropped. A client that tries QUIC then
// falls back to TCP, which is diverted.
//
// UDP to the gateway's own address is dropped, for the reason tcpForwarder
// resets TCP to it. Its DNS port is an endpoint on the stack, which this
// never sees.
func udpForwarder(s *stack.Stack, egress *egressState, divs *diverts, gateway tcpip.Address, dial dialFunc, rejects *rejectLog) *udp.Forwarder {
	linkLocal := linkLocal()
	return udp.NewForwarder(s, func(r *udp.ForwarderRequest) {
		dst, port := r.ID().LocalAddress, r.ID().LocalPort
		guest := r.ID().RemoteAddress

		ticket := egress.cutTicket()
		if egress.cutSince(ticket) {
			return
		}
		if dst == header.IPv4Broadcast {
			return
		}
		if divs.match(toNetip(dst), port) != nil || dst == gateway {
			return
		}
		if linkLocal.Contains(dst) {
			rejects.reportLinkLocal("udp", toNetip(guest), toNetip(dst), port)
			return
		}
		if !egress.inForce().AllowsConnection(toNetip(guest), toNetip(dst)) {
			rejects.report("udp", toNetip(guest), toNetip(dst), port)
			return
		}

		var wq waiter.Queue
		ep, udpErr := r.CreateEndpoint(&wq)
		if udpErr != nil {
			if _, ok := udpErr.(*tcpip.ErrConnectionRefused); ok {
				log.Debugf("r.CreateEndpoint() = %v", udpErr)
			} else {
				log.Errorf("r.CreateEndpoint() = %v", udpErr)
			}
			return
		}

		p, _ := forwarder.NewUDPProxy(&autoStoppingListener{underlying: gonet.NewUDPConn(&wq, ep)}, func() (net.Conn, error) {
			// The proxy dials on its first datagram, which can be after a
			// cut closed the flow.
			if egress.cutSince(ticket) {
				return nil, errCut
			}
			return dial("udp", net.JoinHostPort(dst.String(), strconv.Itoa(int(port))))
		})
		release, ok := egress.admitSince(ticket, toNetip(guest), toNetip(dst), func() { _ = p.Close() })
		if !ok {
			if egress.cutSince(ticket) {
				rejects.reportCut("udp", toNetip(guest), toNetip(dst), port)
			} else {
				rejects.report("udp", toNetip(guest), toNetip(dst), port)
			}
			_ = p.Close()
			ep.Close()
			return
		}
		go func() {
			defer release()
			p.Run()
			// Datagrams sent to this flow are dropped from here until a new
			// forwarder request arrives.
			ep.Close()
		}()
	})
}

// autoStoppingListener bounds an idle UDP flow: every read and write pushes
// the deadline out, so a flow nobody uses stops on its own. Upstream has the
// same type, unexported.
type autoStoppingListener struct {
	underlying *gonet.UDPConn
}

func (l *autoStoppingListener) ReadFrom(b []byte) (int, net.Addr, error) {
	_ = l.underlying.SetReadDeadline(time.Now().Add(forwarder.UDPConnTrackTimeout))
	return l.underlying.ReadFrom(b)
}

func (l *autoStoppingListener) WriteTo(b []byte, addr net.Addr) (int, error) {
	_ = l.underlying.SetReadDeadline(time.Now().Add(forwarder.UDPConnTrackTimeout))
	return l.underlying.WriteTo(b, addr)
}

func (l *autoStoppingListener) SetReadDeadline(t time.Time) error {
	return l.underlying.SetReadDeadline(t)
}

func (l *autoStoppingListener) Close() error { return l.underlying.Close() }
