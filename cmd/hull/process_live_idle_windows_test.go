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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/brig-sh/hull/pkg/store"
)

// An image whose command would write a marker in the home and exit 3 stays
// up under --idle: the command never runs, hull exec works in the instance,
// and a stop ends it at once.
func TestLiveIdleWindows(t *testing.T) {
	liveSkip(t)
	ref := serveProbeImages(t, true, []string{`C:\probe\probe.exe`, `writeenv:USERPROFILE:\ran`, "exit:3"})
	storeDir := liveShortStore(t)
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--idle", "--name", "idle", ref)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "idle") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	time.Sleep(2 * time.Second)
	rec := liveWaitStatus(t, storeDir, "idle", "running", 5*time.Second)
	if rec.Init != initHull || !rec.Idle || rec.PID <= 0 || len(rec.CmdLine) != 0 {
		t.Fatalf("record: init %q, idle %v, pid %d, cmdLine %q; want hull's idle init running with no command",
			rec.Init, rec.Idle, rec.PID, rec.CmdLine)
	}
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(processHomeDir(s, "idle"), "ran")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the image's command left %s: %v", marker, err)
	}
	if log, err := os.ReadFile(rec.LogFile); err == nil && strings.Contains(string(log), "writeenv") {
		t.Errorf("the log holds the image's command's output:\n%s", log)
	}
	out, err = liveHull(t, storeDir, "exec", "idle", `C:\probe\probe.exe`, "appcontainer:")
	if err != nil || !strings.Contains(out, "appcontainer=true") {
		t.Fatalf("exec in the idle instance: %v\n%s", err, out)
	}

	start := time.Now()
	out, err = liveHull(t, storeDir, "stop", "idle")
	took := time.Since(start)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	t.Logf("stop took %v", took)
	if took > time.Second {
		t.Errorf("stop took %v, want under 1s", took)
	}
	rec = liveRecord(t, storeDir, "idle")
	if rec.Status != "stopped" || !rec.Idle || (rec.ExitCode != nil && *rec.ExitCode == 3) {
		t.Errorf("after the stop: status %s, idle %v, exit %v; want stopped, idle, not 3", rec.Status, rec.Idle,
			rec.ExitCode)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the image's command left %s after the stop: %v", marker, err)
	}
}

// A run with --idle and an --exec-host binary stays up under hull's init
// with no command, and the binary does not run. hull exec runs it in the
// AppContainer, and refuses it once the file at its path is no longer the
// one the run pinned. A stop ends the instance at once.
func TestLiveIdleExecHostWindows(t *testing.T) {
	liveSkip(t)
	storeDir := liveShortStore(t)
	tools := filepath.Join(t.TempDir(), "tools")
	if err := os.Mkdir(tools, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tools, "probe.exe")
	if err := os.WriteFile(bin, exe, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--idle", "--name", "idlehost",
		"--exec-host", bin)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "idlehost") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	time.Sleep(2 * time.Second)
	rec := liveWaitStatus(t, storeDir, "idlehost", "running", 5*time.Second)
	if rec.Init != initHull || !rec.Idle || rec.PID <= 0 || len(rec.CmdLine) != 0 ||
		!appcontainer.SamePath(rec.HostBinary, bin) || !strings.HasPrefix(rec.HostBinaryDigest, "sha256:") {
		t.Fatalf("record: init %q, idle %v, pid %d, cmdLine %q, host binary %q %q; want hull's idle init "+
			"running with no command and the pin", rec.Init, rec.Idle, rec.PID, rec.CmdLine, rec.HostBinary,
			rec.HostBinaryDigest)
	}
	out, err = liveHull(t, storeDir, "exec", "--env", liveProbeEnv+"=1", "idlehost", bin, "appcontainer:")
	if err != nil || !strings.Contains(out, "appcontainer=true") {
		t.Fatalf("exec of the bound binary: %v\n%s", err, out)
	}
	t.Logf("exec of the bound binary printed:\n%s", out)

	// A running image cannot be written, but its name can be moved: put
	// another file at the path.
	if err := os.Rename(bin, filepath.Join(tools, "old.exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, append(exe, 0), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err = liveHull(t, storeDir, "exec", "--env", liveProbeEnv+"=1", "idlehost", bin, "appcontainer:")
	if err == nil || !strings.Contains(out+err.Error(), "changed since the run recorded it") {
		t.Fatalf("exec after the binary was replaced: %v\n%s", err, out)
	}
	t.Logf("exec after the binary was replaced: refused: %v", err)

	start := time.Now()
	out, err = liveHull(t, storeDir, "stop", "idlehost")
	took := time.Since(start)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	t.Logf("stop took %v", took)
	if took > time.Second {
		t.Errorf("stop took %v, want under 1s", took)
	}
	if rec = liveRecord(t, storeDir, "idlehost"); rec.Status != "stopped" || !rec.Idle {
		t.Errorf("after the stop: status %s, idle %v; want stopped and idle", rec.Status, rec.Idle)
	}
}
