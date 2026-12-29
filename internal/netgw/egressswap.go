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
	"maps"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

// Swapping the egress policy until a deadline.
//
// A running gateway can be told to enforce another policy until a given time,
// and goes back to the policy it started with, the base, when that time comes.
// The gateway holds the base and the deadline itself, so the revert needs no
// other process, no network and no lease. If the gateway dies the guests lose
// their network with it, so a swap never outlives the gateway.
//
// The policy in force is one pointer. Every check loads it once, so a check
// sees the old policy or the new one and never a mix of the two, and there is
// no moment with no rules at all.
//
// Every flow the forwarders open is recorded with the policy in force. A swap
// judges each one again under the policy it installs, and closes the ones
// that policy does not allow. A flow opened under a relaxation does not
// outlive it.
//
// Pins and resolved addresses belong to the policy that made them. A policy
// swapped in takes over only the answers it would itself have pinned: each is
// judged again by the name that was asked. The base keeps what it had, so an
// address that only the relaxation allowed is gone with it.

var (
	// ErrEgressUnfiltered is a swap asked of a gateway started with no egress
	// policy. There is nothing to go back to at the deadline.
	ErrEgressUnfiltered = errors.New("this gateway was started without --egress-default, so it has no egress policy to revert to")
	// ErrEgressInvalid is a swap whose policy or deadline is refused.
	ErrEgressInvalid = errors.New("invalid egress swap")
)

// clock is the time the deadline is kept by. Tests replace it.
type clock interface {
	Now() time.Time
	// AfterFunc runs f after d, and returns what stops it.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// flow is one connection or UDP flow a forwarder opened.
type flow struct {
	guest, dst netip.Addr
	close      func()
}

// egressState is the policy in force on a running gateway, and the base it
// reverts to.
type egressState struct {
	base     *Policy
	clock    clock
	res      resolver
	refresh  time.Duration
	current  atomic.Pointer[Policy]
	deadline atomic.Int64 // Unix nanoseconds; 0 while the base is in force.
	// cut drops every frame and refuses every flow. It is read per frame.
	// No swap or revert touches it. See cut.go.
	cut  atomic.Bool
	cuts atomic.Uint64 // counts cuts, for cutSince.

	mu    sync.Mutex
	flows map[*flow]struct{}
	// held is the host-side connections a cut closes and a swap leaves.
	held map[*held]struct{}
	// gen counts swaps and reverts, so a timer set for one swap does nothing
	// once another has replaced it.
	gen       uint64
	stopTimer func() bool
	stopWatch context.CancelFunc
	ctx       context.Context
}

func newEgressState(base *Policy, c clock, res resolver, refresh time.Duration) *egressState {
	if c == nil {
		c = realClock{}
	}
	e := &egressState{base: base, clock: c, res: res, refresh: refresh, flows: map[*flow]struct{}{}, held: map[*held]struct{}{}}
	e.current.Store(base)
	return e
}

// start keeps the base's literal host rules resolved until ctx is done, and
// ties the watch of any policy swapped in later to ctx as well.
func (e *egressState) start(ctx context.Context) {
	e.mu.Lock()
	e.ctx = ctx
	e.mu.Unlock()
	go e.base.WatchHosts(ctx, e.res, e.refresh)
}

// inForce returns the policy every check is made against. A deadline that
// has passed is acted on here as well as by its timer, so a timer that fires
// late, as one can across a host sleep, does not leave the relaxation in
// force for the next connection.
func (e *egressState) inForce() *Policy {
	if d := e.deadline.Load(); d != 0 && !e.clock.Now().Before(time.Unix(0, d)) {
		e.expire()
	}
	return e.current.Load()
}

// admit records a flow from guest to dst if the gateway is not cut and the
// policy in force allows it.
// The check and the record are made under the lock a swap holds, so a flow is
// either judged by the swap or admitted under the policy it installed. stop
// closes the flow; release forgets it once it ends on its own.
func (e *egressState) admit(guest, dst netip.Addr, stop func()) (release func(), ok bool) {
	return e.admitSince(e.cutTicket(), guest, dst, stop)
}

// admitSince is admit for a flow whose ticket was taken earlier. It refuses
// one a cut passed, as hold does, even if the network is restored by now.
func (e *egressState) admitSince(ticket uint64, guest, dst netip.Addr, stop func()) (release func(), ok bool) {
	e.inForce()
	guest, dst = guest.Unmap(), dst.Unmap()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cutSince(ticket) || !e.current.Load().AllowsConnection(guest, dst) {
		return nil, false
	}
	f := &flow{guest: guest, dst: dst, close: stop}
	e.flows[f] = struct{}{}
	return func() {
		e.mu.Lock()
		delete(e.flows, f)
		e.mu.Unlock()
	}, true
}

// maxSwapSpan bounds how far ahead a swap's deadline may be. A relaxation is
// meant to be short; the bound also keeps the deadline inside the range
// UnixNano can hold, past which it would wrap negative and expire at once.
const maxSwapSpan = 24 * time.Hour

// swap puts the policy def, allow and deny describe in force until until.
// A swap made while another is in force replaces it, deadline and all.
func (e *egressState) swap(def string, allow, deny []string, until time.Time) error {
	if e.base == nil {
		return ErrEgressUnfiltered
	}
	switch EgressDefault(def) {
	case EgressAllow, EgressDeny:
	default:
		return fmt.Errorf("%w: default %q, expected allow or deny", ErrEgressInvalid, def)
	}
	p, err := ParseEgressPolicy(def, allow, deny)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrEgressInvalid, err)
	}
	now := e.clock.Now()
	if !until.After(now) {
		return fmt.Errorf("%w: until %s is not in the future", ErrEgressInvalid, until.UTC().Format(time.RFC3339))
	}
	if until.Sub(now) > maxSwapSpan {
		return fmt.Errorf("%w: until %s is more than %s from now", ErrEgressInvalid, until.UTC().Format(time.RFC3339), maxSwapSpan)
	}

	e.mu.Lock()
	e.stopLocked()
	doomed := e.installLocked(p)
	gen := e.gen
	e.deadline.Store(until.UnixNano())
	e.stopTimer = e.clock.AfterFunc(until.Sub(now), func() { e.onTimer(gen) })
	parent := e.ctx
	if parent == nil {
		parent = context.Background()
	}
	watchCtx, cancel := context.WithCancel(parent)
	e.stopWatch = cancel
	e.mu.Unlock()

	go p.WatchHosts(watchCtx, e.res, e.refresh)
	closeFlows(doomed)
	log.Infof("egress: swapped to %s until %s, closed %d flows", p.Summary(), until.UTC().Format(time.RFC3339), len(doomed))
	return nil
}

// revert puts the base back in force now. It does nothing when the base is
// already in force.
func (e *egressState) revert(why string) {
	e.mu.Lock()
	doomed, reverted := e.revertLocked()
	e.mu.Unlock()
	closeFlows(doomed)
	if reverted {
		log.Infof("egress: reverted to %s (%s), closed %d flows", e.base.Summary(), why, len(doomed))
	}
}

// expire reverts if the deadline has passed.
func (e *egressState) expire() {
	e.mu.Lock()
	d := e.deadline.Load()
	if d == 0 || e.clock.Now().Before(time.Unix(0, d)) {
		e.mu.Unlock()
		return
	}
	doomed, reverted := e.revertLocked()
	e.mu.Unlock()
	closeFlows(doomed)
	if reverted {
		log.Infof("egress: reverted to %s at the deadline, closed %d flows", e.base.Summary(), len(doomed))
	}
}

// onTimer is the deadline timer of swap number gen. The timer runs on elapsed
// time and the deadline is a wall-clock time, so a timer that fires early by
// the clock's reckoning is set again for what is left.
func (e *egressState) onTimer(gen uint64) {
	e.mu.Lock()
	if gen != e.gen {
		e.mu.Unlock()
		return
	}
	if left := time.Unix(0, e.deadline.Load()).Sub(e.clock.Now()); left > 0 {
		e.stopTimer = e.clock.AfterFunc(left, func() { e.onTimer(gen) })
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	e.expire()
}

// stopLocked ends the swap in force, if any: its timer and its host watch.
func (e *egressState) stopLocked() {
	e.gen++
	if e.stopTimer != nil {
		e.stopTimer()
		e.stopTimer = nil
	}
	if e.stopWatch != nil {
		e.stopWatch()
		e.stopWatch = nil
	}
	e.deadline.Store(0)
}

func (e *egressState) revertLocked() (doomed []*flow, reverted bool) {
	e.stopLocked()
	if e.current.Load() == e.base {
		return nil, false
	}
	return e.installLocked(e.base), true
}

// installLocked puts p in force and returns the flows it does not allow,
// already forgotten, for the caller to close once the lock is released.
func (e *egressState) installLocked(p *Policy) []*flow {
	p.carryFrom(e.current.Load())
	e.current.Store(p)
	var doomed []*flow
	for f := range e.flows {
		if !p.AllowsConnection(f.guest, f.dst) {
			delete(e.flows, f)
			doomed = append(doomed, f)
		}
	}
	return doomed
}

func closeFlows(flows []*flow) {
	for _, f := range flows {
		f.close()
	}
}

// carryFrom takes over from old the pins and resolved addresses p would have
// made itself: an answer whose name p would answer, and the addresses of a
// host p also names in a rule. Expiries are kept as they were.
func (p *Policy) carryFrom(old *Policy) {
	if p == nil || old == nil || p == old {
		return
	}
	type answer struct {
		guest netip.Addr
		name  string
		addrs map[netip.Addr]time.Time
	}
	var answers []answer
	resolved := map[string]map[netip.Addr]time.Time{}
	old.mu.Lock()
	for guest, pins := range old.pins {
		for name, addrs := range pins.answers {
			answers = append(answers, answer{guest, name, maps.Clone(addrs)})
		}
	}
	for host, addrs := range old.resolvedHosts {
		resolved[host] = maps.Clone(addrs)
	}
	old.mu.Unlock()

	// Real time, not the state's clock: pin expiries are stamped and swept
	// with time.Now, so they are compared against the same.
	now := time.Now()
	for _, a := range answers {
		if !p.AllowsQuery(a.name) {
			continue
		}
		deny := p.DeniesQuery(a.name)
		for addr, expiry := range a.addrs {
			if now.Before(expiry) {
				p.pinAnswer(a.guest, a.name, []netip.Addr{addr}, deny, expiry)
			}
		}
	}

	allowHosts, denyHosts := p.allow.literalHosts(), p.deny.literalHosts()
	p.mu.Lock()
	defer p.mu.Unlock()
	for host, addrs := range resolved {
		for addr, expiry := range addrs {
			if !now.Before(expiry) {
				continue
			}
			one := map[string][]netip.Addr{host: {addr}}
			if slices.Contains(allowHosts, host) {
				p.addResolvedLocked(one, p.resolvedAllow, expiry)
			}
			if slices.Contains(denyHosts, host) {
				p.addResolvedLocked(one, p.resolvedDeny, expiry)
			}
		}
	}
}
