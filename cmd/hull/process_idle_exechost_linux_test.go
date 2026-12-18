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
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// An --idle run with an --exec-host binary hands the daemon the binary, or
// its --exec-host-dir directory, to bind and pin, hull's idle init, and no
// argument: the binary runs only through hull exec.
func TestRunProcessIdleExecHostConfig(t *testing.T) {
	privateStateDirs(t)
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
	openTempDirs(t)
	dir := realDir(t.TempDir())
	tool := hostTool(t, filepath.Join(dir, "bin"), "tool")

	for _, tc := range []struct {
		name string
		args []string
		dir  string
	}{
		{"alone", nil, ""},
		{"dir", []string{"--exec-host-dir", dir}, dir},
	} {
		args := append([]string{"--isolation", "process", "--idle", "--exec-host", tool}, tc.args...)
		cfg := runConfigOf(t, f, args...)
		if cfg.ExecHost == nil || cfg.ExecHost.Path != tool || cfg.ExecHost.Dir != tc.dir ||
			cfg.ExecHost.Digest != "sha256:"+fileSHA256(t, tool) {
			t.Errorf("%s: exec host %+v, want %s in %q with its digest", tc.name, cfg.ExecHost, tool, tc.dir)
		}
		if cfg.Init == nil || cfg.Init.Mode != containerd.InitHull || !cfg.Init.Idle || len(cfg.Args) != 0 {
			t.Errorf("%s: init %+v, args %q; want hull's idle init and no argument", tc.name, cfg.Init, cfg.Args)
		}
	}
}

// A run with --idle and an --exec-host binary stays up under hull's init
// with no command. hull exec runs the binary, bound read-only alone or with
// its --exec-host-dir directory, and refuses it once the file at its path is
// no longer the one the run pinned. A stop ends the instance at once.
func TestRunProcessIdleExecHost(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)

	for _, tc := range []struct {
		name string
		dir  bool
	}{
		{"alone", false},
		{"dir", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := staticTestCopy(t, "hull-idlehost-")
			name := "idlehost-" + tc.name
			argv := []string{"run", "-d", "--name", name, "--isolation", "process", "--idle", "--exec-host", exe}
			if tc.dir {
				// The binary's directory is a temporary one, which the real
				// rules refuse as under /tmp.
				openTempDirs(t)
				argv = append(argv, "--exec-host-dir", filepath.Dir(exe))
			}
			out, err := f.run(f.ns, append(argv, containerdtest.TaskImage)...)
			t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", name) })
			if err != nil || out != name+"\n" {
				t.Fatalf("run = %q, %v; want the name", out, err)
			}
			time.Sleep(2 * time.Second)
			rec := inspectProc(t, f, name)
			if rec.Status != "running" || rec.Init != "hull" || !rec.Idle {
				t.Fatalf("after 2 s: status %q, init %q, idle %v; want running under hull's idle init",
					rec.Status, rec.Init, rec.Idle)
			}
			if rec.Source.Type != "host" || rec.Source.Path != exe || rec.Source.SHA256 != fileSHA256(t, exe) {
				t.Errorf("source = %+v, want the host binary %s and its sha256", rec.Source, exe)
			}
			stdout, _, err := f.runExec("", name, "--", "cat", "/proc/1/cmdline")
			pid1 := strings.Split(strings.TrimSuffix(stdout, "\x00"), "\x00")
			if err != nil || len(pid1) < 2 || pid1[0] != containerd.InitPath || pid1[1] != "__init" ||
				slices.Contains(pid1, "--") || slices.Contains(pid1, exe) {
				t.Errorf("PID 1's command line = %q, %v; want hull's init with no command", pid1, err)
			}
			stdout, stderr, err := f.runExec("", name, "--", exe, probeCommandName)
			if err != nil || !strings.Contains(stdout, "probe-ok") {
				t.Fatalf("exec %s: %q, %v\n%s; want probe-ok", exe, stdout, err, stderr)
			}
			t.Logf("exec of the bound binary printed:\n%s", stdout)
			_, stderr, err = f.runExec("", name, "--", "touch", exe)
			if err == nil {
				t.Errorf("touch %s in the instance succeeded, want the bind read-only", exe)
			}
			t.Logf("touch %s: %v %s", exe, err, stderr)

			// The running binary cannot be written in place, so the byte
			// goes on a copy that replaces it at the same path.
			data, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			next := exe + ".next"
			if err := os.WriteFile(next, append(data, 0), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, exe); err != nil {
				t.Fatal(err)
			}
			_, _, err = f.runExec("", name, "--", exe, probeCommandName)
			if !errors.Is(err, containerd.ErrExecHostChanged) {
				t.Fatalf("exec with the binary replaced: %v, want it refused", err)
			}
			t.Logf("exec with the binary replaced: refused: %v", err)

			start := time.Now()
			out, err = f.run(f.ns, "stop", name)
			took := time.Since(start)
			if err != nil || out != "Instance "+name+" stopped\n" {
				t.Errorf("stop = %q, %v", out, err)
			}
			t.Logf("stop took %v", took)
			if took >= time.Second {
				t.Errorf("stop took %v, want under 1 s", took)
			}
		})
	}
}
