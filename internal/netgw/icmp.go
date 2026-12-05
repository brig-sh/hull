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
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// answerEcho answers a guest's ping itself, whatever address it was sent to,
// and never forwards it: under deny-default, a ping to a blocked address must
// not leave the host, and a reply from the gateway tells the guest nothing
// about the outside world.
//
// gVisor answers an echo request to an address the stack owns. A request to
// any other address arrives on a temporary address that promiscuous mode
// makes, and gVisor leaves that one to the ICMP transport's default handler,
// which is this.
func answerEcho(s *stack.Stack) func(stack.TransportEndpointID, *stack.PacketBuffer) bool {
	return func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		if !pkt.NetworkPacketInfo.LocalAddressTemporary {
			return true // gVisor replies itself
		}
		hdr := pkt.TransportHeader().Slice()
		if len(hdr) < header.ICMPv4MinimumSize {
			return true
		}
		req := header.ICMPv4(hdr)
		if req.Type() != header.ICMPv4Echo {
			return true
		}
		// gVisor hands an echo request on whatever its checksum; a corrupt
		// one gets no reply, as before.
		if checksum.Checksum(hdr, pkt.Data().Checksum()) != 0xffff {
			return true
		}
		data := pkt.Data().ToBuffer()
		payload := data.Flatten()
		data.Release()

		reply := header.ICMPv4(make([]byte, header.ICMPv4MinimumSize+len(payload)))
		reply.SetType(header.ICMPv4EchoReply)
		reply.SetCode(header.ICMPv4UnusedCode)
		reply.SetIdent(req.Ident())
		reply.SetSequence(req.Sequence())
		copy(reply.Payload(), payload)
		reply.SetChecksum(^checksum.Checksum(reply, 0))

		// The reply comes from the address the guest pinged, or from the
		// gateway for a broadcast or multicast ping, as gVisor does: a reply
		// from a broadcast address is one the guest would discard.
		local := id.LocalAddress
		if pkt.NetworkPacketInfo.LocalAddressBroadcast || header.IsV4MulticastAddress(local) {
			local = tcpip.Address{}
		}
		route, err := s.FindRoute(pkt.NICID, local, id.RemoteAddress, header.IPv4ProtocolNumber, false)
		if err != nil {
			return true
		}
		defer route.Release()
		out := stack.NewPacketBuffer(stack.PacketBufferOptions{
			ReserveHeaderBytes: int(route.MaxHeaderLength()),
			Payload:            buffer.MakeWithData(reply),
		})
		defer out.DecRef()
		out.TransportProtocolNumber = header.ICMPv4ProtocolNumber
		_ = route.WritePacket(stack.NetworkHeaderParams{Protocol: header.ICMPv4ProtocolNumber, TTL: route.DefaultTTL(), TOS: 0}, out)
		return true
	}
}
