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

//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

func TestProcStatState(t *testing.T) {
	for _, c := range []struct {
		name, line string
		want       byte
		bad        bool
	}{
		{"running", "42 (hvi) S 1 42 42 0 -1", 'S', false},
		{"stopped", "42 (hvi) T 1 42 42 0 -1", 'T', false},
		{"a name with spaces and parentheses", "42 (a (b) T c) R 1 42", 'R', false},
		{"a name that ends in a state letter", "42 (x) T) Z 1", 'Z', false},
		{"no parenthesis", "42 hvi T 1", 0, true},
		{"nothing after the name", "42 (hvi)", 0, true},
		{"no space after the name", "42 (hvi)T 1", 0, true},
		{"empty", "", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := procStatState(c.line)
			if (err != nil) != c.bad || got != c.want {
				t.Fatalf("procStatState(%q) = %q, %v; want %q, error %v", c.line, got, err, c.want, c.bad)
			}
		})
	}
}

// fakeProc writes the two files linuxVMM reads for pid under a process
// table of its own. An empty exe leaves the link out.
func fakeProc(t *testing.T, pid int, stat, exe string) {
	t.Helper()
	old := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = old })
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if stat != "" {
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if exe != "" {
		if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLinuxVMMStopped(t *testing.T) {
	for _, c := range []struct {
		name, stat string
		want, bad  bool
	}{
		{"sleeping", "7 (hvi) S 1", false, false},
		{"running", "7 (hvi) R 1", false, false},
		{"stopped", "7 (hvi) T 1", true, false},
		{"stopped by a tracer is not a pause", "7 (hvi) t 1", false, false},
		{"zombie", "7 (hvi) Z 1", false, true},
		{"dead", "7 (hvi) X 1", false, true},
		{"unreadable line", "7 hvi", false, true},
		{"no process", "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeProc(t, 7, c.stat, "")
			got, err := linuxVMM{}.stopped(7)
			if (err != nil) != c.bad || got != c.want {
				t.Fatalf("stopped = %v, %v; want %v, error %v", got, err, c.want, c.bad)
			}
		})
	}
}

func TestLinuxVMMIsVMM(t *testing.T) {
	hvi := &store.InstanceState{Backend: "hvi"}
	for _, c := range []struct {
		name, exe string
		state     *store.InstanceState
		want      bool
	}{
		{"the monitor", "/var/lib/brig/data/bin/hvi", hvi, true},
		{"the monitor of an install that was updated since", "/var/lib/brig/data/bin/hvi (deleted)", hvi, true},
		{"another program holds the pid", "/usr/bin/tail", hvi, false},
		{"a name that only contains the monitor's", "/usr/bin/hvi-notes", hvi, false},
		{"qemu carries its architecture", "/usr/bin/qemu-system-x86_64", &store.InstanceState{Backend: "qemu"}, true},
		{"qemu record, another program", "/usr/bin/hvi", &store.InstanceState{Backend: "qemu"}, false},
		{"no backend recorded, a live process", "/usr/bin/anything", &store.InstanceState{}, true},
		{"no process", "", hvi, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeProc(t, 7, "7 (x) S 1", c.exe)
			if got := (linuxVMM{}).isVMM(7, c.state); got != c.want {
				t.Fatalf("isVMM = %v, want %v", got, c.want)
			}
		})
	}
	if (linuxVMM{}).isVMM(0, hvi) {
		t.Fatal("pid 0 must never be a monitor")
	}
}

func TestSetPausedLinux(t *testing.T) {
	const quick = 50 * time.Millisecond
	t.Run("pause stops the monitor and resume continues it", func(t *testing.T) {
		proc := &fakeVMM{alive: true}
		if err := setPausedLinux(proc, hviRecord(false), true, quick); err != nil {
			t.Fatal(err)
		}
		if err := setPausedLinux(proc, hviRecord(false), false, quick); err != nil {
			t.Fatal(err)
		}
		want := []syscall.Signal{syscall.SIGSTOP, syscall.SIGCONT}
		if len(proc.signals) != 2 || proc.signals[0] != want[0] || proc.signals[1] != want[1] {
			t.Fatalf("signals %v, want %v", proc.signals, want)
		}
	})
	t.Run("the wanted state already holds: nothing is signalled", func(t *testing.T) {
		proc := &fakeVMM{alive: true, isStopped: true}
		if err := setPausedLinux(proc, hviRecord(false), true, quick); err != nil {
			t.Fatal(err)
		}
		proc.isStopped = false
		if err := setPausedLinux(proc, hviRecord(false), false, quick); err != nil {
			t.Fatal(err)
		}
		if len(proc.signals) != 0 {
			t.Fatalf("signals %v, want none", proc.signals)
		}
	})
	t.Run("an instance that does not run", func(t *testing.T) {
		proc := &fakeVMM{alive: true}
		for _, status := range []string{"stopped", store.StatusStarting, store.StatusUnreadable} {
			rec := hviRecord(false)
			rec.Status = status
			if err := setPausedLinux(proc, rec, true, quick); err == nil || !strings.Contains(err.Error(), "is not running") {
				t.Errorf("status %s: error %v", status, err)
			}
		}
		rec := hviRecord(false)
		rec.PID = 0
		if err := setPausedLinux(proc, rec, true, quick); err == nil {
			t.Error("a record with no pid was paused")
		}
		if len(proc.signals) != 0 {
			t.Fatalf("signals %v, want none", proc.signals)
		}
	})
	t.Run("another backend", func(t *testing.T) {
		proc := &fakeVMM{alive: true}
		rec := hviRecord(false)
		rec.Backend = "qemu"
		err := setPausedLinux(proc, rec, true, quick)
		var unsupported unsupportedError
		if !errors.As(err, &unsupported) || string(unsupported) != "backend_no_pause" {
			t.Fatalf("error %v, want backend_no_pause", err)
		}
		if len(proc.signals) != 0 {
			t.Fatalf("signals %v, want none", proc.signals)
		}
	})
	t.Run("the pid belongs to something else", func(t *testing.T) {
		proc := &fakeVMM{alive: true, stranger: true}
		if err := setPausedLinux(proc, hviRecord(false), true, quick); err == nil {
			t.Fatal("a stranger was paused")
		}
		if len(proc.signals) != 0 {
			t.Fatalf("signals %v, want none", proc.signals)
		}
	})
	t.Run("a monitor that does not stop", func(t *testing.T) {
		proc := &fakeVMM{alive: true, deaf: true}
		err := setPausedLinux(proc, hviRecord(false), true, quick)
		if err == nil || !strings.Contains(err.Error(), "pause not confirmed") || !strings.Contains(err.Error(), `"hull resume web"`) {
			t.Fatalf("error %v", err)
		}
	})
}

func TestWithPaused(t *testing.T) {
	rec := hviRecord(false)
	withPaused(&fakeVMM{alive: true, isStopped: true}, rec)
	if !rec.Paused {
		t.Error("a stopped monitor does not read as paused")
	}
	withPaused(&fakeVMM{alive: true}, rec)
	if rec.Paused {
		t.Error("a running monitor reads as paused")
	}
	stopped := hviRecord(false)
	stopped.Status = "stopped"
	withPaused(&fakeVMM{alive: true, isStopped: true}, stopped)
	if stopped.Paused {
		t.Error("an instance that does not run reads as paused")
	}
}
