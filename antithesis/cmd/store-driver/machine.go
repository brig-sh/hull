package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"hegel.dev/go/hegel"

	"github.com/brig-sh/hull/antithesis/internal/fixtures"
)

// maxInflight bounds the worker processes running at once.
const maxInflight = 6

var slots = make(chan struct{}, maxInflight)

var (
	instIDs  = []string{"inst-0", "inst-1", "inst-2"}
	statuses = []string{"running", "stopped", "starting", "creating", "error"}
)

func platform(p string) *v1.Platform {
	os, arch, _ := strings.Cut(p, "/")
	return &v1.Platform{OS: os, Architecture: arch}
}

type machine struct{ w *workload }

// enter reports whether a rule may act: not while an eventually runs.
func (m *machine) enter() bool { return m.w.evMu.TryRLock() }
func (m *machine) leave()      { m.w.evMu.RUnlock() }

// async starts f on its own goroutine once a worker slot is free. Waiting
// for the slot, rather than skipping, paces the rules by the operations they
// start: a rule that returns at once lets hegel spin through rounds, and the
// test case records every draw it makes.
func (m *machine) async(f func()) bool {
	select {
	case slots <- struct{}{}:
	case <-time.After(10 * time.Second):
		return false
	}
	go func() {
		defer func() { <-slots }()
		f()
	}()
	return true
}

func (m *machine) RulePull(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	p := hegel.Draw(tc, hegel.SampledFrom(m.w.set.Pulls()))
	m.async(func() { m.w.pull(p) })
}

// RuleKill SIGKILLs one running worker, as a user's ^C or a crash would.
func (m *machine) RuleKill(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
		return
	}
	ops := m.w.inflightOps()
	if len(ops) == 0 {
		return
	}
	slices.SortFunc(ops, func(a, b *op) int { return int(a.id - b.id) })
	o := ops[hegel.Draw(tc, hegel.Integers(0, len(ops)-1))]
	// When the kill lands in the operation comes from when the rule runs.
	m.w.kill(o.id)
}

func (m *machine) RuleRmi(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
		return
	}
	img := hegel.Draw(tc, hegel.SampledFrom(m.w.set.Images()))
	m.async(func() { m.w.rmi(img.Digest) })
}

func (m *machine) RuleSweep(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.2)) {
		return
	}
	m.async(func() { m.w.sweep() })
}

func (m *machine) RuleMoveTag(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.15)) {
		return
	}
	to := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta"}))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", registryAdm+"/move?to="+to, nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (m *machine) RuleInstance(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	id := hegel.Draw(tc, hegel.SampledFrom(instIDs))
	action := hegel.Draw(tc, hegel.SampledFrom([]string{"inst-create", "inst-save", "inst-save", "inst-delete"}))
	digest := hegel.Draw(tc, hegel.SampledFrom(m.w.set.Images())).Digest
	status := hegel.Draw(tc, hegel.SampledFrom(statuses))
	m.async(func() { m.w.instanceOp(action, id, digest, status) })
}

func (m *machine) RuleCheckInstances(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	id := hegel.Draw(tc, hegel.SampledFrom(instIDs))
	m.w.checkInstance(id)
}

func (m *machine) RuleCheckImages(tc hegel.TestCase) {
	if !m.enter() {
		return
	}
	defer m.leave()
	if !hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
		return
	}
	m.w.checkImages(false)
}

// RuleEventually stops faults for good, waits for the store to settle,
// checks what must hold once faults stop, and ends the timeline.
func (m *machine) RuleEventually(tc hegel.TestCase) {
	if os.Getenv("DISABLE_EVENTUALLY") != "" {
		return
	}
	if !eventuallyDue(tc) {
		return
	}
	m.w.eventually()
}

func (w *workload) pull(p fixtures.Pull) {
	start := time.Now()
	r, err := w.run([]string{"pull", registryHost + "/" + p.Ref, p.Platform}, 5*time.Minute)
	if err != nil {
		logChange("pull agent", "pull %s %s: agent: %v", p.Ref, p.Platform, err)
		agentBackoff()
		return
	}
	details := map[string]any{"ref": p.Ref, "platform": p.Platform, "result": r.Result, "stderr": r.Stderr, "epoch": r.Epoch}
	if !r.Killed {
		// A removal of the same image may legitimately pull the image out
		// from under a pull; nothing else should. Judged on every finished
		// pull, so the property is reached whether or not one fails.
		vanished := !r.ok() && strings.Contains(r.Result.Error, "no such file or directory")
		assert.Always(!vanished || w.rmiOverlapped(p.Digests, start),
			"a pull with no concurrent removal of its image never fails because a directory it was using vanished", details)
	}
	switch {
	case r.Killed:
		assert.Sometimes(true, "a pull is killed part-way", details)
	case r.ok():
		assert.Always(slices.Contains(p.Digests, r.Result.Digest),
			"a pull resolves a reference to an image the registry serves for it", details)
		assert.Sometimes(true, "a pull succeeds", details)
	default:
		assert.Sometimes(true, "a pull fails without being killed", details)
		logChange("pull failed", "pull %s %s failed: %s", p.Ref, p.Platform, r.Result.Error)
	}
}

// rmiOverlapped reports whether a removal of any of digests ran at any
// time since start.
func (w *workload) rmiOverlapped(digests []string, start time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range digests {
		if w.rmiActive[d] > 0 || w.rmiLastEnd[d].After(start) {
			return true
		}
	}
	return false
}

func (w *workload) rmi(digest string) {
	w.mu.Lock()
	w.rmiActive[digest]++
	w.mu.Unlock()
	var err error
	defer func() {
		w.mu.Lock()
		w.rmiActive[digest]--
		w.rmiLastEnd[digest] = time.Now()
		if err != nil {
			// A removal whose request timed out may still be running.
			w.rmiLastEnd[digest] = time.Now().Add(orphanWindow)
		}
		w.mu.Unlock()
	}()
	r, err := w.run([]string{"rmi", digest}, 5*time.Minute)
	if err != nil {
		logChange("rmi agent", "rmi %s: agent: %v", digest, err)
		agentBackoff()
		return
	}
	details := map[string]any{"digest": digest, "result": r.Result, "stderr": r.Stderr}
	switch {
	case r.Killed:
		assert.Sometimes(true, "an image removal is killed part-way", details)
	case r.Result.Refused:
		assert.Sometimes(true, "an image removal is refused because an instance names the image", details)
	case r.ok():
		assert.Sometimes(true, "an image is removed", details)
	case r.Result.NotFound:
	default:
		logChange("rmi failed", "rmi %s failed: %s", digest, r.Result.Error)
	}
}

func (w *workload) sweep() {
	r, err := w.run([]string{"sweep"}, 5*time.Minute)
	if err != nil {
		logChange("sweep agent", "sweep: agent: %v", err)
		agentBackoff()
		return
	}
	if r.ok() && len(r.Result.Removed) > 0 {
		assert.Sometimes(true, "a sweep removes the leftovers of an interrupted pull", map[string]any{"removed": r.Result.Removed})
	}
	if !r.ok() && !r.Killed {
		logChange("sweep failed", "sweep failed: %s", r.Result.Error)
	}
}

// logLimit bounds how often one kind of message is logged. A failure that
// repeats, such as every pull while the registry is partitioned or every
// operation while the storehost is down, would otherwise flood the run.
const logLimit = 5 * time.Second

type logState struct {
	last       time.Time
	suppressed int
}

var (
	logMu     sync.Mutex
	logStates = map[string]*logState{}
)

// logChange logs a message of a kind at most once per logLimit, and says how
// many it skipped in between.
func logChange(kind, format string, args ...any) {
	logMu.Lock()
	st := logStates[kind]
	if st == nil {
		st = &logState{}
		logStates[kind] = st
	}
	if time.Since(st.last) < logLimit {
		st.suppressed++
		logMu.Unlock()
		return
	}
	skipped := st.suppressed
	st.last, st.suppressed = time.Now(), 0
	logMu.Unlock()
	msg := fmt.Sprintf(format, args...)
	if skipped > 0 {
		msg += fmt.Sprintf(" (%d more of this kind not logged)", skipped)
	}
	log.Print(msg)
}

// agentBackoff holds a worker slot a moment after the agent could not be
// reached, so operations do not spin while the storehost is down.
func agentBackoff() { time.Sleep(500 * time.Millisecond) }

// orphanWindow is how long an operation whose request timed out is assumed
// to keep running: the agent does not stop a worker when the driver gives up
// on it, and a pull's own deadline is 10 minutes.
const orphanWindow = 10 * time.Minute

// evGate paces the eventually by time, not by how often the rule runs:
// at most one draw a second, so timelines last about 100 s on average and
// some much longer.
var evGate struct {
	sync.Mutex
	last time.Time
}

func eventuallyDue(tc hegel.TestCase) bool {
	evGate.Lock()
	if time.Since(evGate.last) < time.Second {
		evGate.Unlock()
		return false
	}
	evGate.last = time.Now()
	evGate.Unlock()
	return hegel.Draw(tc, hegel.WeightedBooleans(0.01))
}

func (w *workload) instanceOp(action, id, digest, status string) {
	epoch := w.currentEpoch()
	seq := w.seq.Add(1)
	h := w.history(id)
	var wr *instWrite
	w.mu.Lock()
	switch action {
	case "inst-delete":
		h.deletesPending++
		h.lastDeleteSent = time.Now()
	default:
		wr = &instWrite{seq: seq, sent: time.Now()}
		h.writes = append(h.writes, wr)
		if len(h.writes) > 64 {
			h.writes = h.writes[len(h.writes)-64:]
		}
	}
	w.mu.Unlock()

	args := []string{action, id}
	if action != "inst-delete" {
		args = append(args, digest, status, fmt.Sprint(seq))
	}
	r, err := w.run(args, 5*time.Minute)

	w.mu.Lock()
	defer w.mu.Unlock()
	if action == "inst-delete" {
		h.deletesPending--
		h.lastDeleteDone = time.Now()
		if err != nil {
			// The request gave up, not the worker: the delete may still
			// land, so treat it as running for a while yet.
			h.lastDeleteDone = time.Now().Add(orphanWindow)
		}
		return
	}
	if err != nil || r.Killed || !r.ok() || r.Epoch != epoch {
		// Unknown, failed, or in a store that has since been wiped.
		return
	}
	wr.acked = time.Now()
	if action == "inst-create" {
		h.createdAt, h.createdSent = wr.acked, wr.sent
	}
}
