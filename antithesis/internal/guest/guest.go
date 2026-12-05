// Package guest simulates a VM guest on hull's network gateway: a gVisor
// network stack whose link is the gateway's QEMU stream socket, which carries
// Ethernet frames each prefixed by its length as a 4-byte big-endian integer.
package guest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const nic = 1

// Guest is one simulated guest, attached to a gateway until Close or until
// the gateway drops its connection.
type Guest struct {
	IP      netip.Addr
	Gateway netip.Addr
	stack   *stack.Stack
	ep      *channel.Endpoint
	conn    net.Conn
	cancel  context.CancelFunc
	done    chan struct{}
	once    sync.Once
	err     error
}

// Attach connects to the gateway's QEMU socket at sock and brings up a guest
// with a static address in a /24.
func Attach(sock string, ip, gw netip.Addr, mac net.HardwareAddr) (*Guest, error) {
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	ch := channel.New(1024, 1500, tcpip.LinkAddress(mac))
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	if tcpErr := s.CreateNIC(nic, ethernet.New(ch)); tcpErr != nil {
		conn.Close()
		return nil, fmt.Errorf("create NIC: %s", tcpErr)
	}
	addr := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(ip.As4()), PrefixLen: 24},
	}
	if tcpErr := s.AddProtocolAddress(nic, addr, stack.AddressProperties{}); tcpErr != nil {
		conn.Close()
		return nil, fmt.Errorf("add address: %s", tcpErr)
	}
	subnet := addr.AddressWithPrefix.Subnet()
	s.SetRouteTable([]tcpip.Route{
		{Destination: subnet, NIC: nic},
		{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(gw.As4()), NIC: nic},
	})
	ctx, cancel := context.WithCancel(context.Background())
	g := &Guest{IP: ip, Gateway: gw, stack: s, ep: ch, conn: conn, cancel: cancel, done: make(chan struct{})}
	go g.outbound(ctx)
	go g.inbound()
	return g, nil
}

func (g *Guest) fail(err error) {
	g.once.Do(func() {
		g.err = err
		g.cancel()
		g.conn.Close()
		close(g.done)
	})
}

// Done is closed when the guest's link to the gateway is gone.
func (g *Guest) Done() <-chan struct{} { return g.done }

// Err says why the link ended.
func (g *Guest) Err() error {
	select {
	case <-g.done:
		return g.err
	default:
		return nil
	}
}

// Close detaches the guest and tears its stack down.
func (g *Guest) Close() {
	g.fail(errors.New("closed"))
	g.stack.Close()
}

func (g *Guest) outbound(ctx context.Context) {
	var hdr [4]byte
	for {
		pkt := g.ep.ReadContext(ctx)
		if pkt == nil {
			return
		}
		v := pkt.ToView()
		pkt.DecRef()
		frame := v.AsSlice()
		binary.BigEndian.PutUint32(hdr[:], uint32(len(frame)))
		_ = g.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := g.conn.Write(append(hdr[:], frame...))
		v.Release()
		if err != nil {
			g.fail(fmt.Errorf("write frame: %w", err))
			return
		}
	}
}

func (g *Guest) inbound() {
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(g.conn, hdr[:]); err != nil {
			g.fail(fmt.Errorf("read frame header: %w", err))
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n > 65536 {
			g.fail(fmt.Errorf("frame of %d bytes", n))
			return
		}
		frame := make([]byte, n)
		if _, err := io.ReadFull(g.conn, frame); err != nil {
			g.fail(fmt.Errorf("read frame: %w", err))
			return
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
		g.ep.InjectInbound(0, pkt)
		pkt.DecRef()
	}
}

func fullAddr(ap netip.AddrPort) tcpip.FullAddress {
	return tcpip.FullAddress{NIC: nic, Addr: tcpip.AddrFrom4(ap.Addr().As4()), Port: ap.Port()}
}

// DialTCP opens a TCP connection from the guest.
func (g *Guest) DialTCP(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, g.stack, fullAddr(to), ipv4.ProtocolNumber)
}

// DialUDP opens a UDP socket from the guest to one destination.
func (g *Guest) DialUDP(to netip.AddrPort) (net.Conn, error) {
	ra := fullAddr(to)
	return gonet.DialUDP(g.stack, nil, &ra, ipv4.ProtocolNumber)
}

// ListenTCP listens on the guest's address.
func (g *Guest) ListenTCP(port uint16) (net.Listener, error) {
	return gonet.ListenTCP(g.stack, tcpip.FullAddress{NIC: nic, Addr: tcpip.AddrFrom4(g.IP.As4()), Port: port}, ipv4.ProtocolNumber)
}
