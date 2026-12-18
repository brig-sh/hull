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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/internal/seatbelt"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/unix"
)

// startTimeOf is pid's start time, which the test needs to record a process
// instance the way the run does.
func startTimeOf(t *testing.T, pid int) string {
	t.Helper()
	start, err := hostproc.StartTime(pid)
	if err != nil {
		t.Fatalf("start time of %d: %v", pid, err)
	}
	return start
}

// liveProcessInstance records a running process instance whose process is a
// sleep the test owns.
func liveProcessInstance(t *testing.T, id string) (*store.Store, *store.InstanceState, <-chan struct{}) {
	t.Helper()
	pid, done := startProcess(t, "/bin/sleep", "30")
	state := &store.InstanceState{
		ID: id, Status: "running", Isolation: isolation.Process,
		PID: pid, ProcessStart: startTimeOf(t, pid), StartTime: time.Now(),
	}
	return storeWithInstance(t, id, state), state, done
}

// requireSandboxExec skips a test that needs the real sandbox-exec when it
// cannot run here: inside another sandbox, or when HULL_TEST_NO_SANDBOX says
// so.
func requireSandboxExec(t *testing.T) {
	t.Helper()
	if os.Getenv("HULL_TEST_NO_SANDBOX") != "" {
		t.Skip("HULL_TEST_NO_SANDBOX is set")
	}
	out, err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		t.Skipf("sandbox-exec cannot run here: %v %s", err, out)
	}
}

// markInstance gives instance id of s what a run gives it before its process
// starts: a token, the marker that names, and a profile.sb that closes the
// store and lets the marker be read. It saves the token in state, when state
// is given, and returns it with the profile's path. It skips without a
// sandbox-exec that runs.
func markInstance(t *testing.T, s *store.Store, id string, state *store.InstanceState) (token, profile string) {
	t.Helper()
	requireSandboxExec(t)
	if err := os.MkdirAll(s.InstanceDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := newProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	dir, root := realOr(s.InstanceDir(id)), realOr(s.RootDir())
	marker := processMarkerPath(dir, token)
	if err := writeMarker(marker); err != nil {
		t.Fatal(err)
	}
	text, err := seatbelt.Profile(seatbelt.Policy{Private: []string{root}, InstanceDir: dir, Marker: marker})
	if err != nil {
		t.Fatal(err)
	}
	profile = processProfilePath(s, id)
	if err := os.WriteFile(profile, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if state != nil {
		state.ProcessToken = token
		if err := s.SaveInstance(state); err != nil {
			t.Fatal(err)
		}
	}
	return token, profile
}

// sandboxed returns c with its command run under sandbox-exec -f profile.
func sandboxed(c *exec.Cmd, profile string) *exec.Cmd {
	c.Args = append([]string{"/usr/bin/sandbox-exec", "-f", profile}, c.Args...)
	c.Path = c.Args[0]
	return c
}

// deadPid is the pid and start of a process that has exited.
func deadPid(t *testing.T) (int, string) {
	t.Helper()
	c := exec.Command("/bin/sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	start := startTimeOf(t, c.Process.Pid)
	_ = c.Process.Kill()
	_ = c.Wait()
	return c.Process.Pid, start
}

// childrenOf lists the live children of pid with their start times.
func childrenOf(t *testing.T, pid int) map[int]string {
	t.Helper()
	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	for p, e := range table {
		if e.PPID == pid {
			out[p] = e.Start
		}
	}
	return out
}

func TestInstanceAliveDispatches(t *testing.T) {
	s, state, _ := liveProcessInstance(t, "proc")
	if alive, err := instanceAlive(s, state); err != nil || !alive {
		t.Errorf("process instance with its own pid and start: alive = %v, %v; want true", alive, err)
	}

	recycled := *state
	recycled.ProcessStart = "1.000000"
	if alive, err := instanceAlive(s, &recycled); err != nil || alive {
		t.Errorf("process instance whose pid carries another start: alive = %v, %v; want false", alive, err)
	}

	// A detached run's root exits and leaves a child in its group: the
	// instance is still running something. The leader is gone, so the child
	// is taken by the instance's sandbox, which it runs in with an empty
	// environment.
	token, profile := markInstance(t, s, "proc", nil)
	c := sandboxed(exec.Command("/bin/sh", "-c", "sleep 300 >/dev/null 2>&1 & exit 0"), profile)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Env = []string{}
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	pgid := c.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	orphaned := &store.InstanceState{
		ID: "proc", Status: "running", Isolation: isolation.Process,
		PID: pgid, ProcessStart: "1.000000", ProcessGroup: pgid, ProcessToken: token,
	}
	if alive, err := instanceAlive(s, orphaned); err != nil || !alive {
		t.Errorf("process instance with an orphaned group member: alive = %v, %v; want true", alive, err)
	}
	// The same group under the record of another instance is somebody
	// else's: the id may have been reused since the leader went, and the
	// child is not in that instance's sandbox.
	stranger := *orphaned
	stranger.ID = "other"
	stranger.ProcessToken, _ = markInstance(t, s, "other", nil)
	if alive, err := instanceAlive(s, &stranger); err != nil || alive {
		t.Errorf("a leaderless group not in the record's sandbox: alive = %v, %v; want false", alive, err)
	}

	// A record saved just before the process started, with no pid yet, may
	// have a process running: the save after the start is what it lacks.
	starting := &store.InstanceState{ID: "proc", Status: store.StatusStarting, Isolation: isolation.Process}
	if alive, err := instanceAlive(s, starting); err != nil || !alive {
		t.Errorf("process record starting with no pid: alive = %v, %v; want true", alive, err)
	}

	// A microVM record goes through processIsAVMM: a sleep is not a VMM,
	// one called vz-runner is.
	notVMM := &store.InstanceState{ID: "vm", Status: "running", PID: state.PID}
	if alive, err := instanceAlive(s, notVMM); err != nil || alive {
		t.Errorf("microVM record over a sleep: alive = %v, %v; want false", alive, err)
	}
	vmm, _ := startFakeVMM(t)
	if alive, err := instanceAlive(s, &store.InstanceState{ID: "vm", Status: "running", PID: vmm}); err != nil || !alive {
		t.Errorf("microVM record over a VMM: alive = %v, %v; want true", alive, err)
	}
	if alive, err := instanceAlive(s, &store.InstanceState{ID: "vm", Status: store.StatusStarting}); err != nil || !alive {
		t.Errorf("microVM record starting with no pid: alive = %v, %v; want true", alive, err)
	}

	unknown := &store.InstanceState{ID: "future", Status: "running", Isolation: "appcontainer"}
	if _, err := instanceAlive(s, unknown); !errors.Is(err, isolation.ErrUnknown) {
		t.Errorf("unknown isolation: err = %v, want ErrUnknown", err)
	}
}

func TestStopProcessInstanceFreezesTree(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 300 & wait")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pid := c.Process.Pid
	exited := make(chan struct{})
	go func() { _ = c.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-exited
	})

	var kids map[int]string
	deadline := time.Now().Add(5 * time.Second)
	for len(kids) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		kids = childrenOf(t, pid)
	}
	if len(kids) == 0 {
		t.Fatal("the shell never started its sleep")
	}

	const id = "tree"
	s := storeWithInstance(t, id, &store.InstanceState{
		ID: id, Status: "running", Isolation: isolation.Process,
		PID: pid, ProcessStart: startTimeOf(t, pid), ProcessGroup: pid, StartTime: time.Now(),
	})
	out := captureVersionStdout(t, func() {
		if err := stopInstanceIn(s, id, 5); err != nil {
			t.Errorf("stopInstanceIn: %v", err)
		}
	})
	if !strings.Contains(out, "Instance tree stopped") {
		t.Errorf("stop printed %q, want it to say the instance stopped", out)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the instance's shell is still running")
	}
	for kid, start := range kids {
		if hostproc.Alive(kid, start) {
			t.Errorf("descendant %d is still running", kid)
		}
	}

	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || !got.StoppedByUser || got.PID != 0 {
		t.Errorf("record = status %q, stoppedByUser %v, pid %d; want stopped, true, 0",
			got.Status, got.StoppedByUser, got.PID)
	}
}

// A stop that lands between a run's start of the process and its save of the
// pid waits for the run's start lock, and then stops the process the run
// started: it is not lost to a record that names no pid yet.
func TestStopDuringStartWaitsForThePid(t *testing.T) {
	const id = "race"
	s := storeWithInstance(t, id, &store.InstanceState{
		ID: id, Status: store.StatusStarting, Isolation: isolation.Process, StartTime: time.Now(),
	})
	unlock, err := lockProcessStart(s, id)
	if err != nil {
		t.Fatal(err)
	}
	// The whole stop, which reads the starting record before it waits: what
	// it saves must not be that copy.
	stopped := make(chan error, 1)
	go func() { stopped <- stopInstanceIn(s, id, 5) }()
	select {
	case err := <-stopped:
		unlock()
		t.Fatalf("stop returned while the run held the start lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// The run's process has started, and its pid is saved before the run
	// lets the lock go.
	pid, done := startProcess(t, "/bin/sleep", "30")
	if err := s.SaveInstance(&store.InstanceState{
		ID: id, Status: "running", Isolation: isolation.Process, StartTime: time.Now(),
		PID: pid, ProcessStart: startTimeOf(t, pid), ProcessGroup: pid,
	}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-stopped; err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the process started during the stop is still running")
	}
	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || !got.StoppedByUser {
		t.Errorf("record = status %q, stoppedByUser %v; want stopped by the user", got.Status, got.StoppedByUser)
	}
}

// A stop that read the starting record just before the run saved its pid and
// let the start lock go does not save the copy it read over the run's record:
// it would name no pid, and the stop would mark the instance stopped with its
// process running.
func TestStopAfterTheRunSavedThePidStopsIt(t *testing.T) {
	const id = "race2"
	s := storeWithInstance(t, id, &store.InstanceState{
		ID: id, Status: store.StatusStarting, Isolation: isolation.Process, StartTime: time.Now(),
	})
	unlock, err := lockProcessStart(s, id)
	if err != nil {
		t.Fatal(err)
	}
	read, proceed := make(chan struct{}), make(chan struct{})
	prev := afterStopRead
	t.Cleanup(func() { afterStopRead = prev })
	afterStopRead = func() {
		close(read)
		<-proceed
	}
	stopped := make(chan error, 1)
	go func() { stopped <- stopInstanceIn(s, id, 5) }()
	<-read

	// The run starts its process, saves the pid and lets the lock go, all
	// after the stop read the starting record.
	pid, done := startProcess(t, "/bin/sleep", "30")
	if err := s.SaveInstance(&store.InstanceState{
		ID: id, Status: "running", Isolation: isolation.Process, StartTime: time.Now(),
		PID: pid, ProcessStart: startTimeOf(t, pid), ProcessGroup: pid,
	}); err != nil {
		t.Fatal(err)
	}
	unlock()
	close(proceed)
	if err := <-stopped; err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("the run's process is still running after the stop said it stopped")
	}
	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || !got.StoppedByUser {
		t.Errorf("record = status %q, stoppedByUser %v; want stopped by the user", got.Status, got.StoppedByUser)
	}
}

// A record that says stopped while a process of the instance runs, as one a
// foreground run's exec left or one an earlier stop could not kill, is
// stopped: the record is not the word on it.
func TestStopProcessInstanceRecordedStoppedButAlive(t *testing.T) {
	s, state, done := liveProcessInstance(t, "stale")
	state.Status = "stopped"
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	out := captureVersionStdout(t, func() {
		if err := stopInstanceIn(s, state.ID, 5); err != nil {
			t.Errorf("stopInstanceIn: %v", err)
		}
	})
	if strings.Contains(out, "already stopped") {
		t.Errorf("stop printed %q over a live process", out)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop left the process of a record marked stopped running")
	}
	if out := captureVersionStdout(t, func() { _ = stopInstanceIn(s, state.ID, 5) }); !strings.Contains(out, "already stopped") {
		t.Errorf("a second stop printed %q, want already stopped", out)
	}
}

func TestRmRefusesALiveProcessInstance(t *testing.T) {
	s, state, done := liveProcessInstance(t, "busy")
	err := removeInstanceIn(s, state.ID, false)
	if err == nil || err.Error() != "instance is running, use --force to stop it first" {
		t.Fatalf("rm = %v, want the --force refusal", err)
	}
	select {
	case <-done:
		t.Fatal("rm without --force killed the instance's process")
	default:
	}
	if _, err := os.Stat(s.InstanceDir(state.ID)); err != nil {
		t.Errorf("rm without --force removed the directory: %v", err)
	}
}

// rm clears the flags of what the instance wrote and opens up a directory it
// closed, and changes nothing a symlink in the instance points to: a file and
// a directory outside keep their flags and their mode.
func TestClearInstanceFlagsFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	home := filepath.Join(dir, "home")
	closed := filepath.Join(home, "closed")
	if err := os.MkdirAll(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(closed, "f")
	outFile := filepath.Join(outside, "secret")
	outDir := filepath.Join(outside, "dir")
	outInner := filepath.Join(outDir, "g")
	if err := os.Mkdir(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(home, "f"), inner, outFile, outInner} {
		if err := os.WriteFile(f, []byte("x"), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range [][2]string{
		{outFile, filepath.Join(home, "file-link")},
		{outDir, filepath.Join(home, "dir-link")},
		{outFile, filepath.Join(closed, "deep-link")},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	// One the instance closed to hull as well: no read permission, so only a
	// call that takes none clears its flag.
	locked := filepath.Join(home, "locked")
	if err := os.WriteFile(locked, nil, 0); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(home, "f"), inner, locked, outFile, outInner} {
		if err := unix.Chflags(f, unix.UF_IMMUTABLE); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, f := range []string{outFile, outInner, filepath.Join(home, "f"), inner, locked} {
			_ = unix.Chflags(f, 0)
		}
		_ = os.Chmod(outDir, 0o700)
		_ = os.Chmod(closed, 0o700)
	})
	if err := os.Chmod(outDir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}

	clearInstanceFlags(dir)

	flagsMode := func(p string) (uint32, uint32) {
		t.Helper()
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		return st.Flags, uint32(st.Mode & 0o7777)
	}
	if _, mode := flagsMode(closed); mode&0o700 != 0o700 {
		t.Errorf("the instance's closed directory has mode %o; want it opened up", mode)
	}
	for _, f := range []string{filepath.Join(home, "f"), inner, locked} {
		if flags, _ := flagsMode(f); flags != 0 {
			t.Errorf("%s keeps flags %#x", f, flags)
		}
	}
	for _, f := range []string{outFile, outInner} {
		if flags, mode := flagsMode(f); flags&unix.UF_IMMUTABLE == 0 || mode != 0o400 {
			t.Errorf("%s outside the instance has flags %#x mode %o; want uchg and 400, as they were",
				f, flags, mode)
		}
	}
	if _, mode := flagsMode(outDir); mode != 0o500 {
		t.Errorf("%s outside the instance has mode %o; want 500, as it was", outDir, mode)
	}
	if err := store.RemoveTree(dir); err != nil {
		t.Errorf("removing the instance directory after the flags were cleared: %v", err)
	}
}

func TestRmForceStopsIt(t *testing.T) {
	s, state, done := liveProcessInstance(t, "busy")
	captureVersionStdout(t, func() {
		if err := removeInstanceIn(s, state.ID, true); err != nil {
			t.Errorf("rm --force: %v", err)
		}
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rm --force left the instance's process running")
	}
	if _, err := os.Stat(s.InstanceDir(state.ID)); !os.IsNotExist(err) {
		t.Errorf("rm --force kept the directory: %v", err)
	}
}

func TestPsReconcilesADeadProcessInstance(t *testing.T) {
	pid, start := deadPid(t)
	const id = "gone"
	s := storeWithInstance(t, id, &store.InstanceState{
		ID: id, Status: "running", Isolation: isolation.Process, PID: pid, ProcessStart: start,
	})
	var out bytes.Buffer
	if err := renderInstances(s, &out); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || got.PID != 0 {
		t.Errorf("record = status %q, pid %d; want stopped, 0", got.Status, got.PID)
	}
}

func TestPsLeavesAnUnknownIsolationRowAlone(t *testing.T) {
	pid, start := deadPid(t)
	const id = "future"
	s := storeWithInstance(t, id, &store.InstanceState{
		ID: id, Status: "running", Isolation: "appcontainer", PID: pid, ProcessStart: start,
	})
	var out bytes.Buffer
	if err := renderInstances(s, &out); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" || got.PID != pid {
		t.Errorf("record = status %q, pid %d; want it left at running, %d", got.Status, got.PID, pid)
	}
	if !strings.Contains(out.String(), "appcontainer") {
		t.Errorf("ps does not list the row:\n%s", out.String())
	}
}

// scratchStoreDir is a store directory newApp accepts without mounting an
// APFS image for it.
func scratchStoreDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hull-iso-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ignored, err := storeIgnoresOwnership(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ignored {
		t.Skip("scratch filesystem ignores ownership; the store would need remounting")
	}
	if err := os.WriteFile(filepath.Join(dir, storeMarkerName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runHull runs the hull CLI with args against storeDir, with telemetry off.
func runHull(t *testing.T, storeDir string, args ...string) error {
	t.Helper()
	t.Setenv("DO_NOT_TRACK", "1")
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })
	os.Args = append([]string{"hull", "--store-dir", storeDir}, args...)
	return newApp().Run(context.Background(), os.Args)
}

// storeIn opens the store at dir and saves state in it.
func storeIn(t *testing.T, dir string, state *store.InstanceState) *store.Store {
	t.Helper()
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance(state.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUnknownIsolationRefusedByEveryCommand(t *testing.T) {
	dir := scratchStoreDir(t)
	const id = "future"
	s := storeIn(t, dir, &store.InstanceState{
		ID: id, Status: "running", Isolation: "appcontainer",
		LogFile: filepath.Join(dir, "instances", id, "log"),
	})
	for _, args := range [][]string{
		{"inspect", id},
		{"exec", id, "true"},
		{"logs", id},
		{"stop", id},
		{"rm", id},
		{"rm", "--force", id},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var err error
			captureVersionStdout(t, func() { err = runHull(t, dir, args...) })
			if !errors.Is(err, isolation.ErrUnknown) || !strings.Contains(err.Error(), `"appcontainer"`) {
				t.Errorf("hull %s = %v, want the unknown-isolation refusal", strings.Join(args, " "), err)
			}
		})
	}

	got, err := s.GetInstance(id)
	if err != nil {
		t.Fatalf("the record is gone: %v", err)
	}
	if got.Status != "running" || got.StoppedByUser {
		t.Errorf("record = status %q, stoppedByUser %v; a refusing command changed it", got.Status, got.StoppedByUser)
	}
	var out bytes.Buffer
	if err := renderInstances(s, &out); err != nil {
		t.Fatalf("ps: %v", err)
	}
	if !strings.Contains(out.String(), id) {
		t.Errorf("ps does not list %s:\n%s", id, out.String())
	}
}

func TestInspectJSONFlagIsAccepted(t *testing.T) {
	dir := scratchStoreDir(t)
	const id = "proc"
	storeIn(t, dir, &store.InstanceState{ID: id, Status: "stopped", Isolation: isolation.Process})
	var err error
	out := captureVersionStdout(t, func() { err = runHull(t, dir, "inspect", "--json", id) })
	if err != nil {
		t.Fatalf("inspect --json: %v", err)
	}
	var rec struct {
		ID        string             `json:"id"`
		Isolation string             `json:"isolation"`
		Boundary  isolation.Boundary `json:"boundary"`
		Source    inspectSource      `json:"source"`
	}
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("inspect --json printed no JSON: %v\n%s", err, out)
	}
	if rec.ID != id || rec.Isolation != isolation.Process || !rec.Boundary.SharedKernel || rec.Source.Type != "image" {
		t.Errorf("inspect --json = %+v", rec)
	}
}

func TestCheckpointRefusesProcess(t *testing.T) {
	dir := scratchStoreDir(t)
	pid, done := startProcess(t, "/bin/sleep", "30")
	storeIn(t, dir, &store.InstanceState{
		ID: "proc", Status: "running", Isolation: isolation.Process, PID: pid, ProcessStart: startTimeOf(t, pid),
	})
	err := runHull(t, dir, "checkpoint", "proc")
	select {
	case <-done:
		t.Error("checkpoint signalled the instance's process")
	default:
	}
	if err == nil || err.Error() != refusesProcess("checkpoint").Error() {
		t.Errorf("checkpoint = %v, want %v", err, refusesProcess("checkpoint"))
	}
}

func TestRestoreRefusesProcess(t *testing.T) {
	dir := scratchStoreDir(t)
	const id = "proc"
	storeIn(t, dir, &store.InstanceState{ID: id, Status: "stopped", Isolation: isolation.Process})
	err := runHull(t, dir, "restore", id)
	if err == nil || err.Error() != refusesProcess("restore").Error() {
		t.Errorf("restore = %v, want %v", err, refusesProcess("restore"))
	}
}

func TestComposeRefusesXIsolationProcess(t *testing.T) {
	_, _, err := loadTestProject(t, "services:\n  web:\n    image: img:1\n    x-isolation: process\n")
	want := `service "web": x-isolation: process is not supported; hull compose runs every service in a microVM`
	if err == nil || err.Error() != want {
		t.Errorf("compose = %v, want %s", err, want)
	}
	if _, _, err := loadTestProject(t, "services:\n  web:\n    image: img:1\n    x-isolation: microvm\n"); err != nil {
		t.Errorf("x-isolation: microvm refused: %v", err)
	}
}

func TestComposeRefusesUnknownXIsolation(t *testing.T) {
	_, _, err := loadTestProject(t, "services:\n  web:\n    image: img:1\n    x-isolation: gvisor\n")
	want := `service "web": unknown x-isolation "gvisor"`
	if err == nil || err.Error() != want {
		t.Errorf("compose = %v, want %s", err, want)
	}
	// A value that is not a string is refused, not read as absent and run as
	// a microVM.
	for _, v := range []string{"true", "1"} {
		_, _, err := loadTestProject(t, "services:\n  web:\n    image: img:1\n    x-isolation: "+v+"\n")
		if err == nil || !strings.Contains(err.Error(), `service "web": x-isolation: want a string`) {
			t.Errorf("x-isolation: %s: compose = %v, want a refusal", v, err)
		}
	}
}

func TestExecRefusesAnotherUser(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("runs as root, the user the test names")
	}
	s, state, _ := liveProcessInstance(t, "proc")
	_, err := processExec(s, state, []string{"true"}, "", "root", false, nil, processIO{})
	want := `--user: a process instance runs as you; it cannot run a command as "root"`
	if err == nil || err.Error() != want {
		t.Errorf("exec --user root = %v, want %s", err, want)
	}
}

func TestExecVerifiesHostBinary(t *testing.T) {
	s, state, _ := liveProcessInstance(t, "host")
	_, have, err := hostBinaryDigest("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	state.HostBinary = "/bin/sh"
	state.HostBinaryDigest = "sha256:" + strings.Repeat("0", 64)
	// The exec checks the record it reads under the start lock.
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	_, err = processExec(s, state, []string{"true"}, "", "", false, nil, processIO{})
	if err == nil || !strings.Contains(err.Error(), have) || !strings.Contains(err.Error(), state.HostBinaryDigest) {
		t.Errorf("exec over a changed host binary = %v, want a refusal naming %s and %s",
			err, have, state.HostBinaryDigest)
	}
}

func TestProcessExecReturnsStatusAndOutput(t *testing.T) {
	// The stand-in drops "-f <profile>" and runs the rest, the sandbox
	// shell included, as sandbox-exec would.
	script := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nshift 2\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := sandboxExecPath
	sandboxExecPath = script
	t.Cleanup(func() { sandboxExecPath = prev })

	s, state, _ := liveProcessInstance(t, "proc")
	state.ImageDigest = "sha256:" + strings.Repeat("a", 64)
	for _, dir := range []string{processHomeDir(s, state.ID), processTmpDir(s, state.ID)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	status, err := processExec(s, state, []string{"sh", "-c", "echo out; pwd >&2; exit 3"}, "", "", true, nil,
		processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr})
	if err != nil {
		t.Fatalf("processExec: %v", err)
	}
	if status != 3 {
		t.Errorf("status = %d, want 3", status)
	}
	if stdout.String() != "out\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "out\n")
	}
	home, err := realPathUnder(processHomeDir(s, state.ID))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(stderr.String()); got != home {
		t.Errorf("the command ran in %q, want the instance home %q", got, home)
	}
	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	if pids := livePidsIn(table, processPidsDir(s, state.ID), processMark(s, state)); len(pids) != 0 {
		t.Errorf("exec left pids recorded: %v", pids)
	}
	if entries, _ := os.ReadDir(processPidsDir(s, state.ID)); len(entries) != 0 {
		t.Errorf("exec left %d pid file(s) behind", len(entries))
	}
}

// passThroughSandboxExec stands a script in for sandbox-exec that drops
// "-f <profile>" and runs the rest, the sandbox shell included.
func passThroughSandboxExec(t *testing.T) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nshift 2\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := sandboxExecPath
	sandboxExecPath = script
	t.Cleanup(func() { sandboxExecPath = prev })
}

// An exec holds the instance's start lock from its look at the record to the
// record of its pid. One that starts while a stop holds the lock waits, and
// when the stop has marked the instance stopped meanwhile, it starts nothing.
func TestExecWaitsForTheStartLock(t *testing.T) {
	passThroughSandboxExec(t)
	s, state, _ := liveProcessInstance(t, "locked")
	for _, dir := range []string{processHomeDir(s, state.ID), processTmpDir(s, state.ID)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(processHomeDir(s, state.ID), "ran")
	unlock, err := lockProcessStart(s, state.ID)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := processExec(s, state, []string{"/usr/bin/touch", ran}, "", "", false, nil, processIO{})
		done <- result{code, err}
	}()
	select {
	case r := <-done:
		unlock()
		t.Fatalf("exec returned while a stop held the start lock: %d, %v", r.code, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the exec's command ran while a stop held the start lock")
	}
	// The stop marks the record stopped before it lets the lock go.
	stopped := *state
	stopped.Status = "stopped"
	stopped.StoppedByUser = true
	if err := s.SaveInstance(&stopped); err != nil {
		t.Fatal(err)
	}
	unlock()
	r := <-done
	if r.err == nil || !strings.Contains(r.err.Error(), "not running") {
		t.Errorf("exec after the stop = %d, %v; want a refusal", r.code, r.err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the exec's command ran after the stop marked the instance stopped")
	}
	if entries, _ := os.ReadDir(processPidsDir(s, state.ID)); len(entries) != 0 {
		t.Errorf("the refused exec left %d pid record(s)", len(entries))
	}
}

// The pid record goes into pids whole: written beside it, then renamed in, so
// a ps that reads the directory meanwhile never finds a half-written file and
// removes it as stale.
func TestWriteExecPidIsWhole(t *testing.T) {
	s := storeWithInstance(t, "pids", nil)
	path, err := writeExecPid(s, "pids", 4242, "123.456")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(processPidsDir(s, "pids"), "4242"); path != want {
		t.Errorf("record at %s, want %s", path, want)
	}
	if pid, start, ok := readPidFile(path); !ok || pid != 4242 || start != "123.456" {
		t.Errorf("record reads back as %d %q %v", pid, start, ok)
	}
	entries, err := os.ReadDir(s.InstanceDir("pids"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pid-") {
			t.Errorf("a temporary record %s was left behind", e.Name())
		}
	}
}

// startMarkedOrphan starts a sleep under profile, with an empty environment,
// that left its group for one of its own in the test's session and lost its
// parent, as a job an exec's shell put in the background can, and returns its
// pid once launchd has adopted it.
func startMarkedOrphan(t *testing.T, profile string) (int, string) {
	t.Helper()
	c := sandboxed(exec.Command("/usr/bin/perl", "-MPOSIX", "-e",
		`if (my $pid = fork) { print "$pid\n"; exit 0 } POSIX::setpgid(0, 0); close STDOUT; exec "/bin/sleep", "60"`),
		profile)
	c.Env = []string{}
	// A file, not a pipe Output would wait on: the sleep keeps its stderr.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()
	c.Stderr = devNull
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("no pid in %q", out)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if table, err := hostproc.Table(); err == nil && table[pid].PPID == 1 {
			return pid, startTimeOf(t, pid)
		}
		if time.Now().After(deadline) {
			t.Fatalf("launchd never adopted %d", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The end of an exec stops what that exec left, found by the exec's own
// sandbox marker, and leaves alone what another run or exec of the same
// instance left, though it runs in the instance's sandbox too and sits in the
// same session.
func TestExecEndStopsOnlyItsOwnLeftovers(t *testing.T) {
	state := &store.InstanceState{ID: "marks", Status: "running", Isolation: isolation.Process}
	s := storeWithInstance(t, state.ID, state)
	_, runProfile := markInstance(t, s, state.ID, state)
	mineProfile, mineMark, removeMine, err := execProfile(s, state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(removeMine)
	otherProfile, _, removeOther, err := execProfile(s, state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(removeOther)
	if mineProfile == otherProfile || mineProfile == runProfile {
		t.Fatalf("two execs share a profile: %s %s %s", runProfile, mineProfile, otherProfile)
	}
	mine, mineStart := startMarkedOrphan(t, mineProfile)
	other, otherStart := startMarkedOrphan(t, otherProfile)
	run, runStart := startMarkedOrphan(t, runProfile)
	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hostproc.SandboxMembers(table, os.Getuid(), processMark(s, state)),
		slices.Sorted(slices.Values([]int{mine, other, run})); !slices.Equal(got, want) {
		t.Errorf("the instance's mark holds %v, want %v", got, want)
	}
	gone, _ := deadPid(t)
	stopExecGroup(state.ID, gone, mineMark)
	if hostproc.Alive(mine, mineStart) {
		t.Errorf("the exec's own leftover %d survived its end", mine)
	}
	for pid, start := range map[int]string{other: otherStart, run: runStart} {
		if !hostproc.Alive(pid, start) {
			t.Errorf("%d, another exec's or the run's, was stopped by this exec's end", pid)
		}
	}
}

// An exec's profile is the instance's with its own marker added; its files
// go when the exec is done. A record with no token runs the exec under the
// instance's profile, with no mark.
func TestExecProfile(t *testing.T) {
	state := &store.InstanceState{ID: "prof", Status: "running", Isolation: isolation.Process}
	s := storeWithInstance(t, state.ID, state)
	_, runProfile := markInstance(t, s, state.ID, state)
	path, mark, remove, err := execProfile(s, state)
	if err != nil {
		t.Fatal(err)
	}
	inst := processMark(s, state)
	if mark.Control != inst.Control || mark.Allowed == inst.Allowed || filepath.Dir(mark.Allowed) != filepath.Dir(inst.Allowed) {
		t.Errorf("exec mark %+v beside instance mark %+v", mark, inst)
	}
	if inst.Control != realOr(runProfile) {
		t.Errorf("control %s, want the instance's profile %s", inst.Control, realOr(runProfile))
	}
	base, err := os.ReadFile(runProfile)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := string(base) + `(allow file-read-data file-read-metadata (literal "` + mark.Allowed + "\"))\n"; string(got) != want {
		t.Errorf("exec profile adds %q", strings.TrimPrefix(string(got), string(base)))
	}
	remove()
	for _, p := range []string{path, mark.Allowed} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there after the exec: %v", p, err)
		}
	}

	unmarked := &store.InstanceState{ID: "prof", Status: "running", Isolation: isolation.Process, ProcessToken: "../x"}
	path, mark, remove, err = execProfile(s, unmarked)
	if err != nil || path != processProfilePath(s, state.ID) || mark != (hostproc.SandboxMark{}) {
		t.Errorf("no valid token: %s, %+v, %v; want the instance's profile and no mark", path, mark, err)
	}
	remove()
}

// A stop that leaves processes behind marks the record stopped and says how
// many would not go, rather than printing that the instance stopped.
func TestStopProcessInstanceReportsSurvivors(t *testing.T) {
	s, state, _ := liveProcessInstance(t, "stuck")
	prev := stopTree
	t.Cleanup(func() { stopTree = prev })
	stopTree = func(roots []int, _ time.Duration) ([]int, error) {
		return []int{4242, 4243}, nil
	}
	var err error
	out := captureVersionStdout(t, func() { err = stopInstanceIn(s, state.ID, 1) })
	if err == nil || !strings.Contains(err.Error(), "2 process(es) would not stop") || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("stop = %v, want the survivor report", err)
	}
	if strings.Contains(out, "stopped") {
		t.Errorf("stop printed %q with survivors left", out)
	}
	got, gerr := s.GetInstance(state.ID)
	if gerr != nil || got.Status != "stopped" || got.PID != 0 {
		t.Errorf("record = %+v, %v; want stopped with no pid", got, gerr)
	}
}

// A stop or a reaped record clears the pid and keeps the group. The group id
// may then come back as another process's pid and group, which is not ours.
func TestProcessGroupMembersIgnoreAReusedGroupWithoutAPid(t *testing.T) {
	c := exec.Command("/bin/sleep", "300")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := c.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _ = c.Wait() })

	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	stale := &store.InstanceState{ID: "old", Isolation: isolation.Process, ProcessStart: "1.000000", ProcessGroup: pgid}
	s := storeWithInstance(t, "old", stale)
	markInstance(t, s, "old", stale)
	if got := groupMembers(table, stale.ProcessGroup, stale.ProcessStart, processMark(s, stale)); len(got) != 0 {
		t.Errorf("a group another process leads counted as ours: %v", got)
	}
	if alive, err := instanceAlive(s, stale); err != nil || alive {
		t.Errorf("record without a pid over a reused group: alive = %v, %v; want false", alive, err)
	}
	if roots := processRoots(s, stale); len(roots) != 0 {
		t.Errorf("roots = %v, want none: a stop would kill a stranger", roots)
	}

	own := *stale
	own.ProcessStart = startTimeOf(t, pgid)
	if got := groupMembers(table, own.ProcessGroup, own.ProcessStart, processMark(s, &own)); len(got) != 1 || got[0] != pgid {
		t.Errorf("our own group: members = %v, want [%d]", got, pgid)
	}
}

// The group's leader exits and its id comes back as the group of an
// unrelated job, whose own leader has exited too and left a member running:
// `a | b` with a gone. The record's start no longer names a live leader, and
// the member is not in the instance's sandbox, so a stop leaves it alone.
func TestProcessGroupMembersIgnoreAReusedLeaderlessGroup(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 300 >/dev/null 2>&1 & exit 0")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := c.Process.Pid
	leaderStart := startTimeOf(t, pgid)
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	var table map[int]hostproc.Entry
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if table, err = hostproc.Table(); err != nil {
			t.Fatal(err)
		}
		if len(hostproc.GroupMembers(table, pgid)) == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	recorded := &store.InstanceState{ID: "old", Isolation: isolation.Process,
		Status: "stopped", ProcessStart: leaderStart, ProcessGroup: pgid}
	s := storeWithInstance(t, "old", recorded)
	markInstance(t, s, "old", recorded)
	state, err := s.GetInstance("old")
	if err != nil {
		t.Fatal(err)
	}
	if got := groupMembers(table, pgid, leaderStart, processMark(s, state)); len(got) != 0 {
		t.Errorf("a leaderless group not in our sandbox counted as ours: %v", got)
	}
	if roots := processRoots(s, state); len(roots) != 0 {
		t.Errorf("roots = %v, want none: a stop would kill a stranger", roots)
	}
}
