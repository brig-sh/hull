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
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// skipLive skips t, unless HULL_TEST_REQUIRE_CONTAINERD is set and this test
// binary is static, as CI's static step builds it: that step exists to run
// the live tests of hull's init, --exec-host and user namespaces, which a
// -race binary cannot, so a skip there fails the test instead.
func skipLive(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("HULL_TEST_REQUIRE_CONTAINERD") != "" {
		if exe, err := os.Executable(); err == nil && staticLinuxELF(exe) == nil {
			t.Fatalf("HULL_TEST_REQUIRE_CONTAINERD is set and the test binary is static, so this test must run: "+
				format, args...)
		}
	}
	t.Skipf(format, args...)
}

// staticTestCopy copies this test binary into a directory of its own, mode
// 0755, and returns its path. The directory is outside t.TempDir, whose
// parent only the test's user can enter. It skips the test when the binary
// is not static, as one built with -race or cgo is: such a binary cannot
// run inside busybox.
func staticTestCopy(t *testing.T, prefix string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	err = staticLinuxBinary(exe, 0, 0, viewHost)
	if err != nil {
		t.Skipf("the test binary cannot run in a container (build it with CGO_ENABLED=0 and without -race): %v", err)
	}
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	err = os.Chmod(dir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	path := filepath.Join(dir, "hull.test")
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// useTestInit makes the runs of the test take a static copy of this test
// binary as hull's init. Its TestMain answers __init as hull's main does.
func useTestInit(t *testing.T) {
	t.Helper()
	path := staticTestCopy(t, "hull-init-")
	old := initExecutable
	initExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { initExecutable = old })
}

// noCommandImage records an image in f's namespace with busybox's layers
// and no Entrypoint or Cmd, and returns its name.
func noCommandImage(t *testing.T, f *instanceFixture) string {
	t.Helper()
	return commandImage(t, f, "hull-test.invalid/nocommand:latest", nil, nil)
}

// commandImage records an image called name in f's namespace with
// busybox's layers and the given Entrypoint and Cmd, and returns its name.
func commandImage(t *testing.T, f *instanceFixture, name string, entrypoint, cmd []string) string {
	t.Helper()
	ctx := containerdtest.Lease(context.Background(), t, f.c)
	img, err := f.c.Pull(ctx, containerdtest.TaskImage)
	if err != nil {
		t.Fatal(err)
	}
	cs := f.c.ContentStore()
	manifest, err := images.Manifest(ctx, cs, img.Target(), platforms.Default())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := img.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spec.Config.Entrypoint, spec.Config.Cmd = entrypoint, cmd
	manifest.Config = containerdtest.WriteBlob(ctx, t, cs, manifest.Config.MediaType, spec)
	manifest.MediaType = ocispec.MediaTypeImageManifest
	desc := containerdtest.WriteBlob(ctx, t, cs, ocispec.MediaTypeImageManifest, manifest)
	p := platforms.DefaultSpec()
	desc.Platform = &p
	containerdtest.CreateImage(ctx, t, f.c, name, desc)
	return name
}

// procInspect is what the process tests read back from hull inspect.
type procInspect struct {
	PID            int    `json:"pid"`
	Status         string `json:"status"`
	Init           string `json:"init"`
	Idle           bool   `json:"idle"`
	Userns         string `json:"userns"`
	UsernsFallback string `json:"usernsFallback"`
	Source         struct {
		Type   string `json:"type"`
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	} `json:"source"`
}

// inspectProc returns what hull inspect prints for the instance name.
func inspectProc(t *testing.T, f *instanceFixture, name string) procInspect {
	t.Helper()
	out, err := f.run(f.ns, "inspect", "--json", name)
	if err != nil {
		t.Fatalf("inspect %s: %v", name, err)
	}
	var rec procInspect
	err = json.Unmarshal([]byte(out), &rec)
	if err != nil {
		t.Fatalf("inspect %s printed %q: %v", name, out, err)
	}
	return rec
}

// zombiesUnder returns the processes below pid, pid excluded, that are
// zombies, as "<pid> <comm>".
func zombiesUnder(t *testing.T, pid int) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	type proc struct {
		ppid  int
		state string
		comm  string
	}
	procs := map[int]proc{}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may hold spaces and parentheses.
		s := string(stat)
		open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if open < 0 || end < open {
			continue
		}
		fields := strings.Fields(s[end+1:])
		if len(fields) < 2 {
			continue
		}
		ppid, _ := strconv.Atoi(fields[1])
		procs[n] = proc{ppid: ppid, state: fields[0], comm: s[open+1 : end]}
	}
	var zombies []string
	for n, p := range procs {
		for up, seen := p.ppid, 0; up > 0 && seen < 64; up, seen = procs[up].ppid, seen+1 {
			if up != pid {
				continue
			}
			if p.state == "Z" {
				zombies = append(zombies, strconv.Itoa(n)+" "+p.comm)
			}
			break
		}
	}
	return zombies
}

// A process run with no command, of an image that has none, stays up under
// hull's init, and hull exec works in it.
func TestRunProcessNoCommandStaysUp(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)
	image := noCommandImage(t, f)

	// Without an init, the run has nothing to run.
	_, err := f.run(f.ns, "run", "-d", "--name", "idle", "--isolation", "process", "--pull", "never",
		"--init", "none", image)
	if err == nil || !strings.Contains(err.Error(), "--init none needs a command") {
		t.Errorf("run --init none of an image with no command: %v, want it refused", err)
	}

	out, err := f.run(f.ns, "run", "-d", "--name", "idle", "--isolation", "process", "--pull", "never", image)
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "idle") })
	if err != nil || out != "idle\n" {
		t.Fatalf("run = %q, %v; want the name", out, err)
	}
	time.Sleep(2 * time.Second)
	rec := inspectProc(t, f, "idle")
	if rec.Status != "running" || rec.Init != "hull" {
		t.Errorf("after 2 s: status %q, init %q; want running under hull's init", rec.Status, rec.Init)
	}
	stdout, stderr, err := f.runExec("", "idle", "--", "true")
	if err != nil {
		t.Errorf("exec true: %v\n%s%s", err, stdout, stderr)
	}
	stdout, _, err = f.runExec("", "idle", "--", "cat", "/proc/1/cmdline")
	if err != nil || !strings.HasPrefix(stdout, "/dev/.hull-init\x00__init") {
		t.Errorf("PID 1's command line = %q, %v; want hull's init", stdout, err)
	}
}

// An exec'd command that leaves an orphan behind leaves no zombie under
// hull's init, which reaps what is reparented to it. Without the init,
// sleep as PID 1 reaps nothing, and the zombie stays.
func TestRunProcessInitReapsExecOrphans(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)

	for _, tc := range []struct {
		init    string
		zombies bool
	}{
		{"hull", false},
		{"none", true},
	} {
		t.Run(tc.init, func(t *testing.T) {
			name := "orphans-" + tc.init
			_, err := f.run(f.ns, "run", "-d", "--name", name, "--isolation", "process", "--init", tc.init,
				containerdtest.TaskImage, "sleep", "300")
			t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", name) })
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			stdout, stderr, err := f.runExec("", name, "--", "sh", "-c", "sleep 0.5 & exit 0")
			if err != nil {
				t.Fatalf("exec: %v\n%s%s", err, stdout, stderr)
			}
			time.Sleep(2 * time.Second)
			rec := inspectProc(t, f, name)
			if rec.PID <= 0 {
				t.Fatalf("inspect: pid %d", rec.PID)
			}
			zombies := zombiesUnder(t, rec.PID)
			if tc.zombies != (len(zombies) > 0) {
				t.Errorf("--init %s: zombies under the task %d: %q, want some %v", tc.init, rec.PID, zombies,
					tc.zombies)
			}
		})
	}
}

// Under hull's init, stop ends a command that would ignore SIGTERM as PID 1,
// and an idle init, well before the timeout's SIGKILL.
func TestStopProcessInitPrompt(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)
	image := noCommandImage(t, f)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"prompt-sleep", []string{containerdtest.TaskImage, "sleep", "300"}},
		{"prompt-idle", []string{"--pull", "never", image}},
	} {
		argv := append([]string{"run", "-d", "--name", tc.name, "--isolation", "process", "--init", "hull"},
			tc.args...)
		_, err := f.run(f.ns, argv...)
		t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", tc.name) })
		if err != nil {
			t.Fatalf("run %s: %v", tc.name, err)
		}
		start := time.Now()
		out, err := f.run(f.ns, "stop", tc.name)
		took := time.Since(start)
		if err != nil || out != "Instance "+tc.name+" stopped\n" {
			t.Errorf("stop %s = %q, %v", tc.name, out, err)
		}
		if took >= time.Second {
			t.Errorf("stop %s took %v, want under 1 s", tc.name, took)
		}
		t.Logf("stop %s took %v", tc.name, took)
	}
}

// A command hull's init cannot execute fails the run, as runc's start fails
// it without an init: the run exits with the init's reason, and no instance
// is left. A command it can execute runs as before.
func TestRunProcessInitExecFailureFailsRun(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)

	for _, tc := range []struct {
		name string
		cmd  []string
		want string
	}{
		{"not-found", []string{"hull-no-such-command"},
			"the command did not start: hull-no-such-command: command not found"},
		{"no-such-path", []string{"/nonexistent/tool"},
			"the command did not start: fork/exec /nonexistent/tool: no such file or directory"},
		{"not-executable", []string{"/etc/passwd"},
			"the command did not start: fork/exec /etc/passwd: permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"run", "-d", "--name", tc.name, "--isolation", "process",
				containerdtest.TaskImage}, tc.cmd...)
			out, err := f.run(f.ns, argv...)
			t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", tc.name) })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run %q = %q, %v; want it to fail with %q", tc.cmd, out, err, tc.want)
			}
			t.Logf("run %q failed: %v", tc.cmd, err)
			if _, ierr := f.run(f.ns, "inspect", tc.name); ierr == nil {
				t.Errorf("the failed run left instance %s", tc.name)
			}
		})
	}

	out, err := f.run(f.ns, "run", "-d", "--name", "execs", "--isolation", "process",
		containerdtest.TaskImage, "sleep", "300")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "execs") })
	if err != nil || out != "execs\n" {
		t.Fatalf("run sleep = %q, %v; want the name", out, err)
	}
	if rec := inspectProc(t, f, "execs"); rec.Status != "running" || rec.Init != "hull" {
		t.Errorf("status %q, init %q; want running under hull's init", rec.Status, rec.Init)
	}
}
