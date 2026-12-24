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

//go:build darwin

package main

import (
	"context"
	"net"
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// Readiness probe timing. A guest boots in a few hundred milliseconds, so
// the probe dials every readyProbeGap for the first readyProbeFastFor and
// every readyProbeSlowGap after that. readyProbePerTry bounds one ping, for
// a bridge that holds a connection open before the guest agent listens.
// readyProbeBudget bounds the whole probe for an image without an agent.
//
// Variables so a test can drive the probe through its phases quickly.
var (
	readyProbeGap     = 20 * time.Millisecond
	readyProbeSlowGap = 500 * time.Millisecond
	readyProbeFastFor = 10 * time.Second
	readyProbePerTry  = 250 * time.Millisecond
	readyProbeBudget  = 2 * time.Minute
)

// waitAgentReady pings the guest agent at sockPath until it answers, and
// returns the time of the first answer. It returns false when budget runs
// out or ctx is canceled first.
func waitAgentReady(ctx context.Context, sockPath string, budget time.Duration) (time.Time, bool) {
	began := time.Now()
	deadline := began.Add(budget)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", sockPath); err == nil {
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			err = pingAgent(conn, readyProbePerTry)
			at := time.Now()
			stop()
			_ = conn.Close()
			if err == nil {
				return at, true
			}
		}
		gap := readyProbeGap
		if time.Since(began) > readyProbeFastFor {
			gap = readyProbeSlowGap
		}
		select {
		case <-ctx.Done():
		case <-time.After(gap):
		}
	}
	return time.Time{}, false
}

// readyProbe records when the guest agent of a running instance first
// answers. It runs beside the console attach of a foreground run.
type readyProbe struct {
	cancel context.CancelFunc
	done   chan struct{}
	ms     int64
	ok     bool
}

// startReadyProbe starts probing the agent of instance id and saves the
// milliseconds from start to its first answer as the record's ReadyMs.
// start is the record's StartTime as launchVMM took it, so the interval is
// on the monotonic clock.
func startReadyProbe(s *store.Store, id string, start time.Time) *readyProbe {
	ctx, cancel := context.WithCancel(context.Background())
	p := &readyProbe{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		at, ok := waitAgentReady(ctx, s.InstanceAgentSocket(id), readyProbeBudget)
		if !ok {
			return
		}
		p.ms, p.ok = at.Sub(start).Milliseconds(), true
		recordInstanceReady(s, id, p.ms)
	}()
	return p
}

// stop ends the probe and returns the boot time in milliseconds, if the
// agent answered. It waits for the probe to finish, so no save of the probe
// can land after the caller's own.
func (p *readyProbe) stop() (int64, bool) {
	if p == nil {
		return 0, false
	}
	p.cancel()
	<-p.done
	return p.ms, p.ok
}

// recordInstanceReady saves ms as the ReadyMs of instance id, while the
// record still says it is running.
func recordInstanceReady(s *store.Store, id string, ms int64) {
	state, err := s.GetInstance(id)
	if err != nil || state.Status != "running" {
		return
	}
	state.ReadyMs = ms
	if err := s.SaveInstance(state); err != nil {
		log.WithError(err).Debug("failed to record when the guest agent answered")
		return
	}
	log.Debugf("Instance %s: guest agent answered %d ms after the VMM spawn", id, ms)
}
