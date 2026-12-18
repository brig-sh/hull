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
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

func TestProcessIsAVMMIdentity(t *testing.T) {
	hvi := hviCopy(t)
	pid, _ := startHelper(t, hvi, "sleep", nil, 0)

	if !processIsAVMM(pid, nil) {
		t.Fatal("a process running hvi.exe is not taken for a VMM")
	}
	now := time.Now()
	state := &store.InstanceState{CmdLine: []string{hvi, "boot"}, StartTime: now.Add(-time.Second)}
	if !processIsAVMM(pid, state) {
		t.Fatal("the process is not taken for the VMM of a record that names its image")
	}
	upper := &store.InstanceState{CmdLine: []string{filepath.ToSlash(hvi)}, StartTime: now.Add(-time.Second)}
	if !processIsAVMM(pid, upper) {
		t.Fatal("a slash path or another case of the same image is a different image")
	}
	// The same file through a junction, and by its 8.3 name, is the same
	// image.
	link := filepath.Join(t.TempDir(), "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, filepath.Dir(hvi)).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	viaJunction := &store.InstanceState{CmdLine: []string{filepath.Join(link, "hvi.exe")}, StartTime: now.Add(-time.Second)}
	if !processIsAVMM(pid, viaJunction) {
		t.Fatal("a junction path to the same image is a different image")
	}
	if short := shortPath(t, hvi); short != "" {
		viaShort := &store.InstanceState{CmdLine: []string{short}, StartTime: now.Add(-time.Second)}
		if !processIsAVMM(pid, viaShort) {
			t.Fatalf("the 8.3 path %s of the same image is a different image", short)
		}
	}
	other := &store.InstanceState{CmdLine: []string{filepath.Join(filepath.Dir(hvi), "other", "hvi.exe")}, StartTime: now}
	if processIsAVMM(pid, other) {
		t.Fatal("a record naming another hvi.exe accepted this process")
	}
	// A pid recycled for a process created long after the record was
	// written is not the record's VMM.
	old := &store.InstanceState{CmdLine: []string{hvi}, StartTime: now.Add(-time.Hour)}
	if processIsAVMM(pid, old) {
		t.Fatal("a process created an hour after the record was accepted")
	}

	if processIsAVMM(os.Getpid(), nil) {
		t.Fatal("the test binary was taken for an hvi")
	}
	if processIsAVMM(0, nil) || processIsAVMM(-1, nil) {
		t.Fatal("a non-pid was taken for an hvi")
	}
	if processIsAVMM(0x7ffffff0, nil) {
		t.Fatal("a pid that does not exist was taken for an hvi")
	}
}

func TestKillVMMEndsOnlyAnHvi(t *testing.T) {
	hvi := hviCopy(t)
	pid, _ := startHelper(t, hvi, "sleep", nil, 0)
	if !vmmAlive(pid) {
		t.Fatal("helper is not running")
	}
	if err := killVMM(pid); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("the hvi outlived killVMM")
	}
	if vmmAlive(pid) || processIsAVMM(pid, nil) {
		t.Fatal("an ended hvi is still reported alive")
	}
	// Already gone is not an error.
	if err := killVMM(pid); err != nil {
		t.Fatalf("killVMM of a gone process: %v", err)
	}

	// A process that is not an hvi is refused, and left running.
	self, _ := os.Executable()
	other, _ := startHelper(t, self, "sleep", nil, 0)
	if err := killVMM(other); err == nil {
		t.Fatal("killVMM terminated a process that is not an hvi")
	}
	if !vmmAlive(other) {
		t.Fatal("killVMM ended a process that is not an hvi")
	}
}

func TestWaitForExitTimesOut(t *testing.T) {
	self, _ := os.Executable()
	pid, _ := startHelper(t, self, "sleep", nil, 0)
	start := time.Now()
	if waitForExit(pid, 300*time.Millisecond) {
		t.Fatal("waitForExit reported a running process gone")
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("waitForExit returned after %v, before its timeout", d)
	}
}

// The console control event reaches an hvi that owns a hidden console, and
// it stops. This is the stage requestVMMStop has until hvi has a stop
// channel that shuts the guest down.
func TestRequestVMMStopDeliversConsoleBreak(t *testing.T) {
	hvi := hviCopy(t)
	out := filepath.Join(t.TempDir(), "state.txt")
	pid, _ := startHelper(t, hvi, "interrupt", []string{helperOutEnv + "=" + out},
		windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP)
	waitFile(t, out, "waiting", 20*time.Second)

	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.InstanceState{ID: "x", PID: pid, VMMGroupLeader: true}
	if err := requestVMMStop(s, rec, time.Now().Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 15*time.Second) {
		t.Fatal("the hvi stand-in ignored CTRL_BREAK")
	}
	if got, _ := os.ReadFile(out); string(got) != "interrupted" {
		t.Fatalf("the stand-in recorded %q, want interrupted", got)
	}
}

// A guest whose PID 1 takes the SIGTERM and does nothing, as a shell does,
// is stopped by the console event in the second half of the budget, so hvi
// exits on its own rather than by TerminateProcess.
func TestStopSendsTheConsoleEventWhenTheGuestIgnoresSIGTERM(t *testing.T) {
	hvi := hviCopy(t)
	out := filepath.Join(t.TempDir(), "state.txt")
	pid, _ := startHelper(t, hvi, "interrupt", []string{helperOutEnv + "=" + out},
		windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP)
	waitFile(t, out, "waiting", 20*time.Second)

	s, err := store.New(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	const instance = "x"
	if _, err := s.CreateInstance(instance); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(&store.InstanceState{ID: instance, Status: "running", PID: pid, VMMGroupLeader: true}); err != nil {
		t.Fatal(err)
	}
	// The agent takes the signal and reports success; the stand-in, like a
	// guest whose PID 1 is bash, keeps running.
	serveFakeAgent(t, s.InstanceAgentSocket(instance), func(c net.Conn) {
		if f, err := agentproto.ReadFrame(c); err != nil || f.Type != agentproto.TypeOpen {
			return
		}
		_ = agentproto.WriteJSON(c, agentproto.TypeExit, 1, agentproto.Exit{Code: 0})
	})

	start := time.Now()
	if err := stopInstanceIn(s, instance, 4); err != nil {
		t.Fatalf("stopInstanceIn: %v", err)
	}
	if took := time.Since(start); took > 4*time.Second+time.Second {
		t.Errorf("the stop took %v, past its 4 s budget", took)
	}
	if got, _ := os.ReadFile(out); string(got) != "interrupted" {
		t.Fatalf("the stand-in recorded %q, want interrupted: it was ended, not stopped", got)
	}
}

func TestRequestVMMStopRefusesAnotherProcess(t *testing.T) {
	self, _ := os.Executable()
	pid, _ := startHelper(t, self, "sleep", nil, 0)
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.InstanceState{ID: "x", PID: pid, VMMGroupLeader: true}
	if err := requestVMMStop(s, rec, time.Now().Add(20*time.Second)); err == nil {
		t.Fatal("a console event was sent to a process that is not an hvi")
	}
	if !vmmAlive(pid) {
		t.Fatal("the process that is not an hvi was ended")
	}
}

// A record that says hvi leads no group of its own, a foreground run that
// shares the user's console, gets no console event: sent to a group id that
// is no group it would reach every process on that console. The stand-in
// here does lead a group, so an event that was sent would be seen.
func TestRequestVMMStopSendsNoEventToAForegroundHvi(t *testing.T) {
	hvi := hviCopy(t)
	out := filepath.Join(t.TempDir(), "state.txt")
	pid, _ := startHelper(t, hvi, "interrupt", []string{helperOutEnv + "=" + out},
		windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP)
	waitFile(t, out, "waiting", 20*time.Second)

	s, err := store.New(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.InstanceState{ID: "x", PID: pid, VMMGroupLeader: false}
	err = requestVMMStop(s, rec, time.Now().Add(20*time.Second))
	if err == nil || !strings.Contains(err.Error(), "shares a console") {
		t.Fatalf("requestVMMStop = %v, want a refusal for an hvi that leads no group", err)
	}
	if err := secondVMMStop(rec, time.Now().Add(20*time.Second)); err == nil {
		t.Fatal("the second stage sent a console event to an hvi that leads no group")
	}
	time.Sleep(time.Second)
	if got, _ := os.ReadFile(out); string(got) != "waiting" {
		t.Fatalf("the stand-in recorded %q, want waiting: it was sent the event", got)
	}
	if !vmmAlive(pid) {
		t.Fatal("the stand-in was ended")
	}
}

// A guest agent that takes the session and never answers cannot hold the
// stop past --timeout: the session is held to the budget, and the stop goes
// on to end hvi within it.
func TestStopKeepsToItsTimeoutWithASilentAgent(t *testing.T) {
	hvi := hviCopy(t)
	pid, _ := startHelper(t, hvi, "sleep", nil, windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP)

	s, err := store.New(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	const instance = "x"
	if _, err := s.CreateInstance(instance); err != nil {
		t.Fatal(err)
	}
	rec := &store.InstanceState{ID: instance, Status: "running", PID: pid, VMMGroupLeader: true,
		CmdLine: []string{hvi}, StartTime: time.Now().Add(-time.Second)}
	if err := s.SaveInstance(rec); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	serveFakeAgent(t, s.InstanceAgentSocket(instance), func(net.Conn) { <-release })
	t.Cleanup(func() { close(release) })

	start := time.Now()
	if err := stopInstanceIn(s, instance, 1); err != nil {
		t.Fatalf("stopInstanceIn: %v", err)
	}
	// The budget is 1 s. The old fixed 5 s wait for the agent alone was
	// past it.
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the stop took %v with a 1 s budget", took)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("the stand-in outlived the stop")
	}
}

// The console event helper is not run with no time left, and is ended at
// its deadline.
func TestCtrlEventHelperKeepsToItsDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := runCtrlEventHelper(ctx, &store.InstanceState{PID: os.Getpid(), VMMGroupLeader: true})
	if err == nil || !strings.Contains(err.Error(), "no time left") {
		t.Fatalf("runCtrlEventHelper with an ended context = %v, want no time left", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("an ended context took %v", took)
	}
	if err := requestConsoleStop(&store.InstanceState{PID: os.Getpid(), VMMGroupLeader: true},
		"test", time.Now().Add(-time.Second)); err == nil {
		t.Fatal("requestConsoleStop ran the helper past its deadline")
	}
}

// A process that cannot be examined, as one of another user's cannot, is
// not taken for a VM that ended: stop and rm --force refuse, ps leaves the
// record as it is, and rmi counts the instance as live. A pid that names no
// process still reads as gone.
func TestAVMMThatCannotBeExaminedIsNotTakenForGone(t *testing.T) {
	queryErr := error(windows.ERROR_ACCESS_DENIED)
	saved := queryProcessFn
	queryProcessFn = func(int) (procInfo, error) { return procInfo{}, queryErr }
	t.Cleanup(func() { queryProcessFn = saved })

	s, err := store.New(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	const instance = "denied"
	if _, err := s.CreateInstance(instance); err != nil {
		t.Fatal(err)
	}
	running := func() *store.InstanceState {
		return &store.InstanceState{ID: instance, Status: "running", PID: 4242,
			CmdLine: []string{`C:\hvi\hvi.exe`}, StartTime: time.Now()}
	}
	if err := s.SaveInstance(running()); err != nil {
		t.Fatal(err)
	}
	stillRunning := func(step string) {
		t.Helper()
		st, err := s.GetInstance(instance)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if st.Status != "running" || st.PID != 4242 {
			t.Fatalf("%s: the record is %s with pid %d, want running with 4242", step, st.Status, st.PID)
		}
	}

	if m, err := matchRecordedVMM(4242, running()); m != vmmUnknown || err == nil {
		t.Fatalf("matchRecordedVMM = %v, %v; want vmmUnknown with an error", m, err)
	}
	if err := stopInstanceIn(s, instance, 1); err == nil {
		t.Fatal("stop took a VM it cannot examine for one that ended")
	}
	stillRunning("stop")
	if err := removeInstanceIn(s, instance, true); err == nil {
		t.Fatal("rm --force removed the directory of a VM it cannot examine")
	}
	if _, err := os.Stat(s.InstanceDir(instance)); err != nil {
		t.Fatalf("rm --force removed the directory: %v", err)
	}
	if err := renderInstances(s, io.Discard); err != nil {
		t.Fatal(err)
	}
	stillRunning("ps")
	if !instanceMayHaveVMM(running()) {
		t.Fatal("rmi counts a VM it cannot examine as not live")
	}

	// A pid that names no process is gone, as before.
	queryErr = windows.ERROR_INVALID_PARAMETER
	if err := stopInstanceIn(s, instance, 1); err != nil {
		t.Fatalf("stop of a pid that names no process: %v", err)
	}
	if st, _ := s.GetInstance(instance); st.Status != "stopped" {
		t.Fatalf("a pid that names no process left the record %s, want stopped", st.Status)
	}
}

// A record with no pid is found through its job, and only then.
func TestReapOrphanVMMEndsTheJob(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance("orphan"); err != nil {
		t.Fatal(err)
	}
	state := &store.InstanceState{ID: "orphan", Status: store.StatusStarting}
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	if reapOrphanVMM(s, state) {
		t.Fatal("reaped a VMM with no job")
	}
	pid := startCreator(t, jobObjectName(s.RootDir(), "orphan"), true)
	if !reapOrphanVMM(s, state) {
		t.Fatal("did not reap the VMM in the instance's job")
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("the orphan outlived its job")
	}
}

// A record that finished starting while the search ran is left alone.
func TestReapOrphanVMMLeavesARecordedVMM(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance("late"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(&store.InstanceState{ID: "late", Status: "running", PID: 1234}); err != nil {
		t.Fatal(err)
	}
	pid := startCreator(t, jobObjectName(s.RootDir(), "late"), true)
	if reapOrphanVMM(s, &store.InstanceState{ID: "late", Status: store.StatusStarting}) {
		t.Fatal("reaped the VMM of a record that now has a pid")
	}
	if !vmmAlive(pid) {
		t.Fatal("the recorded VMM was ended")
	}
}

// shortPath returns the 8.3 form of p, or "" when the volume has none.
func shortPath(t *testing.T, p string) string {
	t.Helper()
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return ""
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(short, p) {
		return ""
	}
	return short
}
