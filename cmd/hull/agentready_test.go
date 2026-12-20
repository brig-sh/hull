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
	"testing"
	"time"
)

// The probe this replaced slept a full second after each failed attempt, so
// a guest that came up between two attempts was reported up to a second
// late. This pins the resolution to the fast dial gap.
func TestWaitAgentReadySeesTheAgentWithinTheDialGap(t *testing.T) {
	s := seedRunning(t, "ready1")
	upAt := time.Now().Add(300 * time.Millisecond)
	f := &pingFake{upAt: upAt}
	f.serve(t, s.InstanceAgentSocket("ready1"))

	at, ok := waitAgentReady(context.Background(), s.InstanceAgentSocket("ready1"), 10*time.Second)
	if !ok {
		t.Fatal("probe gave up on an agent that came up after 300ms")
	}
	if late := at.Sub(upAt); late < 0 || late > 150*time.Millisecond {
		t.Fatalf("agent up at %v, probe saw it %v later; want under 150ms", upAt.Format(time.StampMilli), late)
	}
}

func TestWaitAgentReadyGivesUpWithinBudget(t *testing.T) {
	s := seedRunning(t, "ready2")
	// No listener at all: the VMM never created its socket.
	began := time.Now()
	if _, ok := waitAgentReady(context.Background(), s.InstanceAgentSocket("ready2"), 300*time.Millisecond); ok {
		t.Fatal("probe reported an answer with nothing listening")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("probe overran its 300ms budget: took %v", took)
	}
}

func TestReadyProbeStopsPromptlyOnAHoldingBridge(t *testing.T) {
	s := seedRunning(t, "ready3")
	f := &pingFake{silent: true}
	f.serve(t, s.InstanceAgentSocket("ready3"))

	p := startReadyProbe(s, "ready3", time.Now())
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	if _, ok := p.stop(); ok {
		t.Fatal("a probe of a silent bridge reported an answer")
	}
	if took := time.Since(began); took > 100*time.Millisecond {
		t.Fatalf("stop waited %v for a ping in flight; want it closed at once", took)
	}
}

func TestReadyProbeRecordsReadyAt(t *testing.T) {
	s := seedRunning(t, "ready4")
	st, err := s.GetInstance("ready4")
	if err != nil {
		t.Fatal(err)
	}
	st.StartTime = time.Now()
	if err := s.SaveInstance(st); err != nil {
		t.Fatal(err)
	}
	f := &pingFake{upAt: st.StartTime.Add(100 * time.Millisecond)}
	f.serve(t, s.InstanceAgentSocket("ready4"))

	p := startReadyProbe(s, "ready4", st.StartTime)
	var saved int64
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if st, err := s.GetInstance("ready4"); err == nil && st.ReadyMs != 0 {
			saved = st.ReadyMs
			break
		}
	}
	ms, ok := p.stop()
	if !ok || saved == 0 {
		t.Fatalf("probe ok=%v, record ReadyMs %d; want both set", ok, saved)
	}
	if ms != saved {
		t.Fatalf("stop returned %d ms, the record holds %d", ms, saved)
	}
	if ms < 100 || ms > 250 {
		t.Fatalf("agent up 100ms after start, ReadyMs = %d; want 100-250", ms)
	}
}

// A probe answer that lands after the VM stopped must not write a running
// record back over the stopped one.
func TestRecordInstanceReadyLeavesAStoppedRecordAlone(t *testing.T) {
	s := seedRunning(t, "ready5")
	st, err := s.GetInstance("ready5")
	if err != nil {
		t.Fatal(err)
	}
	st.Status = "stopped"
	if err := s.SaveInstance(st); err != nil {
		t.Fatal(err)
	}
	recordInstanceReady(s, "ready5", 412)
	st, err = s.GetInstance("ready5")
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "stopped" || st.ReadyMs != 0 {
		t.Fatalf("record after a late answer: status %q, ReadyMs %d", st.Status, st.ReadyMs)
	}
}
