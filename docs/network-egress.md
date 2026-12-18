# Egress filtering in the network gateway

`hull network-gateway` gives every guest in a project its NIC: one userspace
process holding a gvisor netstack, a layer 2 switch, DHCP, DNS and the host
port forwards. It is also the one place every packet a guest sends to the
outside world already passes through, which is where egress filtering sits.

Filtering is off unless `--egress-default` is given. Without it the gateway
behaves as it always has and forwards everything.

## Give each sandbox its own gateway

**A policy belongs to a gateway, not to a guest.** The rules are flags on the
gateway process, and every microVM behind that gateway answers to all of them.
No rule can be written to apply to one member and not another.

So a sandbox that needs an egress policy of its own needs a network of its
own. Run one gateway per sandbox and the boundary lands where you want it: one
gateway, one guest, one policy. That is the intended shape, and every claim on
this page about what a guest can reach assumes it.

Sharing a gateway shares the policy, in both directions. `hull run
--gateway-sock` joins an existing gateway and takes its policy. That suits a
set of guests that are one unit of trust. It does not suit two agents that must
not reach the same things: put those on separate gateways.

**`hull compose up` takes the same egress flags** and starts the project's
gateway with them, so every service of the project answers to that one
policy. Without `--egress-default` a project's gateway is unfiltered. `hull
run` has no egress flags: to filter a single microVM, start a gateway
yourself with a policy and join it with `hull run --net shared
--gateway-sock`.

Per-sandbox networks are brig-sh/brig#15.

## The flags

```
--egress-default allow|deny        the verdict for a connection no rule matches
--egress-allow host=<glob>         repeatable
--egress-allow cidr=<cidr>         repeatable
--egress-deny  host=<glob>         repeatable
--egress-deny  cidr=<cidr>         repeatable
```

A sandbox that should reach two APIs:

```
hull network-gateway --socket ... \
  --egress-default deny \
  --egress-allow host=api.example.com \
  --egress-allow 'host=*.githubusercontent.com'
```

A sandbox that may reach the internet but not the host's own networks:

```
hull network-gateway --socket ... \
  --egress-default allow \
  --egress-deny cidr=10.0.0.0/8 \
  --egress-deny cidr=192.168.0.0/16
```

Link-local `169.254.0.0/16` needs no rule, and a rule for it does nothing.
The forwarder short-circuits that range before the policy is consulted, with a
reset for TCP and a drop for UDP. An allow rule for it can never take effect
and a deny rule for it changes nothing. The gateway's own address is treated
the same way. A proxy member, below, refuses both whatever the policy says,
as the forwarder does.

The gateway dials from the host, so an address the host takes as its own
reaches every service the host binds to it or to a wildcard address. These
are a loopback address (`127.0.0.0/8`), the unspecified address `0.0.0.0`, a
multicast address (`224.0.0.0/4`), and every address of the host's own
interfaces. The forwarder refuses each of them, with a reset for TCP and a
drop for UDP, unless a `cidr=` allow rule with a prefix longer than `/0`
contains it. `--egress-default allow`, `cidr=0.0.0.0/0`, a `host=` rule and a
gateway with no policy at all do not open it. A deny rule that matches it
wins over the allow.

Most of the first three never reach the forwarder: the netstack drops TCP to
any of them, and UDP to loopback or multicast, so mDNS to `224.0.0.251` goes
nowhere whatever the policy says, and no rule changes that. UDP to `0.0.0.0`
reaches the forwarder, and an address of the host's interfaces does, over
TCP and UDP, so those are the ones a rule opens.

The forwarder lists the host's interfaces at most once a second, however many
connections and datagrams ask, so an address the host gains is refused within
a second. Every address is refused until one listing has succeeded, and a
listing that fails keeps the last one that did not. This applies to VM guests
and to Linux process instances on a tap, as it does to the proxy below, which
lists them on each check. A microVM that reached a service on the host's LAN
address before needs a rule now, for example
`--egress-allow cidr=192.168.1.20/32`, given to the gateway, or to
`hull compose up` for a project's services.

## How a rule is matched

A `cidr` rule is matched against the address a connection is opened to. It
takes IPv4 and IPv6 prefixes, and a rule of one family never covers the other:
`cidr=0.0.0.0/0` does not admit an IPv6 address.

A `host` rule is a glob matched against the name a guest asks the gateway's
resolver for. `*` spans dots, so `*.example.com` covers `a.example.com` and
`a.b.example.com`, but not `example.com` itself; list the apex separately if
you want it. Names are compared case-folded and without the trailing dot.

Precedence is deny, then allow, then the default, decided per connection. A
`cidr` rule and a `host` rule sit at the same level: any deny beats any allow.

## Why host globs work

A packet carries an address, not a name, so a name has to be turned into
addresses before it can be enforced. Under `--egress-default deny` the
gateway's resolver is the only one a guest can reach, so it does that itself: an answer it gives out puts its
addresses in that guest's allow set, and the connection check consults the
set. Pins are per guest and they expire, and a guest that never asked never
inherits another's. The pin structures accept both address families, but the
resolver drops IPv6 addresses out of an upstream answer before anything is
pinned, so in practice a pin set only ever holds IPv4 addresses.

The gateway tells the guest the same TTL it enforces, so what the guest caches
and what the gateway honours cannot drift apart, and adds a short grace period
for a guest that connects on an answer that has just expired.

## A host rule authorizes an address

The filter sees addresses. A `host` rule is enforced on the addresses the
gateway resolved for that name, so it admits whatever else answers on them.
Two names behind one address are one destination here.

That matters for shared front ends. If `api.example.com` sits behind a CDN or
a reverse proxy, its address serves other names too, and a guest reaches them
with its own `Host` header or SNI. The resolver refusing those names does not
stop it, because the guest already holds an address that serves them.

So a `host` rule is as narrow as the address behind the name. For an API on a
dedicated address it is exact. For one on shared infrastructure it is not, and
a `cidr` deny is what narrows it.

## Names whose addresses move

Pinning covers a guest that asks again. Plenty of runtimes do not: a resolver
that caches past the TTL, or an application that holds an address for the life
of the process, will keep using an address the gateway has since forgotten,
and a name behind a rotating record set will hand out an address that was
never pinned. The name is allowed and the connection is refused anyway.

So the gateway also resolves the named hosts in its rules on a timer,
`--egress-refresh` (30s by default, `0` disables), and keeps whatever they
currently answer with. An address that stops appearing loses its place after
three rounds, so a resolver that fails once does not cut a sandbox's egress,
and one that stays broken does not keep an address alive forever.

These addresses are not held per guest, and a pin is. The operator wrote the
host into the policy, so it is reachable for every guest behind that gateway,
whether or not the guest ever asked for the name. That grants nothing a guest
could not already have had by resolving the name itself, because one gateway
carries one policy for everything on it.

This works for a rule that names one host, `host=api.example.com`. A glob
cannot be resolved ahead of a query, because there is no way to enumerate what
`*.example.com` stands for, so globs stay driven by what guests ask for.

Resolving a `host` deny on the same timer is what makes it more than best
effort under `--egress-default allow`: the addresses the name answers with are
blocked whether or not the guest asked this resolver for them.

Under `--egress-default deny` this has a second effect. A query for a name no
allow glob covers is answered `REFUSED`, so a guest cannot learn an address
here that it is not allowed to reach. DNS-over-HTTPS and DNS-over-TLS to an
off-gateway resolver are then dead ends too, because reaching that resolver is
itself a connection the default denies.

Be precise about direct-to-IP, though. It is not blocked as a category. A
connection sent straight to an address gets out whenever that address matches a
`cidr` allow rule, or is currently held by the refresh timer for a literal
`host` rule, or is still pinned for that guest, or the default is `allow`. What
`--egress-default deny` removes is the guest's ability to *learn* a new address
through this resolver. It does not stop a guest using an address it already
has.

The flip side is worth stating plainly. Under `--egress-default deny`, a guest
resolves only what an allow glob covers, so a policy written entirely in
`cidr` rules leaves guests with no name resolution at all. Write the names you
want resolvable as host globs.

Under `--egress-default allow`, a `host` deny is best effort. The guest is
free to reach an address it learned somewhere else, and traffic sent straight
to an IP never asks for a name. Resolving the name on a timer closes most of
that gap for a rule naming one host, but not for a glob. A `cidr` deny has no
such gap at all.

## What the gateway refuses to start with

A rule it cannot parse stops it, naming the rule. So does `--egress-allow` or
`--egress-deny` without `--egress-default`, which would enforce nothing.
Unknown flags are refused as they always have been, so an older gateway handed
these flags fails rather than running wide open while its operator believes it
is filtering.

## Swapping the policy until a deadline

With `--api`, a gateway started with `--egress-default` takes another policy
for a while and then goes back to the one it started with:

```bash
curl --unix-socket /tmp/gw.api -X PUT http://gw/egress \
  -d '{"default":"deny","allow":["host=pypi.org","host=*.pythonhosted.org"],"until":"2026-12-16T13:00:00Z"}'
curl --unix-socket /tmp/gw.api -X DELETE http://gw/egress
```

`allow` and `deny` are spelled as `--egress-allow` and `--egress-deny` are,
and either may be left out. `until` is an RFC 3339 time in the future and no
more than 24 hours ahead. The new policy
replaces the old one whole; diverts stay as the gateway started with them. A
second `PUT` replaces the first, deadline and all, and `DELETE` goes back now.

The gateway keeps the deadline and the policy it started with itself, and goes
back on its own, with no other process and no network. If the gateway dies,
the guests lose their network as they always have, so a swap never outlives
it.

At each change, every connection the gateway is carrying is judged again under
the policy now in force and closed if that policy does not allow it. A
connection opened under a relaxation does not outlive it. Addresses pinned
from an answer, or resolved for a host rule, carry over only when the policy
now in force would have pinned or resolved them itself.

A refusal is a 4xx with a one-line reason: 409 for a `PUT` to a gateway started
without `--egress-default`, which has nothing to go back to, and 400 for a body that
does not parse, a field it does not know, a default other than `allow` or
`deny`, a rule the gateway would refuse at start, or an `until` that is not in
the future or is more than 24 hours ahead. A `DELETE` to a gateway started
without `--egress-default` answers 200, as there is nothing to go back from. A
gateway without this answers 404.

## Process instances on Linux

A Linux process instance joins a gateway the same way a microVM does, with
`--net shared`, `--gateway-sock` and `--gateway-cidr`. The gateway receives the
instance's Ethernet frames through a tap device instead of a VM socket. Those
frames pass through the same switch and the same egress rules, so the rules
on this page apply unchanged. The policy still belongs to the gateway, and
every instance on it answers to the same rules. Joining needs root; see
[networking.md](networking.md#two-join-mechanisms) and
[process-isolation.md](process-isolation.md#network).

## Process instances on macOS and Windows

A process instance on macOS or Windows joins a gateway as a proxy member. It
has no network device, so its connections go through the gateway's HTTP proxy.
The proxy checks each connection against the policy in force when the
connection is made. See [process-isolation.md](process-isolation.md#network)
for how the instance reaches the proxy.

**Per request.** Each HTTP `CONNECT` request and each absolute `http://`
request is checked as the gateway checks a guest. A name in the gateway's
zones, its `--host` records among them, resolves whatever the policy says, as
the gateway's DNS server answers it, and a zone name with no record does not
resolve. Any other name must pass the policy's name rules, unless a divert
covers it, and is then asked of the host's resolver, and the answer is
pinned for the member when the policy allows the name. Each address is then
checked against the special addresses below and the policy. A denied request
gets a 403 and a request whose name does not resolve, or whose connection
fails, a 502, each with a fixed one-line body: `hull proxy: the egress policy
refuses this target` or `hull proxy: cannot reach this target`. Why is logged
on the gateway's host, never sent to the client, and a denial is reported as a
rejected connection. An origin-form request, or an absolute `https://` URI,
gets a 400. An HTTPS target goes through `CONNECT`.

**Special addresses.** The proxy dials from the host, so it refuses these
whatever the policy says: an IPv6 address, an address on the gateway's
subnet, the gateway's own address, a link-local address in `169.254.0.0/16`,
and the proxy's own address. No rule admits them.

It also refuses a loopback, unspecified or multicast address, and every
address of the host's own interfaces, unless the policy names it. It lists the
interfaces again on each check, so an address the host gains is refused from
then on, and until one listing has succeeded it treats every address as the
host's own. The policy names such an address in one of two ways, and a deny
rule that matches the address or the name overrides both:

- a `cidr=` allow rule with a prefix longer than `/0` that contains it;
- a name the gateway's own zones, such as its `--host` records, resolve to
  it, when an allow `host=` rule with no wildcard character (`*`, `?`, `[` or
  `\`) names that exact name. `host=*`, `host=?*` and `host=*.example.com` never
  admit one. Answers from the host's resolver never qualify.

The address must then pass the policy as any other does.

**Swaps.** A policy swap through `--api` applies to the proxy. The gateway
closes each tunnel that the new policy refuses, as it does for a guest.

**Lifetime.** The proxy member, and its listener, live as long as the
holder's connection to the gateway: hull's init on macOS, hull on a
foreground Windows run, and `hull __process-host` on a detached one, which
ends with the job on stop or rm. The holder keeps it for the instance's whole
life. When that connection closes, the gateway removes the member and closes
its tunnels. When the gateway ends the member first, by exiting or
restarting, the holder stops the instance: the sandbox or the relay would
otherwise keep allowing a loopback port that any local process could bind
next. hull joins only a control socket that you or root own, in a directory
that you or root own and that nobody else may enter. See
[process-isolation.md](process-isolation.md#network).

**Diverts.** `--divert` applies to the proxy as it does to a guest. A name a
divert covers resolves even when the policy refuses it, and its addresses are
learned by the divert, without a pin. A `CONNECT` or plain HTTP request to a
diverted address and port goes to the divert's socket before any other check,
the special addresses included, with no egress check of its own. Its preamble
names the member's address in `fd68:756c:6c::/48` and the client's port on the
proxy as the source. A socket that cannot be reached answers 502, and the
proxy does not go on to the name's other addresses.

## What this does not cover

**Guest to guest.** Guests behind one gateway share a switch, and traffic
between them is forwarded at layer 2 without reaching the netstack. No egress
rule applies to it, and `--egress-default deny` does not separate one guest
from another. Separation is a network per sandbox, as above.

**Ingress.** `--forward` exposes a guest's port on the host. It is a host
exposure, it is not egress, and no egress rule applies to it.

**ICMP.** A guest's ping is answered by the gateway itself: the netstack
treats the destination as one of its own addresses and replies, so an echo
request never leaves the host. A ping to a blocked address still succeeds and
still tells the guest nothing about the outside world.

**Source addresses.** The policy reads the source address out of the packet,
and a guest picks its own. One guest can therefore borrow another's resolved
answers by claiming its address, which the shared switch makes possible in the
first place. It widens nothing: a gateway carries one policy for every guest
on it, so those addresses are the ones the borrower's own queries would have
been answered with anyway. Binding an address to a member belongs with a
network per sandbox, not with a rule here.

**IPv6.** The netstack does not forward IPv6 yet: it registers no IPv6
protocol, so a guest's IPv6 frame is counted as an unsupported protocol and
discarded, with or without a policy. The gateway also hands out no `AAAA`
records, since an address the guest cannot use is one worth not giving it. The
filter itself is written for both families already: `cidr` rules take IPv6
prefixes and pins hold IPv6 addresses. What is missing is the forwarding, not
the filtering. The proxy member refuses IPv6 targets, literal or resolved, for
the same reason, and an address on the gateway's own subnet, which the host's
routes would not reach the guest at.

**Process instances outside the proxy.** A process instance on macOS or Windows
reaches the network through its proxy and its loopback ports. Other traffic is
denied by the sandbox or the AppContainer, and the gateway never carries it. On
macOS that includes name lookups: the Seatbelt profile denies
`/private/var/run/mDNSResponder` and its mach services, so a lookup cannot
reach the host's resolver past the gateway's policy. The process resolves no
external name itself; a name it sends through the proxy is resolved by the
gateway.

## The gateway itself

`hull network-gateway` is hidden from `hull --help`: `hull compose up` starts
one per project and `hull run --gateway-sock` joins one, so most people never
type it. It can be run by hand, and the flags beyond the egress policy are:

```
--socket PATH               control socket (required); guests and `run --gateway-sock` connect here
--api PATH                  HTTP API socket: healthcheck probe, and /forwards
--qemu-socket PATH          unix socket for QEMU (and hvi) stream-netdev members
--subnet CIDR               virtual subnet, default 10.87.0.0/24
--gateway-ip ADDR           the gateway's own address on it, default 10.87.0.1
--forward HOSTADDR:PORT=GUESTIP:PORT
                            host port forward, repeatable
--host NAME=IP              static DNS A record served by the gateway, repeatable
--project NAME              compose project to supervise; turns on restart policies
--supervise-interval DUR    liveness poll interval of that loop, default 2s
--egress-refresh DUR        how often the named hosts in the egress rules are re-resolved, default 30s; 0 disables
```

A hand-started gateway for one sandbox looks like this:

```
gw=$(mktemp -d)/gw.sock
hull network-gateway --socket "$gw" --egress-default deny \
  --egress-allow host=api.example.com &
hull run --net shared --gateway-sock "$gw" --gateway-cidr 10.87.0.10/24 <image>
```
