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
	"sync/atomic"

	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	log "github.com/sirupsen/logrus"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Cutting the guests off the network.
//
// A cut is a flag of its own, apart from the policy in force, the base policy
// and the swap timer, so no swap, revert or deadline changes it, and a restore
// changes none of those.
//
// Every frame passes one of two points, and both drop it while cut. A frame to
// a member, from the stack or from another guest, is written to its
// memberConn. A frame from a member to the stack goes through cutDevice. A
// frame from one guest to another never reaches the stack, so memberConn is
// what stops it.
//
// A cut also closes what the gateway holds open on the host for a guest: the
// flows the forwarders admitted and the connections they hold, diverts among
// them. The connections of a published port belong to the upstream forwarder
// and stay open, with no frames passing.

// cutDevice is the gateway's side of the switch, which drops the frames for
// the stack while cut.
type cutDevice struct {
	tap.VirtualDevice
	cut *atomic.Bool
}

func (d cutDevice) DeliverNetworkPacket(protocol tcpip.NetworkProtocolNumber, pkt *stack.PacketBuffer) {
	if d.cut.Load() {
		return
	}
	d.VirtualDevice.DeliverNetworkPacket(protocol, pkt)
}

// held is a host-side connection a cut closes.
type held struct {
	close func() error
}

// cutTicket is taken before a connection is opened on the host, and given to
// cutSince once it is.
func (e *egressState) cutTicket() uint64 { return e.cuts.Load() }

// cutSince reports whether the gateway is cut, or has been at any time since
// ticket was taken. A dial that a whole cut and restore passed by is refused
// as one that is still cut.
func (e *egressState) cutSince(ticket uint64) bool {
	return e.cut.Load() || e.cuts.Load() != ticket
}

// hold records a host-side connection for a cut to close. It refuses one
// whose dial a cut passed. release forgets it once it ends on its own.
func (e *egressState) hold(ticket uint64, stop func() error) (release func(), ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cutSince(ticket) {
		return nil, false
	}
	h := &held{close: stop}
	e.held[h] = struct{}{}
	return func() {
		e.mu.Lock()
		delete(e.held, h)
		e.mu.Unlock()
	}, true
}

// setCut sets the flag and closes every open flow and held connection. The
// flag is set first and stays set whatever closing them returns.
func (e *egressState) setCut() error {
	e.mu.Lock()
	e.cut.Store(true)
	e.cuts.Add(1)
	conns, flows := e.held, e.flows
	e.held, e.flows = map[*held]struct{}{}, map[*flow]struct{}{}
	e.mu.Unlock()

	var errs []error
	for h := range conns {
		// One that ended on its own and is not released yet is closed
		// already.
		if err := h.close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	for f := range flows {
		f.close()
	}
	log.Infof("network cut: closed %d flows and %d host connections", len(flows), len(conns))
	return errors.Join(errs...)
}

// restore clears the flag, and nothing else.
func (e *egressState) restore() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cut.Swap(false) {
		log.Info("network restored")
	}
}

// Cut takes the network away from every guest until Restore: no frame passes
// to or from one, and the connections open for them are closed. It does not
// touch the egress policy. A second Cut does nothing more.
//
// An error says a connection could not be closed. The network is cut all the
// same.
func (n *Network) Cut() error { return n.egress.setCut() }

// Restore removes a cut. The egress policy and pins in force are those that
// would be in force had there been none. It does nothing when not cut.
func (n *Network) Restore() { n.egress.restore() }

// IsCut reports whether the network is cut.
func (n *Network) IsCut() bool { return n.egress.cut.Load() }
