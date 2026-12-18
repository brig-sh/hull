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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// fileSHA256 returns the hex sha256 of the file at path.
func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// A static host binary runs inside busybox as --exec-host, under hull's
// init, from a read-only bind of the binary alone at the same path.
func TestRunProcessExecHost(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	useTestInit(t)
	exe := staticTestCopy(t, "hull-exechost-")

	_, err := f.run(f.ns, "run", "-d", "--name", "eh", "--isolation", "process", "--exec-host", exe,
		containerdtest.TaskImage, "--", probeCommandName)
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "eh") })
	if err != nil {
		t.Fatalf("run --exec-host: %v", err)
	}
	var out string
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err = f.run(f.ns, "logs", "eh")
		if err == nil && strings.Contains(out, "probe-ok") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("logs = %q, %v; want probe-ok from the host binary", out, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("the --exec-host binary printed:\n%s", out)
	rec := inspectProc(t, f, "eh")
	if rec.Source.Type != "host" || rec.Source.Path != exe || rec.Source.SHA256 != fileSHA256(t, exe) {
		t.Errorf("source = %+v, want the host binary %s and its sha256", rec.Source, exe)
	}
	if rec.Init != "hull" {
		t.Errorf("init = %q, want hull", rec.Init)
	}
}

// hull exec checks the binary against the digest the run recorded, and
// refuses one that changed.
func TestRunProcessExecHostPin(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	exe := staticTestCopy(t, "hull-exechost-")

	// The binary's own init idles as PID 1, which keeps the instance up.
	_, err := f.run(f.ns, "run", "-d", "--name", "pin", "--isolation", "process", "--init", "none",
		"--exec-host", exe, containerdtest.TaskImage, "--", "__init")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "pin") })
	if err != nil {
		t.Fatalf("run --exec-host: %v", err)
	}
	stdout, stderr, err := f.runExec("", "pin", "--", "true")
	if err != nil {
		t.Fatalf("exec with the binary unchanged: %v\n%s%s", err, stdout, stderr)
	}

	// The running binary cannot be written in place, so the byte goes on a
	// copy that replaces it at the same path.
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	next := exe + ".next"
	err = os.WriteFile(next, append(data, 0), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Rename(next, exe)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.runExec("", "pin", "--", "true")
	if !errors.Is(err, containerd.ErrExecHostChanged) || !strings.Contains(err.Error(), "changed since the run recorded it") {
		t.Fatalf("exec with the binary changed: %v, want it refused", err)
	}
	t.Logf("exec with the binary changed: refused: %v", err)
}

// The run refuses a binary that would show the instance hull's state, or
// that the instance could change through a share, and creates nothing.
func TestRunProcessExecHostRefusals(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	t.Setenv("HOME", t.TempDir())
	f := newInstanceFixture(t)
	inState := hostTool(t, filepath.Join(os.Getenv("XDG_STATE_HOME"), "hull", "bin"), "tool")
	inLogs := hostTool(t, filepath.Join(rootLogDir, "bin"), "tool")
	share := t.TempDir()
	inShare := hostTool(t, filepath.Join(share, "bin"), "tool")
	tools := t.TempDir()
	tool := hostTool(t, filepath.Join(tools, "bin"), "tool")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"store", []string{"--exec-host", inState}, "which holds hull's or containerd's state"},
		{"logs", []string{"--exec-host", inLogs}, "which holds hull's or containerd's state"},
		{"rw share", []string{"--shared-dir", share + ":/work", "--exec-host", inShare},
			"is under the read-write share"},
		{"rw share above", []string{"--shared-dir", t.TempDir() + ":" + tools, "--exec-host", tool},
			"would hold it"},
		{"exec-host-dir /tmp", []string{"--exec-host", tool, "--exec-host-dir", "/tmp"},
			"--exec-host-dir /tmp: it is or is under /tmp, a system directory"},
	} {
		argv := append([]string{"run", "-d", "--name", "refused", "--isolation", "process"}, tc.args...)
		_, err := f.run(f.ns, append(argv, containerdtest.TaskImage)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		} else {
			t.Logf("%s: refused: %v", tc.name, err)
		}
		_, err = f.run(f.ns, "inspect", "refused")
		if err == nil {
			t.Fatalf("%s: the refused run left an instance", tc.name)
		}
	}
	// The same share read-only takes the binary.
	cfg := runConfigOf(t, f, "--isolation", "process", "--shared-dir", share+":/work:ro", "--exec-host", inShare)
	if cfg.ExecHost == nil || cfg.ExecHost.Path != inShare {
		t.Errorf("exec host under a read-only share: %+v, want it taken", cfg.ExecHost)
	}
}

// The instance gets the --exec-host binary alone: a file beside it in its
// directory is not there. With --exec-host-dir it gets the directory, read
// only.
func TestRunProcessExecHostBindsTheBinaryAlone(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	exe := staticTestCopy(t, "hull-exechost-")
	dir := filepath.Dir(exe)
	sibling := filepath.Join(dir, "sibling")
	if err := os.WriteFile(sibling, []byte("beside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The binary's directory is a temporary one, which the real rules refuse
	// as under /tmp.
	openTempDirs(t)

	for _, tc := range []struct {
		name string
		args []string
		seen bool
	}{
		{"alone", nil, false},
		{"dir", []string{"--exec-host-dir", dir}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "eh-" + tc.name
			argv := append([]string{"run", "-d", "--name", name, "--isolation", "process", "--init", "none",
				"--exec-host", exe}, tc.args...)
			// The binary's own init idles as PID 1, which keeps the instance
			// up.
			_, err := f.run(f.ns, append(argv, containerdtest.TaskImage, "--", "__init")...)
			t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", name) })
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			stdout, stderr, err := f.runExec("", name, "--", "test", "-x", exe)
			if err != nil {
				t.Errorf("test -x %s: %v\n%s%s", exe, err, stdout, stderr)
			}
			stdout, stderr, err = f.runExec("", name, "--", "cat", sibling)
			if tc.seen != (err == nil) {
				t.Errorf("cat %s = %q, %v; want it there %v\n%s", sibling, stdout, err, tc.seen, stderr)
			}
			t.Logf("cat %s: %q, %v %s", sibling, stdout, err, stderr)
			stdout, stderr, err = f.runExec("", name, "--", "ls", "-a", dir)
			t.Logf("ls -a %s: %q, %v %s", dir, stdout, err, stderr)
			if tc.seen {
				_, stderr, err = f.runExec("", name, "--", "touch", filepath.Join(dir, "new"))
				if err == nil {
					t.Errorf("touch in --exec-host-dir %s succeeded, want it read-only", dir)
				}
				t.Logf("touch in %s: %v %s", dir, err, stderr)
			}
		})
	}
}
