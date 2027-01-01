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
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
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

// fakeProc writes the files linuxVMM reads for pid under a process table of
// its own. An empty exe leaves the link out, and exe "unreadable" puts a
// plain file there, which fails the read the way a link the caller may not
// read does: with an error that is not "no such file". An empty cmdline
// leaves that file out.
func fakeProc(t *testing.T, pid int, stat, exe, cmdline string) {
	t.Helper()
	old := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = old })
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if stat != "" {
		write("stat", stat)
	}
	switch cmdline {
	case "":
	case "unreadable":
		// A directory fails the read with an error that is not "no such
		// file", as a file the caller may not read does.
		if err := os.Mkdir(filepath.Join(dir, "cmdline"), 0o755); err != nil {
			t.Fatal(err)
		}
	default:
		write("cmdline", cmdline)
	}
	switch exe {
	case "":
	case "unreadable":
		write("exe", "")
	default:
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
			fakeProc(t, 7, c.stat, "", "")
			got, err := linuxVMM{}.stopped(7)
			if (err != nil) != c.bad || got != c.want {
				t.Fatalf("stopped = %v, %v; want %v, error %v", got, err, c.want, c.bad)
			}
		})
	}
}

func TestLinuxVMMIsVMM(t *testing.T) {
	of := func(backend string) *store.InstanceState { return &store.InstanceState{Backend: backend} }
	hvi := of("hvi")
	for _, c := range []struct {
		name, exe, cmdline string
		state              *store.InstanceState
		want               bool
	}{
		{"the monitor", "/var/lib/brig/data/bin/hvi", "", hvi, true},
		{"the monitor of an install that was updated since", "/var/lib/brig/data/bin/hvi (deleted)", "", hvi, true},
		{"another program holds the pid", "/usr/bin/tail", "", hvi, false},
		{"a name that only contains the monitor's", "/usr/bin/hvi-notes", "", hvi, false},
		{"the monitor is a symlink to a file of another name", "/opt/hvi/hvi-1.2.3", "/usr/local/bin/hvi\x00boot\x00", hvi, true},
		{"another program holds the pid, by both names", "/usr/bin/tail", "tail\x00-f\x00hvi\x00", hvi, false},
		{"qemu carries its architecture", "/usr/bin/qemu-system-x86_64", "", of("qemu"), true},
		{"qemu record, another program", "/usr/bin/hvi", "", of("qemu"), false},
		{"hvt runs solo5-hvt", "/usr/bin/solo5-hvt", "", of("hvt"), true},
		{"hvt record, a program named like the backend", "/usr/bin/hvt", "", of("hvt"), false},
		{"spt runs solo5-spt", "/usr/bin/solo5-spt", "", of("spt"), true},
		{"hyperlight-unikraft runs hluk", "/usr/bin/hluk", "", of("hyperlight-unikraft"), true},
		{"firecracker", "/usr/bin/firecracker", "", of("firecracker"), true},
		{"cloud-hypervisor", "/usr/bin/cloud-hypervisor", "", of("cloud-hypervisor"), true},
		{"no backend recorded, a live process", "/usr/bin/anything", "", of(""), true},
		{"a backend hull does not know, a live process", "/usr/bin/anything", "", of("other"), true},
		{"no record, a live process", "/usr/bin/anything", "", nil, true},
		{"no process", "", "", hvi, false},
		{"exe unreadable, the first argument is the monitor", "unreadable", "/var/lib/brig/data/bin/hvi\x00boot\x00--cpus\x004\x00", hvi, true},
		{"exe unreadable, the first argument is another program", "unreadable", "/usr/bin/tail\x00-f\x00hvi\x00", hvi, false},
		{"exe unreadable, no arguments left", "unreadable", "\x00", hvi, false},
		{"exe unreadable and the process went before its arguments were read", "unreadable", "", hvi, false},
		{"neither exe nor the arguments can be read", "unreadable", "unreadable", hvi, true},
		{"a bare qemu prefix is no program", "/usr/bin/qemu-system-", "", of("qemu"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeProc(t, 7, "7 (x) S 1", c.exe, c.cmdline)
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

func TestPositivelyPaused(t *testing.T) {
	for _, c := range []struct {
		name string
		proc fakeVMM
		rec  *store.InstanceState
		want bool
	}{
		{"stopped", fakeVMM{alive: true, isStopped: true}, hviRecord(false), true},
		{"running", fakeVMM{alive: true}, hviRecord(false), false},
		{"state cannot be read", fakeVMM{alive: true, readErr: errors.New("permission denied")}, hviRecord(false), false},
		{"another program", fakeVMM{alive: true, stranger: true, isStopped: true}, hviRecord(false), false},
		{"instance not running", fakeVMM{alive: true, isStopped: true}, &store.InstanceState{ID: "web", Status: "stopped", PID: fakePID}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := positivelyPaused(&c.proc, c.rec); got != c.want {
				t.Fatalf("positivelyPaused = %v, want %v", got, c.want)
			}
		})
	}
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

// TestPausedInstanceCommandsAgainstDaemon: ps, inspect, exec and stop each
// read the monitor's state. The task here is not paused: the process view is
// replaced by one that reads as stopped, so the test needs no signal.
func TestPausedInstanceCommandsAgainstDaemon(t *testing.T) {
	f := newInstanceFixture(t)
	ctx := context.Background()
	containerdtest.StartTask(ctx, t, f.c, "vm", "sleep", "300")

	old := hostVMM
	hostVMM = &fakeVMM{alive: true, isStopped: true}
	t.Cleanup(func() { hostVMM = old })

	table, err := f.run(f.ns, "ps")
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	if row := psRow(table, "vm"); len(row) < 2 || row[1] != "paused" {
		t.Errorf("ps row = %q, want status paused", row)
	}

	out, err := f.run(f.ns, "inspect", "vm")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	var state store.InstanceState
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		t.Fatalf("inspect printed %q: %v", out, err)
	}
	if state.Status != "running" || !state.Paused {
		t.Errorf("inspect = status %q paused %v, want running and paused", state.Status, state.Paused)
	}

	// The task has no backend label, so hull cannot resume it and the
	// refusal names the signal that does.
	_, err = f.run(f.ns, "exec", "vm", "true")
	if err == nil || !strings.Contains(err.Error(), "kill -CONT") {
		t.Errorf("exec: error = %v, want the refusal of a stopped monitor", err)
	}

	// sleep ignores SIGTERM as the container's first process. A stop that
	// waited for it would take the whole timeout.
	start := time.Now()
	out, err = f.run(f.ns, "stop", "-t", "120", "vm")
	if err != nil || out != "Instance vm stopped\n" {
		t.Errorf("stop = %q, %v", out, err)
	}
	if took := time.Since(start); took > 60*time.Second {
		t.Errorf("stop of a paused instance took %s: it waited for a graceful end", took)
	}

	// A monitor whose state cannot be read may be running, so it keeps its
	// graceful end: the stop waits for the whole timeout.
	containerdtest.StartTask(ctx, t, f.c, "hidden", "sleep", "300")
	hostVMM = &fakeVMM{alive: true, readErr: errors.New("permission denied")}
	start = time.Now()
	out, err = f.run(f.ns, "stop", "-t", "3", "hidden")
	if err != nil || out != "Instance hidden stopped\n" {
		t.Errorf("stop = %q, %v", out, err)
	}
	if took := time.Since(start); took < 3*time.Second {
		t.Errorf("stop of an instance whose state cannot be read took %s, want the timeout of 3s first", took)
	}
}
