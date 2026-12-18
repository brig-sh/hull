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
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
)

// An image whose cmd would print a marker, write one and exit 3 stays up
// under --idle in the real sandbox: the cmd never runs, hull exec works in
// the instance, and a stop ends it at once.
func TestLiveIdleIgnoresTheImageCommand(t *testing.T) {
	storeDir := liveStore(t, false)
	ref := exitingImage(t)
	s, state := liveRun(t, storeDir, "idle", "--idle", ref)
	if state.Init != initHull || !state.Idle || state.CmdLine[len(state.CmdLine)-1] != "__init" {
		t.Fatalf("record init %q, idle %v, cmdLine %q; want hull's idle init", state.Init, state.Idle, state.CmdLine)
	}

	time.Sleep(2 * time.Second)
	if !hostproc.Alive(state.PID, state.ProcessStart) {
		t.Fatalf("the init %d is gone 2 s after the run", state.PID)
	}
	if row := psRow(t, s, state.ID); !strings.Contains(row, "running") {
		t.Errorf("ps row = %q, want running", row)
	}
	home := processHomeDir(s, state.ID)
	if _, err := os.Stat(filepath.Join(home, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the image's cmd left %s/ran: %v", home, err)
	}
	if log, err := os.ReadFile(state.LogFile); err != nil || strings.Contains(string(log), "idle-cmd-ran") {
		t.Errorf("log = %q, %v; want nothing of the image's cmd", log, err)
	}
	var stdout, stderr bytes.Buffer
	stdio := processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}
	status, err := processExec(s, state, []string{"sh", "-c", `echo exec-ok; test ! -e "$HOME/ran"`}, "", "",
		false, nil, stdio)
	if err != nil || status != 0 || stdout.String() != "exec-ok\n" {
		t.Errorf("exec: status %d, %v; want 0 and exec-ok\n%s%s", status, err, stdout.String(), stderr.String())
	}

	start := time.Now()
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	took := time.Since(start)
	t.Logf("stop took %v", took)
	if took >= time.Second {
		t.Errorf("hull stop took %v, want under 1 s", took)
	}
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Errorf("the init %d survived the stop", state.PID)
	}
	got, err := s.GetInstance(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || got.PID != 0 || !got.Idle || (got.ExitCode != nil && *got.ExitCode == 3) {
		t.Errorf("record after the stop: status %q pid %d idle %v exit %v; want stopped, 0, idle, not 3",
			got.Status, got.PID, got.Idle, got.ExitCode)
	}
}

// A run with --idle and an --exec-host binary under the home, which the
// sandbox closes, stays up under hull's init with no command. hull exec runs
// the binary from its directory, which the run opened for read, and refuses
// it once the file at its path is no longer the one the run pinned. A stop
// ends the instance at once.
func TestLiveIdleExecHost(t *testing.T) {
	storeDir := liveStore(t, false)
	tools := homeTempDir(t)
	bin := filepath.Join(tools, "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho hostbin-ok \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, state := liveRun(t, storeDir, "idlehost", "--idle", "--exec-host", bin)
	realBin := realOf(t, bin)
	if state.Init != initHull || !state.Idle || state.CmdLine[len(state.CmdLine)-1] != "__init" ||
		state.HostBinary != realBin || !strings.HasPrefix(state.HostBinaryDigest, "sha256:") {
		t.Fatalf("record init %q, idle %v, cmdLine %q, host binary %q %q; want hull's idle init and the pin",
			state.Init, state.Idle, state.CmdLine, state.HostBinary, state.HostBinaryDigest)
	}

	time.Sleep(2 * time.Second)
	if !hostproc.Alive(state.PID, state.ProcessStart) {
		t.Fatalf("the init %d is gone 2 s after the run", state.PID)
	}
	if row := psRow(t, s, state.ID); !strings.Contains(row, "running") {
		t.Errorf("ps row = %q, want running", row)
	}
	exec := func(argv ...string) (int, string, error) {
		var stdout, stderr bytes.Buffer
		stdio := processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}
		status, err := processExec(s, state, argv, "", "", false, nil, stdio)
		return status, stdout.String() + stderr.String(), err
	}
	status, out, err := exec(bin, "one")
	if err != nil || status != 0 || out != "hostbin-ok one\n" {
		t.Fatalf("exec %s: status %d, %v, %q; want 0 and hostbin-ok one", bin, status, err, out)
	}
	t.Logf("exec of the bound binary printed %q", out)

	next := bin + ".next"
	if err := os.WriteFile(next, []byte("#!/bin/sh\necho replaced\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, bin); err != nil {
		t.Fatal(err)
	}
	status, out, err = exec(bin, "two")
	if err == nil || !strings.Contains(err.Error(), "changed since the run recorded it") || strings.Contains(out, "replaced") {
		t.Fatalf("exec after the binary was replaced: status %d, %v, %q; want the pin refusal", status, err, out)
	}
	t.Logf("exec after the binary was replaced: refused: %v", err)

	start := time.Now()
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	took := time.Since(start)
	t.Logf("stop took %v", took)
	if took >= time.Second {
		t.Errorf("hull stop took %v, want under 1 s", took)
	}
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Errorf("the init %d survived the stop", state.PID)
	}
}
