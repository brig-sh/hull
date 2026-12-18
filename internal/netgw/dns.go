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
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/miekg/dns"
	log "github.com/sirupsen/logrus"
)

// The gateway's resolver answers two kinds of name. The records the gateway
// was started with are served from here, so a guest with no /etc/hosts still
// finds its peers. Everything else is passed to the host's resolver.

// resolver is the host-side resolver, narrowed to what this handler asks of
// it so tests can stand in for it.
type resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupNS(ctx context.Context, name string) ([]*net.NS, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

type dnsHandler struct {
	zones    []gvntypes.Zone
	upstream resolver
	policy   policySource
	diverts  *diverts
	rejects  *rejectLog
}

// policySource gives the policy in force. A *Policy is its own; a running
// gateway's is the egress state, whose policy can be swapped.
type policySource interface {
	inForce() *Policy
}

func (p *Policy) inForce() *Policy { return p }

// currentPolicy is the policy one query is answered under. It is read once
// per query, so a swap in the middle of one does not mix two policies.
func (h *dnsHandler) currentPolicy() *Policy {
	if h.policy == nil {
		return nil
	}
	return h.policy.inForce()
}

func (h *dnsHandler) handle(w dns.ResponseWriter, r *dns.Msg, maxSize int) {
	m := new(dns.Msg)
	m.SetReply(r)
	m.RecursionAvailable = true
	h.addAnswers(m, guestAddr(w.RemoteAddr()))
	if edns0 := r.IsEdns0(); edns0 != nil {
		maxSize = int(edns0.UDPSize())
	}
	m.Truncate(maxSize)
	if err := w.WriteMsg(m); err != nil {
		log.Errorf("dns: %v", err)
	}
}

// addAnswers fills in the reply. Under a deny-default policy a name no allow
// glob covers is refused outright: an address the guest never learns is an
// address it cannot reach, which is what makes direct-to-IP, DNS-over-HTTPS
// and DNS-over-TLS dead ends rather than cases to special-case.
//
// The host of a divert is answered even when the policy would refuse it. Its
// addresses are not pinned then, so only the diverted port is reachable on
// them.
func (h *dnsHandler) addAnswers(m *dns.Msg, guest netip.Addr) {
	for _, q := range m.Question {
		if h.addLocalAnswers(m, q) {
			continue
		}
		policy := h.currentPolicy()
		allowed := policy.AllowsQuery(q.Name)
		if !allowed && !h.diverts.coversName(q.Name) {
			h.rejects.reportQuery(guest, q)
			m.Answer = nil
			m.Rcode = dns.RcodeRefused
			return
		}
		h.addUpstreamAnswers(m, q, guest, policy, allowed)
	}
}

// reportQuery logs a refused query once per interval. The type is in the line
// because a resolver asks for A and AAAA side by side, and the key folds case
// because a resolver may randomise it per query.
func (l *rejectLog) reportQuery(guest netip.Addr, q dns.Question) {
	if !l.first(fmt.Sprintf("dns|%s|%s|%d", guest, normalizeName(q.Name), q.Qtype), time.Now()) {
		return
	}
	log.Warnf("egress: refused the %s query %s from %s", dns.Type(q.Qtype), q.Name, guest)
}

// guestAddr is the address of whoever sent the query, which is the guest the
// answer is pinned for.
func guestAddr(a net.Addr) netip.Addr {
	var ip net.IP
	switch v := a.(type) {
	case *net.UDPAddr:
		ip = v.IP
	case *net.TCPAddr:
		ip = v.IP
	default:
		return netip.Addr{}
	}
	addr, _ := netip.AddrFromSlice(ip)
	return addr.Unmap()
}

// pin puts the addresses of an answer in the asking guest's set, so a rule
// written against a name is enforceable against a packet. Only the gateway's
// own answers are pinned, which is what ties the two together.
//
// The answer is pinned under policy, the one the query was answered under. If
// that policy was swapped out meanwhile the pin goes with it, which is the
// safe way round: the guest asks again under the policy now in force.
func (h *dnsHandler) pin(policy *Policy, guest netip.Addr, name string, ips []net.IP) {
	if policy == nil || !guest.IsValid() {
		return
	}
	addrs := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if addr, ok := netip.AddrFromSlice(ip); ok {
			addrs = append(addrs, addr.Unmap())
		}
	}
	policy.pinAnswer(guest, name, addrs, policy.DeniesQuery(name), time.Now().Add(pinTTL+pinGrace))
}

// answerTTL is both what the gateway tells the guest and how long it honours
// the answer for. They are the same number on purpose.
func (h *dnsHandler) answerTTL(policy *Policy) uint32 {
	if !policy.HasHostRules() {
		return 0
	}
	return uint32(pinTTL.Seconds())
}

// addLocalAnswers serves the records the gateway was given. It reports
// whether the name belongs to the gateway, which is what stops a service name
// from being asked of the host's resolver.
func (h *dnsHandler) addLocalAnswers(m *dns.Msg, q dns.Question) bool {
	ans := lookupZones(h.zones, q.Name)
	switch ans.kind {
	case zoneNone:
		return false
	case zoneNXDomain:
		m.Rcode = dns.RcodeNameError
		return true
	}
	// The gateway holds one address per name, so a query for anything else
	// about that name is answered, emptily, by the gateway rather than asked
	// of the host.
	if q.Qtype == dns.TypeA {
		m.Answer = append(m.Answer, &dns.A{Hdr: rrHeader(q.Name, dns.TypeA, 0), A: ans.ip})
		if addr, ok := netip.AddrFromSlice(ans.ip); ans.kind == zoneRecord && ok {
			h.diverts.learn(q.Name, []netip.Addr{addr})
		}
	}
	return true
}

// zoneKind is what the zones say about a name.
type zoneKind int

const (
	// zoneNone means no zone holds the name.
	zoneNone zoneKind = iota
	// zoneRecord means a record of a zone matched the name.
	zoneRecord
	// zoneDefault means the name falls under a zone's default address.
	zoneDefault
	// zoneNXDomain means the name is in a zone that has no record for it.
	zoneNXDomain
)

// zoneAnswer is a name's answer from the zones, with the address of a
// zoneRecord or a zoneDefault.
type zoneAnswer struct {
	kind zoneKind
	ip   net.IP
}

// lookupZones finds qname in zones. The DNS server and the proxy share it.
//
// A zone named "." holds names with no domain of their own, which is how
// compose registers its services. Such a zone is not authoritative for the
// whole namespace: a name it has no record for falls through to the host's
// resolver, or nothing outside the project would resolve at all.
func lookupZones(zones []gvntypes.Zone, qname string) zoneAnswer {
	name := normalizeName(qname)
	for _, zone := range zones {
		zoneName := normalizeName(zone.Name)
		withoutZone := name
		switch {
		case zoneName == "":
		case strings.HasSuffix(name, "."+zoneName):
			withoutZone = strings.TrimSuffix(name, "."+zoneName)
		default:
			continue
		}

		for _, record := range zone.Records {
			matched := (record.Name != "" && normalizeName(record.Name) == withoutZone) ||
				(record.Regexp != nil && record.Regexp.MatchString(withoutZone))
			if matched {
				return zoneAnswer{kind: zoneRecord, ip: record.IP}
			}
		}

		if zoneName == "" {
			continue
		}
		if len(zone.DefaultIP) > 0 {
			return zoneAnswer{kind: zoneDefault, ip: zone.DefaultIP}
		}
		return zoneAnswer{kind: zoneNXDomain}
	}
	return zoneAnswer{kind: zoneNone}
}

// zoneLookup returns the addresses the gateway's zones hold for name, and
// whether a zone holds the name at all. A name in a zone with no record for
// it returns no addresses and true.
func (n *Network) zoneLookup(name string) ([]netip.Addr, bool) {
	ans := lookupZones(n.zones, name)
	if ans.kind == zoneNone {
		return nil, false
	}
	if addr, ok := netip.AddrFromSlice(ans.ip); ok {
		return []netip.Addr{addr.Unmap()}, true
	}
	return nil, true
}

// addUpstreamAnswers asks the host's resolver. pin says whether the addresses
// of an A answer are pinned for the guest under policy.
func (h *dnsHandler) addUpstreamAnswers(m *dns.Msg, q dns.Question, guest netip.Addr, policy *Policy, pin bool) {
	ctx := context.TODO()
	ttl := h.answerTTL(policy)
	switch q.Qtype {
	case dns.TypeA:
		addrs, err := h.upstream.LookupIPAddr(ctx, q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		var pinned []net.IP
		learned := make([]netip.Addr, 0, len(addrs))
		for _, a := range addrs {
			if addr, ok := netip.AddrFromSlice(a.IP); ok {
				learned = append(learned, addr)
			}
			v4 := a.IP.To4()
			if v4 == nil {
				continue
			}
			pinned = append(pinned, v4)
			m.Answer = append(m.Answer, &dns.A{Hdr: rrHeader(q.Name, dns.TypeA, ttl), A: v4})
		}
		h.diverts.learn(q.Name, learned)
		if pin {
			h.pin(policy, guest, q.Name, pinned)
		}
	case dns.TypeCNAME:
		cname, err := h.upstream.LookupCNAME(ctx, q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		m.Answer = append(m.Answer, &dns.CNAME{Hdr: rrHeader(q.Name, dns.TypeCNAME, ttl), Target: cname})
	case dns.TypeMX:
		records, err := h.upstream.LookupMX(ctx, q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		for _, mx := range records {
			m.Answer = append(m.Answer, &dns.MX{Hdr: rrHeader(q.Name, dns.TypeMX, ttl), Mx: mx.Host, Preference: mx.Pref})
		}
	case dns.TypeNS:
		records, err := h.upstream.LookupNS(ctx, q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		for _, ns := range records {
			m.Answer = append(m.Answer, &dns.NS{Hdr: rrHeader(q.Name, dns.TypeNS, ttl), Ns: ns.Host})
		}
	case dns.TypeSRV:
		_, records, err := h.upstream.LookupSRV(ctx, "", "", q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		for _, srv := range records {
			m.Answer = append(m.Answer, &dns.SRV{
				Hdr:      rrHeader(q.Name, dns.TypeSRV, ttl),
				Port:     srv.Port,
				Priority: srv.Priority,
				Target:   srv.Target,
				Weight:   srv.Weight,
			})
		}
	case dns.TypeTXT:
		txts, err := h.upstream.LookupTXT(ctx, q.Name)
		if err != nil {
			m.Rcode = dns.RcodeNameError
			return
		}
		for _, txt := range txts {
			m.Answer = append(m.Answer, &dns.TXT{Hdr: rrHeader(q.Name, dns.TypeTXT, ttl), Txt: splitTXT(txt)})
		}
	}
	// Every other type, AAAA among them, is answered with no records. IPv6
	// forwarding is not wired up, so handing a guest an IPv6 address would
	// only send it down a path the netstack drops, and there is nothing to
	// pin. Pinning already holds both families for the day it is.
}

func rrHeader(name string, rrtype uint16, ttl uint32) dns.RR_Header {
	return dns.RR_Header{Name: name, Rrtype: rrtype, Class: dns.ClassINET, Ttl: ttl}
}

// splitTXT cuts a TXT value into the 255-byte strings the wire format holds.
func splitTXT(s string) []string {
	const max = 255
	var out []string
	for len(s) > max {
		out = append(out, s[:max])
		s = s[max:]
	}
	return append(out, s)
}
