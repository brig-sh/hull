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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// processHandle opens a handle to pid that can be waited on and asked for
// its exit code.
func processHandle(t *testing.T, pid int) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	return h
}

// exitingProcess starts cmd.exe with an exit code and returns a handle to it.
// The process is not waited for, so its handle stays valid after it exits.
func exitingProcess(t *testing.T, code string) windows.Handle {
	t.Helper()
	c := exec.Command("cmd", "/c", "exit "+code)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Wait() })
	return processHandle(t, c.Process.Pid)
}

// A start that shows a sign of life returns at once, not after the window.
func TestWindowsAwaitStartReturnsOnASignOfLife(t *testing.T) {
	self, _ := os.Executable()
	pid, _ := startHelper(t, self, "sleep", nil, 0)
	h := processHandle(t, pid)

	window := 10 * time.Second
	begin := time.Now()
	if exited := awaitStart(h, func() bool { return true }, window); exited {
		t.Fatal("a running process was reported as exited")
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("awaitStart took %v with a sign of life, want a fraction of the %v window", took, window)
	}

	// With no sign of life the window is the bound, and the process is
	// taken to be running.
	window = 300 * time.Millisecond
	begin = time.Now()
	if exited := awaitStart(h, func() bool { return false }, window); exited {
		t.Fatal("a running process was reported as exited")
	}
	if took := time.Since(begin); took < window {
		t.Fatalf("awaitStart took %v with no sign of life, want at least the %v window", took, window)
	}
}

// An hvi that exits inside the window is reported, with the code it left:
// 0 is a guest that powered off, which the run treats as success, and any
// other code is hvi's own failure.
func TestWindowsAwaitStartReportsAnExitAndItsCode(t *testing.T) {
	for _, tc := range []struct {
		code    string
		wantErr string
	}{{"0", ""}, {"3", "hvi exited with code 3"}} {
		h := exitingProcess(t, tc.code)
		begin := time.Now()
		if exited := awaitStart(h, func() bool { return false }, 30*time.Second); !exited {
			t.Fatalf("exit %s: the exit was not seen", tc.code)
		}
		if took := time.Since(begin); took > 10*time.Second {
			t.Errorf("exit %s: awaitStart took %v, want the exit seen as it happened", tc.code, took)
		}
		err := exitError(h)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("exit 0: exitError = %v, want nil: a guest that powered off is a success", err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("exit %s: exitError = %v, want %q", tc.code, err, tc.wantErr)
		}
	}
}

func TestWindowsHviStartedSigns(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "console.log")
	sock := filepath.Join(dir, "agent.sock")
	argv := []string{"hvi.exe", "--agent-sock", sock}

	if hviStarted(argv, logFile) {
		t.Fatal("started with no log and no socket")
	}
	if err := os.WriteFile(logFile, []byte("error: unknown option\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hviStarted(argv, logFile) {
		t.Fatal("started on a log that shows a rejected command line")
	}
	if err := os.WriteFile(logFile, []byte("hvi 0.1\nlockdown: on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hviStarted(argv, logFile) {
		t.Fatal("not started with lockdown in the log")
	}
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !hviStarted(argv, logFile) {
		t.Fatal("not started with the agent socket in place")
	}
}
