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

// The tests here run hull's init inside the real sandbox: liveStore points
// initExecutable at a copy of the test binary outside every closed root, and
// TestMain answers its __init.

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/pkg/store"
)

// liveIdle runs a detached instance called id of an image with no entrypoint
// or cmd, which only hull's init can run, and returns its store and record.
func liveIdle(t *testing.T, storeDir, id string) (*store.Store, *store.InstanceState) {
	t.Helper()
	ref := serveDarwinImage(t, map[string]string{"/bin/keep": "#!/bin/sh\n"}, nil, nil, "")
	s, state := liveRun(t, storeDir, id, ref)
	if state.Init != initHull || len(state.CmdLine) == 0 || state.CmdLine[len(state.CmdLine)-1] != "__init" {
		t.Fatalf("record init %q cmdLine %q; want hull's init with no command", state.Init, state.CmdLine)
	}
	return s, state
}

func TestLiveInitNoCommandStaysUp(t *testing.T) {
	storeDir := liveStore(t, true)
	s, state := liveIdle(t, storeDir, "idle")

	time.Sleep(2 * time.Second)
	if !hostproc.Alive(state.PID, state.ProcessStart) {
		t.Fatalf("the init %d is gone 2 s after the run", state.PID)
	}
	if row := psRow(t, s, state.ID); !strings.Contains(row, "running") {
		t.Errorf("ps row = %q, want running", row)
	}
	// true and false are found on the host PATH: the image sets none.
	for cmd, want := range map[string]int{"true": 0, "false": 1} {
		var stdout, stderr bytes.Buffer
		stdio := processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}
		status, err := processExec(s, state, []string{cmd}, "", "", false, nil, stdio)
		if err != nil || status != want {
			t.Errorf("exec %s: status %d, %v; want %d\n%s%s", cmd, status, err, want, stdout.String(), stderr.String())
		}
	}
	if !hostproc.Alive(state.PID, state.ProcessStart) {
		t.Errorf("the init %d is gone after the execs", state.PID)
	}
}

func TestLiveInitStopPrompt(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveIdle(t, storeDir, "prompt")

	start := time.Now()
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	if took := time.Since(start); took >= time.Second {
		t.Errorf("hull stop took %v, want under 1 s", took)
	}
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Errorf("the init %d survived the stop", state.PID)
	}
	got, err := s.GetInstance(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || got.PID != 0 {
		t.Errorf("record after the stop: status %q pid %d, want stopped, 0", got.Status, got.PID)
	}
}

func TestLiveInitExitStatus(t *testing.T) {
	storeDir := liveStore(t, false)
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, script string
		code       int
	}{
		{"seven", "exit 7", 7},
		// The init reports a command a signal killed as 128+n.
		{"termed", "kill -TERM $$", 128 + 15},
	} {
		t.Run(tc.id, func(t *testing.T) {
			out, err := liveHull(storeDir, "run", "--isolation", "process", "--name", tc.id,
				"--exec-host", "/bin/sh", "--", "-c", tc.script)
			want := "exited with status " + strconv.Itoa(tc.code)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("run = %v, want %q\n%s", err, want, out)
			}
			state, err := s.GetInstance(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			if state.Init != initHull || !slices.Contains(state.CmdLine, "__init") {
				t.Errorf("record init %q cmdLine %q; want hull's init", state.Init, state.CmdLine)
			}
			if state.ExitCode == nil || *state.ExitCode != tc.code {
				t.Errorf("record exitCode %v, want %d", state.ExitCode, tc.code)
			}
			_, _ = liveHull(storeDir, "rm", tc.id)
		})
	}
}

// Under hull's init the command runs in a group of its own. A child it left
// behind when it exited is in neither the run's group nor the init's tree,
// and the instance's sandbox mark still finds it.
func TestLiveInitOrphanFoundByTheMark(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "orphan",
		"--exec-host", "/bin/sh", "--", "-c", `sleep 300 >/dev/null 2>&1 & exit 0`)
	if state.Init != initHull {
		t.Fatalf("record init %q, want hull", state.Init)
	}
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Fatalf("the init did not exit within %v", liveWait)
	}
	var orphans []int
	waitFor(t, "the orphaned sleep", func() bool {
		orphans = processMembers(s, state)
		return len(orphans) == 1
	})
	orphanStart, err := hostproc.StartTime(orphans[0])
	if err != nil {
		t.Fatal(err)
	}
	if row := psRow(t, s, state.ID); !strings.Contains(row, "running") {
		t.Errorf("ps row = %q with an orphan left, want running", row)
	}
	if out, err := liveHull(storeDir, "rm", "--force", state.ID); err != nil {
		t.Fatalf("hull rm --force: %v\n%s", err, out)
	}
	if hostproc.Alive(orphans[0], orphanStart) {
		t.Errorf("the orphan %d survived rm --force", orphans[0])
	}
}
