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
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// An --idle run hands the daemon hull's init with no command and the idle
// mark, and no argument of its own. A hull that cannot be the init refuses
// --idle, --init auto or not, rather than run the image's command.
func TestRunProcessIdleConfig(t *testing.T) {
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	machine, ok := elfMachines[runtime.GOARCH]
	if !ok {
		t.Skipf("no ELF machine for %s", runtime.GOARCH)
	}
	oldExe := initExecutable
	t.Cleanup(func() { initExecutable = oldExe })

	static := writeELF(t, t.TempDir(), machine, "", 0o755)
	initExecutable = func() (string, error) { return static, nil }
	for _, args := range [][]string{
		{"--isolation", "process", "--idle"},
		{"--isolation", "process", "--idle", "--init", "hull"},
	} {
		cfg := runConfigOf(t, f, args...)
		if cfg.Init == nil || cfg.Init.Mode != containerd.InitHull || !cfg.Init.Idle || cfg.Init.Binary != static {
			t.Errorf("%q: init %+v, want hull's idle init from %s", args, cfg.Init, static)
		}
		if len(cfg.Args) != 0 || cfg.ExecHost != nil {
			t.Errorf("%q: args %q, exec host %+v; want neither", args, cfg.Args, cfg.ExecHost)
		}
	}
	// Without --idle the image's command runs, under the same init.
	if cfg := runConfigOf(t, f, "--isolation", "process"); cfg.Init == nil || cfg.Init.Idle {
		t.Errorf("a run without --idle: init %+v, want it not idle", cfg.Init)
	}

	dynamic := writeELF(t, t.TempDir(), machine, "/lib/ld-linux.so", 0o755)
	initExecutable = func() (string, error) { return dynamic, nil }
	for _, mode := range []string{"auto", "hull"} {
		_, err := f.run(f.ns, "run", "-d", "--name", "idle-"+mode, "--isolation", "process", "--idle",
			"--init", mode, "--pull", "never", containerdtest.TaskImage)
		if err == nil || !strings.Contains(err.Error(), "--idle needs hull's init, which cannot run") ||
			!strings.Contains(err.Error(), dynamic) {
			t.Errorf("--idle --init %s with a dynamic hull: %v, want the init's reason", mode, err)
		}
	}
}

// An image whose command would print and exit 3 stays up under --idle: the
// command never runs, PID 1 is hull's init with no command, hull exec works,
// inspect says idle, and stop ends it at once.
func TestRunProcessIdleStaysUp(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)
	image := commandImage(t, f, "hull-test.invalid/exits:latest", nil,
		[]string{"sh", "-c", "echo idle-cmd-ran; touch /tmp/ran; exit 3"})

	out, err := f.run(f.ns, "run", "-d", "--name", "idle", "--isolation", "process", "--pull", "never",
		"--idle", image)
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "idle") })
	if err != nil || out != "idle\n" {
		t.Fatalf("run = %q, %v; want the name", out, err)
	}
	time.Sleep(2 * time.Second)
	rec := inspectProc(t, f, "idle")
	if rec.Status != "running" || rec.Init != "hull" || !rec.Idle {
		t.Fatalf("after 2 s: status %q, init %q, idle %v; want running under hull's idle init",
			rec.Status, rec.Init, rec.Idle)
	}
	// hull's init takes its command after "--": an idle one has none.
	stdout, _, err := f.runExec("", "idle", "--", "cat", "/proc/1/cmdline")
	argv := strings.Split(strings.TrimSuffix(stdout, "\x00"), "\x00")
	if err != nil || len(argv) < 2 || argv[0] != containerd.InitPath || argv[1] != "__init" ||
		slices.Contains(argv, "--") || slices.Contains(argv, "sh") {
		t.Errorf("PID 1's command line = %q, %v; want hull's init with no command", argv, err)
	}
	stdout, stderr, err := f.runExec("", "idle", "--", "sh", "-c", "test ! -e /tmp/ran && echo absent")
	if err != nil || stdout != "absent\n" {
		t.Errorf("exec in the idle instance: %q, %v\n%s; want the image's command not run", stdout, err, stderr)
	}
	if logs, err := f.run(f.ns, "logs", "idle"); err != nil || strings.Contains(logs, "idle-cmd-ran") {
		t.Errorf("logs = %q, %v; want nothing of the image's command", logs, err)
	}

	start := time.Now()
	out, err = f.run(f.ns, "stop", "idle")
	took := time.Since(start)
	if err != nil || out != "Instance idle stopped\n" {
		t.Errorf("stop = %q, %v", out, err)
	}
	if took >= time.Second {
		t.Errorf("stop took %v, want under 1 s", took)
	}
	t.Logf("stop took %v", took)
	// stop deletes the task, so the record keeps no exit status.
	rec = inspectProc(t, f, "idle")
	if rec.Status != "stopped" || !rec.Idle {
		t.Errorf("after the stop: status %q, idle %v; want stopped and idle", rec.Status, rec.Idle)
	}
}
