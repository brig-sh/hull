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

package procinit

import (
	"testing"
	"time"
)

func TestInitExitCodeWindows(t *testing.T) {
	cmd := initCommand(t, "--", "cmd", "/c", "exit 7")
	if got := exitCode(t, cmd.Run()); got != 7 {
		t.Fatalf("status %d, want 7", got)
	}
}

func TestInitCommandNotFoundWindows(t *testing.T) {
	cmd := initCommand(t, "--", "hull-procinit-no-such-command")
	if got := exitCode(t, cmd.Run()); got != exitNotFound {
		t.Fatalf("status %d, want %d", got, exitNotFound)
	}
}

func TestInitHoldFDRefusedWindows(t *testing.T) {
	cmd := initCommand(t, "--hold-fd", "3", "--", "cmd", "/c", "exit 0")
	if got := exitCode(t, cmd.Run()); got != exitInitFailed {
		t.Fatalf("status %d, want %d", got, exitInitFailed)
	}
}

// Kill is TerminateProcess on Windows, which is how a job ends the init.
func TestInitIdleWindows(t *testing.T) {
	cmd := initCommand(t)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("idle init exited early: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("idle init still running 1 s after TerminateProcess")
	}
}
