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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// A process instance on macOS or Windows has no interface the switch could
// serve. It reaches the outside world through an HTTP proxy the gateway runs
// for it instead, and the proxy applies the egress policy to each request.
//
// The proxy checks a target as the forwarders check a guest's connection:
// under the policy in force, by the zones and then the host's resolver, with
// the answer pinned for the member. A tunnel it opens is an admitted flow, so
// a swap closes the tunnels the policy it installs refuses.
//
// The proxy dials from the host, so a target on the host itself is in reach.
// The gateway's own address, any address on its subnet, and a link-local
// address are refused whatever the policy says, as the forwarders refuse
// them. A loopback, unspecified or multicast address, or any address of the
// host's own interfaces, is refused unless the policy names it: an allow CIDR
// narrower than /0 that contains it, or a zone record for a name an allow
// host rule without a wildcard names. A resolver's answer never names it.
// Otherwise a guest allowed one name could point that name's records at the
// host, and a default-allow policy would open every service the host binds to
// a wildcard address.
//
// A name is looked up in the gateway's zones first, whatever the policy says,
// as the gateway's DNS server answers it; the policy then judges the address.
// A name no zone holds is checked against the policy before the host's
// resolver is asked.
//
// The client is told only that the policy refused a target or that the
// target could not be reached. Why is logged on the host: a resolver's or a
// dial's error, or a divert socket's path, is none of the sandbox's business.
//
// The gateway's --divert rules apply as the forwarders apply them: a name a
// divert covers resolves even when the policy refuses it, its addresses are
// learned by the divert, and a target that matches a divert goes to the
// divert's socket before any other check, with no egress check of its own.

// proxyTransport is the Transport of a member that AcceptProxy serves.
const proxyTransport = "proxy"

// proxyReadHeaderTimeout bounds how long a client takes to send a request's
// headers.
const proxyReadHeaderTimeout = 10 * time.Second

// proxyGuestPrefix holds the address each proxy member is known by to the
// egress policy, its pins and the reject log. 68:75:6c:6c spells "hull".
var proxyGuestPrefix = netip.MustParsePrefix("fd68:756c:6c::/48")

var (
	// errProxyDenied is a target the egress policy refuses. The client
	// gets 403.
	errProxyDenied = errors.New("the egress policy refuses")
	// errProxyUpstream is a target that does not resolve or does not
	// answer. The client gets 502.
	errProxyUpstream = errors.New("cannot reach")
)

// The bodies of the proxy's error answers. They are fixed: the details of an
// error stay in the host's log.
const (
	proxyDeniedBody   = "hull proxy: the egress policy refuses this target"
	proxyUpstreamBody = "hull proxy: cannot reach this target"
	proxyBadBody      = "hull proxy: expected CONNECT host:port or an absolute http:// URI"
)

// proxyGuest is the address of the proxy member with ID id.
func proxyGuest(id uint64) netip.Addr {
	b := proxyGuestPrefix.Addr().As16()
	binary.BigEndian.PutUint64(b[8:], id)
	return netip.AddrFrom16(b)
}

// AcceptProxy serves ln as an HTTP proxy for the process instance name until
// ctx is done or ln fails. Each CONNECT and absolute-URI request is checked
// against the egress policy in force when it arrives. While it serves, the
// member is listed with Transport "proxy", its Name and ln's address.
//
// AcceptProxy owns ln. It closes ln and every tunnel it opened before it
// returns. It returns nil when ctx is done.
func (n *Network) AcceptProxy(ctx context.Context, ln net.Listener, name string) error {
	defer func() { _ = ln.Close() }()
	addr := ln.Addr().String()
	id := n.members.addMember(Member{Transport: proxyTransport, Name: name, Addr: addr})
	defer n.members.remove(id)

	self, _ := netip.ParseAddrPort(addr)
	p := &proxyMember{
		n:       n,
		name:    name,
		guest:   proxyGuest(id),
		self:    netip.AddrPortFrom(self.Addr().Unmap(), self.Port()),
		tunnels: map[*tunnel]struct{}{},
	}
	defer p.closeAll()

	errLog := log.StandardLogger().WriterLevel(log.DebugLevel)
	defer func() { _ = errLog.Close() }()
	logger := stdlog.New(errLog, fmt.Sprintf("proxy %s: ", name), 0)

	p.forward = &httputil.ReverseProxy{
		Rewrite:      stripProxyHeaders,
		Transport:    &http.Transport{DialContext: p.dialTransport, DisableKeepAlives: true},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) { p.fail(w, r, err) },
		ErrorLog:     logger,
	}
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: proxyReadHeaderTimeout,
		ErrorLog:          logger,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		// A divert's preamble names the client's port.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, proxyClientKey{}, c.RemoteAddr())
		},
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()

	log.Debugf("proxy %s: serving on %s as %s", name, addr, p.guest)
	err := srv.Serve(ln)
	_ = srv.Close()
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("%s member %s: %w", proxyTransport, name, err)
}

// proxyMember is one process instance's proxy.
type proxyMember struct {
	n     *Network
	name  string
	guest netip.Addr
	// self is the proxy's own address, which no request may target.
	self    netip.AddrPort
	forward *httputil.ReverseProxy

	mu      sync.Mutex
	done    bool
	tunnels map[*tunnel]struct{}
}

func (p *proxyMember) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		p.serveConnect(w, r)
	case r.URL.IsAbs() && r.URL.Scheme == "http" && r.URL.Host != "":
		log.Debugf("proxy %s: %s %s", p.name, r.Method, r.URL.Redacted())
		p.forward.ServeHTTP(w, r)
	default:
		http.Error(w, proxyBadBody, http.StatusBadRequest)
	}
}

// serveConnect opens a tunnel to the target of a CONNECT and splices the
// client's connection to it until either side closes it.
func (p *proxyMember) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := splitTarget(r.URL.Host)
	if err != nil {
		http.Error(w, proxyBadBody, http.StatusBadRequest)
		return
	}
	log.Debugf("proxy %s: CONNECT %s", p.name, r.URL.Host)

	t := p.newTunnel()
	defer p.forget(t)
	defer t.close()
	upstream, release, err := p.dial(r.Context(), host, port, t.close)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	defer release()
	// A swap or the member's end can close the tunnel between the admit
	// and here. add closes the connection then.
	if !t.add(upstream) {
		p.fail(w, r, fmt.Errorf("%w %s", errProxyDenied, r.URL.Host))
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		log.Warnf("proxy %s: CONNECT %s: the server cannot hand over the connection", p.name, r.URL.Host)
		http.Error(w, proxyUpstreamBody, http.StatusInternalServerError)
		return
	}
	client, rw, err := hj.Hijack()
	if err != nil {
		log.Debugf("proxy %s: hijack: %v", p.name, err)
		return
	}
	if !t.add(client) {
		return
	}
	_ = client.SetDeadline(time.Time{})
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	// The client may send its first bytes, a TLS ClientHello, right behind
	// the request, and the server's reader may hold them already.
	if buffered := rw.Reader.Buffered(); buffered > 0 {
		b, _ := rw.Peek(buffered)
		if _, err := upstream.Write(b); err != nil {
			return
		}
	}
	splice(client, upstream)
}

// dialTransport is the forwarding transport's dial. Each request dials once,
// since the transport keeps no connection alive, and the connection is a
// tunnel of its own.
func (p *proxyMember) dialTransport(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := splitTarget(addr)
	if err != nil {
		return nil, err
	}
	t := p.newTunnel()
	conn, release, err := p.dial(ctx, host, port, t.close)
	if err != nil {
		p.forget(t)
		return nil, err
	}
	if !t.add(conn) {
		release()
		p.forget(t)
		return nil, fmt.Errorf("%w %s", errProxyDenied, addr)
	}
	return &flowConn{Conn: conn, done: func() {
		release()
		p.forget(t)
	}}, nil
}

// dial opens a connection to host:port if the egress policy in force allows
// it, or hands it to the socket of the divert it matches. stop closes the
// connection; a swap calls it when the policy it installs refuses the target.
// release forgets the flow once the caller is done.
//
// A name is looked up in the zones whatever the policy says, as the gateway's
// DNS server answers it. A name no zone holds is asked of the host's resolver
// when the policy allows it or a divert covers it, as the DNS server does.
// An answer is pinned for the member when the policy allows the name. Each
// address is tried in turn. The error wraps errProxyDenied when the policy
// refused every address, and errProxyUpstream otherwise.
func (p *proxyMember) dial(ctx context.Context, host string, port uint16, stop func()) (conn net.Conn, release func(), err error) {
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	policy := p.n.egress.inForce()

	var name string
	var candidates []netip.Addr
	fromZone := false
	if addr, err := netip.ParseAddr(host); err == nil {
		candidates = []netip.Addr{addr.WithZone("").Unmap()}
	} else {
		name = normalizeName(host)
		allowed := policy.AllowsQuery(name)
		_, inZone := p.n.zoneLookup(name)
		if !inZone && !allowed && !p.n.diverts.coversName(name) {
			p.n.rejects.reportName(p.guest, name, port)
			return nil, nil, fmt.Errorf("%w %s", errProxyDenied, target)
		}
		candidates, fromZone, err = p.lookup(ctx, name)
		if err != nil {
			return nil, nil, fmt.Errorf("%w %s: %v", errProxyUpstream, target, err)
		}
		// The DNS server learns a zone's record for a divert, and not its
		// default address.
		if !fromZone || lookupZones(p.n.zones, name).kind == zoneRecord {
			p.n.diverts.learn(name, candidates)
		}
		if allowed {
			policy.pinAnswer(p.guest, name, candidates, policy.DeniesQuery(name), time.Now().Add(pinTTL+pinGrace))
		}
	}

	var dialErr error
	for _, dst := range candidates {
		// A divert is matched first, as the forwarder matches it. A socket
		// that cannot be reached ends the request: the next address could
		// be dialed directly, past the socket.
		if rule := p.n.diverts.match(dst, port); rule != nil {
			conn, err := p.divert(ctx, rule, dst, port)
			if err != nil {
				return nil, nil, fmt.Errorf("%w %s: %v", errProxyUpstream, target, err)
			}
			return conn, func() {}, nil
		}
		// The proxy dials from the host. IPv6 is not forwarded for the other
		// members, and a policy written for IPv4 does not cover it. An address
		// on the gateway's subnet lives on the switch, where the host's routes
		// would send it to an unrelated machine. The gateway's own address
		// names this gateway wherever --gateway-ip puts it, and a link-local
		// address is the metadata service the forwarders keep guests from:
		// no policy admits either.
		if !dst.Is4() || p.n.subnet.Contains(dst) || dst == p.n.gatewayIP || dst.IsLinkLocalUnicast() {
			p.n.rejects.report(proxyTransport, p.guest, dst, port)
			continue
		}
		special := p.n.special(dst)
		if p.isSelf(dst, port) || (special && !policy.allowsSpecial(name, dst, fromZone)) {
			p.n.rejects.report(proxyTransport, p.guest, dst, port)
			continue
		}
		var also func(*Policy) bool
		if special {
			// A swap or revert re-judges the tunnel by the same rule.
			also = func(q *Policy) bool { return q.allowsSpecial(name, dst, fromZone) }
		}
		release, ok := p.n.egress.admitIf(p.guest, dst, stop, also)
		if !ok {
			p.n.rejects.report(proxyTransport, p.guest, dst, port)
			continue
		}
		conn, err := p.n.dial(ctx, "tcp", netip.AddrPortFrom(dst, port).String())
		if err != nil {
			release()
			dialErr = err
			continue
		}
		return conn, release, nil
	}
	if dialErr != nil {
		return nil, nil, fmt.Errorf("%w %s: %v", errProxyUpstream, target, dialErr)
	}
	return nil, nil, fmt.Errorf("%w %s", errProxyDenied, target)
}

// proxyClientKey is the context key of the client's address on a proxy
// connection.
type proxyClientKey struct{}

// divert hands a connection to dst:port to rule's socket. The preamble names
// the member's address and the client's port as the source.
func (p *proxyMember) divert(ctx context.Context, rule *divertRule, dst netip.Addr, port uint16) (net.Conn, error) {
	var srcPort uint16
	if a, ok := ctx.Value(proxyClientKey{}).(net.Addr); ok {
		if ap, err := netip.ParseAddrPort(a.String()); err == nil {
			srcPort = ap.Port()
		}
	}
	conn, err := dialDivert(rule.Socket, dst, port, p.guest, srcPort)
	if err != nil {
		rule.failed.Add(1)
		log.Warnf("divert: refused %s from %s to %s: %v", proxyTransport, p.guest,
			net.JoinHostPort(dst.String(), strconv.Itoa(int(port))), err)
		return nil, err
	}
	rule.diverted.Add(1)
	return conn, nil
}

// lookup resolves name by the zones, and by the host's resolver when no zone
// holds it. fromZone says which one answered.
func (p *proxyMember) lookup(ctx context.Context, name string) (addrs []netip.Addr, fromZone bool, err error) {
	if addrs, ok := p.n.zoneLookup(name); ok {
		if len(addrs) == 0 {
			return nil, true, fmt.Errorf("no record for %s", name)
		}
		return addrs, true, nil
	}
	ips, err := p.n.resolver.LookupIPAddr(ctx, name)
	if err != nil {
		return nil, false, err
	}
	for _, ip := range ips {
		if addr, ok := netip.AddrFromSlice(ip.IP); ok {
			addrs = append(addrs, addr.Unmap())
		}
	}
	if len(addrs) == 0 {
		return nil, false, fmt.Errorf("no address for %s", name)
	}
	return addrs, false, nil
}

// isSelf reports whether dst:port reaches the proxy itself.
func (p *proxyMember) isSelf(dst netip.Addr, port uint16) bool {
	if !p.self.IsValid() || port != p.self.Port() {
		return false
	}
	if dst == p.self.Addr() || dst.IsUnspecified() {
		return true
	}
	return p.self.Addr().IsUnspecified() && dst.IsLoopback()
}

// special reports whether dst is an address a proxy member refuses unless the
// policy names it. The link-local block and the gateway's own address are
// refused before this is asked.
func (n *Network) special(dst netip.Addr) bool {
	return dst.IsLoopback() || dst.IsUnspecified() || dst.IsMulticast() || n.hostAddrs.contains(dst)
}

// hostAddrSet is the addresses of the host's own interfaces. The proxy dials
// from the host, so a connection to one of them reaches a service the host
// binds to a wildcard address as loopback does.
//
// The proxy lists the interfaces again on every check (contains), so an
// address the host gained since the last one is never missed. The forwarders
// check every new flow, and a refused UDP flow is new again on each datagram,
// on the stack's dispatch path, so they take a listing up to hostAddrMaxAge
// old (recent). A listing that fails keeps the last one that did not. Until
// one listing has succeeded, every address counts as the host's own: the
// check fails closed.
type hostAddrSet struct {
	list func() ([]net.Addr, error)
	now  func() time.Time

	mu sync.Mutex
	// last is the last listing that succeeded, nil while none has.
	last map[netip.Addr]struct{}
	// tried is when the last listing started, whether it succeeded or not.
	tried time.Time
}

// hostAddrMaxAge is how old a listing recent answers by may be: an address
// the host gains is refused to the forwarders within it.
const hostAddrMaxAge = time.Second

func newHostAddrSet(list func() ([]net.Addr, error)) *hostAddrSet {
	if list == nil {
		list = net.InterfaceAddrs
	}
	return &hostAddrSet{list: list, now: time.Now}
}

// contains reports whether dst is an address of one of the host's
// interfaces, by a listing made now.
func (h *hostAddrSet) contains(dst netip.Addr) bool {
	return h.lookup(dst, 0)
}

// recent reports whether dst is an address of one of the host's interfaces,
// by a listing at most hostAddrMaxAge old. The interfaces are listed again
// only once that long has passed since the last try, so a flood of
// datagrams lists them, and a listing that keeps failing logs, once per
// hostAddrMaxAge.
func (h *hostAddrSet) recent(dst netip.Addr) bool {
	return h.lookup(dst, hostAddrMaxAge)
}

// lookup answers contains and recent. A listing tried less than maxAge ago
// is used as it is, and otherwise the interfaces are listed again. While one
// caller lists, the others answer by the listing before it.
func (h *hostAddrSet) lookup(dst netip.Addr, maxAge time.Duration) bool {
	if h == nil {
		return false
	}
	dst = dst.WithZone("").Unmap()
	h.mu.Lock()
	if maxAge > 0 && h.now().Sub(h.tried) < maxAge {
		defer h.mu.Unlock()
		return h.has(dst)
	}
	h.tried = h.now()
	h.mu.Unlock()

	addrs, err := h.list()
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		if h.last == nil {
			log.Warnf("egress: cannot list the host's addresses, refusing %s: %v", dst, err)
			return true
		}
		log.Debugf("egress: list the host's addresses, keeping the last list: %v", err)
		return h.has(dst)
	}
	set := make(map[netip.Addr]struct{}, len(addrs))
	for _, a := range addrs {
		if addr, ok := ifaceAddr(a); ok {
			set[addr] = struct{}{}
		}
	}
	h.last = set
	return h.has(dst)
}

// has answers by the last listing that succeeded, and true while none has.
// h.mu is held.
func (h *hostAddrSet) has(dst netip.Addr) bool {
	if h.last == nil {
		return true
	}
	_, ok := h.last[dst]
	return ok
}

// ifaceAddr returns the address of one entry of net.InterfaceAddrs.
func ifaceAddr(a net.Addr) (netip.Addr, bool) {
	var ip net.IP
	switch v := a.(type) {
	case *net.IPNet:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	default:
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return addr.WithZone("").Unmap(), ok
}

// newTunnel tracks a new tunnel, which closeAll closes. Once the member has
// ended, the tunnel is closed from the start.
func (p *proxyMember) newTunnel() *tunnel {
	t := &tunnel{}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		t.closed = true
		return t
	}
	p.tunnels[t] = struct{}{}
	return t
}

func (p *proxyMember) forget(t *tunnel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tunnels, t)
}

// closeAll closes every tunnel and every tunnel opened from now on.
func (p *proxyMember) closeAll() {
	p.mu.Lock()
	p.done = true
	tunnels := make([]*tunnel, 0, len(p.tunnels))
	for t := range p.tunnels {
		tunnels = append(tunnels, t)
	}
	clear(p.tunnels)
	p.mu.Unlock()
	for _, t := range tunnels {
		t.close()
	}
}

// tunnel is the connections of one admitted flow: the upstream connection,
// and the client's for a CONNECT.
type tunnel struct {
	mu     sync.Mutex
	closed bool
	conns  []net.Conn
}

// add puts c in the tunnel. It closes c and returns false when the tunnel is
// closed already.
func (t *tunnel) add(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		_ = c.Close()
		return false
	}
	t.conns = append(t.conns, c)
	return true
}

func (t *tunnel) close() {
	t.mu.Lock()
	t.closed = true
	conns := t.conns
	t.conns = nil
	t.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// flowConn is a forwarded request's upstream connection. Its first Close
// releases the flow.
type flowConn struct {
	net.Conn
	once sync.Once
	done func()
}

func (c *flowConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.done)
	return err
}

// splice copies a to b and b to a until both directions end. A direction
// that ends half-closes its destination, so the other one can finish.
func splice(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyHalf(a, b)
	}()
	go func() {
		defer wg.Done()
		copyHalf(b, a)
	}()
	wg.Wait()
}

func copyHalf(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = dst.Close()
}

// splitTarget splits a CONNECT target or a dial address into a host and a
// port, both required.
func splitTarget(target string) (string, uint16, error) {
	host, portString, err := net.SplitHostPort(target)
	if err != nil {
		return "", 0, fmt.Errorf("invalid target %q, expected host:port", target)
	}
	port, err := strconv.ParseUint(portString, 10, 16)
	if err != nil || port == 0 || host == "" {
		return "", 0, fmt.Errorf("invalid target %q, expected host:port", target)
	}
	return host, uint16(port), nil
}

// stripProxyHeaders drops the Proxy-* headers the client meant for the proxy.
// The reverse proxy has dropped the hop-by-hop headers already.
func stripProxyHeaders(pr *httputil.ProxyRequest) {
	for key := range pr.Out.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(key), "Proxy-") {
			pr.Out.Header.Del(key)
		}
	}
}

// fail answers a request the proxy could not serve: 403 for a target the
// policy refuses, 502 for one it could not reach. The body is fixed; err goes
// to the host's log.
func (p *proxyMember) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, body := http.StatusBadGateway, proxyUpstreamBody
	if errors.Is(err, errProxyDenied) {
		status, body = http.StatusForbidden, proxyDeniedBody
		log.Debugf("proxy %s: %s %s: %v", p.name, r.Method, r.URL.Redacted(), err)
	} else {
		log.Infof("proxy %s: %s %s: %v", p.name, r.Method, r.URL.Redacted(), err)
	}
	http.Error(w, body, status)
}

// reportName logs a name the policy refuses to resolve for a proxy member,
// once per interval as report does for an address.
func (l *rejectLog) reportName(guest netip.Addr, name string, port uint16) {
	if !l.first(fmt.Sprintf("%s|%s|%s|%d", proxyTransport, guest, name, port), time.Now()) {
		return
	}
	log.Warnf("egress: rejected %s from %s to %s", proxyTransport, guest, net.JoinHostPort(name, strconv.Itoa(int(port))))
}
