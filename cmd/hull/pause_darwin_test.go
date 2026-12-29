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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/pkg/store"
)

// A real child: stopped, read back, continued, and killed while stopped.
func TestPauseAndResumeARealProcess(t *testing.T) {
	pid, done := startFakeVMM(t)
	s := storeWithInstance(t, "web", &store.InstanceState{
		ID: "web", Status: "running", PID: pid, Backend: "hvi",
	})
	for _, pause := range []bool{true, false, true} {
		if err := setPaused(s, darwinVMM{}, "web", pause, pauseConfirmTimeout); err != nil {
			t.Fatalf("pause=%v: %v", pause, err)
		}
		stopped, err := darwinVMM{}.stopped(pid)
		if err != nil || stopped != pause {
			t.Fatalf("pause=%v: stopped=%v err=%v", pause, stopped, err)
		}
	}
	if err := removeInstanceIn(s, "web", true); err != nil {
		t.Fatalf("rm --force: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped process was not killed")
	}
}

// useFakeVMM puts an instance with a stopped VMM behind a fake process.
func useFakeVMM(t *testing.T, recorded bool) (*store.Store, *fakeVMM) {
	t.Helper()
	proc := &fakeVMM{alive: true, isStopped: true}
	prev := hostVMM
	hostVMM = proc
	t.Cleanup(func() { hostVMM = prev })
	return pauseStore(t, hviRecord(recorded)), proc
}

func TestStopAndForceRemoveOfAPausedInstanceOnlyKill(t *testing.T) {
	for name, end := range map[string]func(*store.Store) error{
		"stop":       func(s *store.Store) error { return stopInstanceIn(s, "web", 30) },
		"rm --force": func(s *store.Store) error { return removeInstanceIn(s, "web", true) },
	} {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s recorded=%v", name, recorded), func(t *testing.T) {
				s, proc := useFakeVMM(t, recorded)
				if err := end(s); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(proc.signals, []syscall.Signal{syscall.SIGKILL}) {
					t.Fatalf("signals %v, want only SIGKILL", proc.signals)
				}
				if state, err := s.GetInstance("web"); err == nil && (state.Status != "stopped" || state.Paused) {
					t.Fatalf("record status %q paused %v", state.Status, state.Paused)
				}
			})
		}
	}
}

func TestExecAndCheckpointRefuseAPausedInstance(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprintf("recorded=%v", recorded), func(t *testing.T) {
			execAndCheckpointRefuse(t, recorded)
		})
	}
}

func execAndCheckpointRefuse(t *testing.T, recorded bool) {
	t.Helper()
	s, proc := useFakeVMM(t, recorded)
	// A store carrying the marker is taken as mounted already, so opening it
	// creates no disk image.
	if err := os.WriteFile(filepath.Join(s.RootDir(), storeMarkerName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, execErr := execCapture(s, "web", []string{"true"}, nil, "", time.Second)
	_, _, jobErr := agentExecCapture(s, "web", []string{"true"}, nil, time.Second)
	errs := map[string]error{"compose exec": execErr, "one-shot": jobErr}
	for name, command := range map[string]*cli.Command{"exec": execCommand(), "checkpoint": checkpointCommand()} {
		app := &cli.Command{
			Name:     "hull",
			Flags:    []cli.Flag{&cli.StringFlag{Name: "store-dir"}},
			Commands: []*cli.Command{command},
		}
		args := []string{"hull", "--store-dir", s.RootDir(), name, "web"}
		if name == "exec" {
			args = append(args, "true")
		}
		errs[name] = app.Run(context.Background(), args)
	}
	for name, err := range errs {
		if err == nil || err.Error() != "instance is paused: resume it first" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(proc.signals) != 0 {
		t.Errorf("signals %v", proc.signals)
	}
}
