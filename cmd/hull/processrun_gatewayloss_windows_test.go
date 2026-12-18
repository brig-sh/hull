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

//go:build windows

package main

import (
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/windows"
)

// A detached run checks the record and starts its command under the start
// lock. stopOnGatewayLoss records the loss under the same lock, so while a
// run holds it the record stays as the run left it, and once the run lets
// go the record says the gateway ended the member, which a run that has not
// started its command reads as a failed start (gatewayEndedStart).
func TestStopOnGatewayLossTakesTheStartLock(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "gwloss"
	if _, err := s.CreateInstance(id); err != nil {
		t.Fatal(err)
	}
	state := &store.InstanceState{ID: id, Isolation: isolation.Process, Status: store.StatusStarting,
		GatewaySocket: `C:\gw\gw.sock`}
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	job, err := createJob(jobObjectName(s.RootDir(), id), true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(job) }()

	unlock, err := lockProcessStart(s, id)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		stopOnGatewayLoss(s, id)
	}()
	select {
	case <-done:
		unlock()
		t.Fatal("stopOnGatewayLoss returned while the run held the start lock")
	case <-time.After(500 * time.Millisecond):
	}
	if cur, err := s.GetInstance(id); err != nil || cur.Status != store.StatusStarting {
		unlock()
		t.Fatalf("the record changed under the run's start lock: %+v, %v", cur, err)
	}
	unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopOnGatewayLoss never took the start lock")
	}
	cur, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if !gatewayEndedStart(cur) {
		t.Fatalf("the record after the loss is %+v, want stopped with status %d", cur, gatewayLostExit)
	}
	cur.StoppedByUser = true
	if gatewayEndedStart(cur) {
		t.Error("a stop reads as the gateway's loss")
	}
}
