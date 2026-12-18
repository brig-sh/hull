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
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// exitingImage serves an image whose cmd would print a marker, write one in
// the instance's home, and exit 3. sh is the host's, found on the PATH.
func exitingImage(t *testing.T) string {
	t.Helper()
	return serveProcessImages(t, false, processTestImage{
		OS: "darwin", Arch: runtime.GOARCH,
		Files:  map[string]string{"/bin/app": "#!/bin/sh\n"},
		Config: v1.Config{Cmd: []string{"sh", "-c", `echo idle-cmd-ran; : > "$HOME/ran"; exit 3`}},
	})
}

// An --idle run starts hull's init with no command: nothing of the image's
// entrypoint and cmd reaches sandbox-exec, and the record says idle.
func TestProcessRunIdleIgnoresTheImageCommand(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	exe := stubInitExecutable(t, "")
	ref := exitingImage(t)
	captureVersionStdout(t, func() {
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "idle", "--idle",
			ref); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	argv := fakeArgv(t, fake)
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance("idle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
		reap(state.PID, 5*time.Second)
	})
	i := slices.Index(argv, exe)
	if i < 0 || !slices.Equal(argv[i:], []string{exe, "__init"}) {
		t.Errorf("argv = %q, want it to end in %s __init with no command", argv, exe)
	}
	for _, a := range argv {
		if strings.Contains(a, "idle-cmd-ran") || a == "sh" {
			t.Errorf("argv = %q holds the image's command", argv)
		}
	}
	// The record's command line starts at sandbox-exec, the fake's argv after it.
	if state.Init != initHull || !state.Idle || len(state.CmdLine) == 0 || !slices.Equal(state.CmdLine[1:], argv) {
		t.Errorf("record init %q, idle %v, cmdLine %q; want hull's idle init and the argv", state.Init,
			state.Idle, state.CmdLine)
	}

	// Without --idle the image's command runs under the init, and the
	// record does not say idle.
	captureVersionStdout(t, func() {
		if err := os.Remove(filepath.Join(fake, "argv")); err != nil {
			t.Fatal(err)
		}
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "cmd", ref); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	argv = fakeArgv(t, fake)
	cmdState, err := s.GetInstance("cmd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmdState.ProcessGroup, syscall.SIGKILL)
		reap(cmdState.PID, 5*time.Second)
	})
	if cmdState.Idle || !slices.Contains(argv, "--") || !strings.Contains(argv[len(argv)-1], "idle-cmd-ran") {
		t.Errorf("a run without --idle: argv %q, idle %v; want the image's command", argv, cmdState.Idle)
	}
}

// An --idle run with an --exec-host binary records and pins the binary as a
// run that runs it does, opens its directory under the home, which the
// profile closes, and starts hull's init with no command: the binary is not
// in sandbox-exec's argv.
func TestProcessRunIdleExecHost(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	exe := stubInitExecutable(t, "")
	tools := homeTempDir(t)
	bin := filepath.Join(tools, "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho tool-ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	realBin, digest, err := hostBinaryDigest(bin)
	if err != nil {
		t.Fatal(err)
	}
	captureVersionStdout(t, func() {
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "idle-host",
			"--idle", "--exec-host", bin); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	argv := fakeArgv(t, fake)
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance("idle-host")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
		reap(state.PID, 5*time.Second)
	})
	i := slices.Index(argv, exe)
	if i < 0 || !slices.Equal(argv[i:], []string{exe, "__init"}) {
		t.Errorf("argv = %q, want it to end in %s __init with no command", argv, exe)
	}
	if slices.Contains(argv, realBin) {
		t.Errorf("argv = %q runs the --exec-host binary", argv)
	}
	if state.HostBinary != realBin || state.HostBinaryDigest != digest || !state.Idle || state.Init != initHull ||
		state.ImageDigest != "" {
		t.Errorf("record: host binary %q %q, idle %v, init %q, image %q; want %q %q, idle, hull's init, no image",
			state.HostBinary, state.HostBinaryDigest, state.Idle, state.Init, state.ImageDigest, realBin, digest)
	}
	profile, err := os.ReadFile(processProfilePath(s, state.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(profile), filepath.Dir(realBin)) {
		t.Errorf("the profile does not name the binary's directory %s:\n%s", filepath.Dir(realBin), profile)
	}
}

// --idle is refused without process isolation, with a command, with an
// init that is not hull's, and when hull cannot be the init: under a closed
// root, --init hull included, it gets the no-command refusal.
func TestProcessRunIdleRefusals(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	proc := []string{"run", "--isolation", "process", "--idle"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "--idle", "img"}, "--idle needs --isolation process"},
		{append(slices.Clone(proc), "img", "echo", "ran"),
			"--idle runs no command, and the run gives one after the image: echo ran"},
		{append(slices.Clone(proc), "--exec-host", "/usr/bin/true", "img"),
			"--idle runs no command, and the run gives the --exec-host binary arguments: img"},
		{append(slices.Clone(proc), "--init", "none", "img"), "--idle needs hull's init"},
		{append(slices.Clone(proc), "--init", "urunit", "img"), "--init urunit"},
	} {
		wantRefusedRun(t, storeDir, fake, tc.want, tc.args...)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	stubInitExecutable(t, filepath.Join(home, "bin"))
	ref := exitingImage(t)
	for _, mode := range []string{initAuto, initHull} {
		err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "idle-"+mode, "--idle",
			"--init", mode, ref)
		if err == nil || !strings.Contains(err.Error(), "the run has no command, so it needs hull's init") ||
			!strings.Contains(err.Error(), "which a process instance's sandbox closes") ||
			strings.Contains(err.Error(), "--init none") {
			t.Errorf("--idle --init %s under the home: %v, want the no-command closed-root refusal", mode, err)
		}
		if left := instancesLeft(t, storeDir); len(left) != 0 {
			t.Errorf("a refused run left instances %v", left)
		}
	}
	if _, err := os.Stat(filepath.Join(fake, "argv")); err == nil {
		t.Error("a refused run started sandbox-exec")
	}
}
