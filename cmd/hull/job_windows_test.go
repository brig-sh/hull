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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestJobObjectNames(t *testing.T) {
	a := jobObjectName(`C:\hull\store-a`, "vm1")
	b := jobObjectName(`C:\hull\store-b`, "vm1")
	if a == b {
		t.Fatalf("two store roots share the job name %q", a)
	}
	if !strings.HasPrefix(a, `Global\hull-`) || !strings.HasSuffix(a, "-vm1") {
		t.Fatalf("name %q is not Global\\hull-<hash>-<id>", a)
	}
	if got := len(strings.TrimSuffix(strings.TrimPrefix(a, `Global\hull-`), "-vm1")); got != 16 {
		t.Fatalf("hash part of %q has %d characters, want 16", a, got)
	}
	if again := jobObjectName(`c:\HULL\store-a\`, "vm1"); again != a {
		t.Fatalf("the same root written another way gives %q, want %q", again, a)
	}
	if other := jobObjectName(`C:\hull\store-a`, "vm2"); other == a {
		t.Fatalf("two instances share the job name %q", a)
	}
}

// The child is in the job when its first instruction runs: it asks, as its
// first act, whether it is in the job of that name.
func TestSpawnPutsTheChildInTheJobBeforeItRuns(t *testing.T) {
	name := jobObjectName(t.TempDir(), "probe")
	job, err := createJob(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	nul, err := openNUL()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(nul) }()
	self, _ := os.Executable()
	out := filepath.Join(t.TempDir(), "probe.txt")
	proc, err := spawnInJob(spawnSpec{
		Args:   []string{self},
		Env:    append(os.Environ(), helperEnv+"=sleep", helperProbeEnv+"="+name, helperOutEnv+"="+out),
		Stdin:  nul,
		Stdout: nul,
		Stderr: nul,
		Job:    job,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(proc.Process) }()
	waitFile(t, out, "true", 20*time.Second)
	if in, err := jobHasProcess(job, proc.Pid); err != nil || !in {
		t.Fatalf("jobHasProcess = %v, %v; want true", in, err)
	}
	if err := terminateJob(job, 1); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(int(proc.Pid), 10*time.Second) {
		t.Fatal("the child outlived TerminateJobObject")
	}
}

// startCreator runs a process that creates the named job, starts a sleeping
// child in it and exits. It returns the child's pid, once the creator has
// gone.
func startCreator(t *testing.T, name string, inherit bool) int {
	t.Helper()
	self, _ := os.Executable()
	c := exec.Command(self, "-test.run=NONE")
	flag := "0"
	if inherit {
		flag = "1"
	}
	c.Env = append(os.Environ(), helperEnv+"=creator", helperJobEnv+"="+name, helperInherit+"="+flag)
	out, err := c.Output()
	if err != nil {
		t.Fatalf("creator: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("creator printed %q: %v", out, err)
	}
	t.Cleanup(func() { terminatePid(pid) })
	return pid
}

// terminatePid ends a process by pid, for cleanup of a helper nothing else
// holds.
func terminatePid(pid int) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	_ = windows.TerminateProcess(h, 1)
	_ = windows.CloseHandle(h)
}

// A job created by a process that has since exited can be opened by name
// by another process, which can end what is in it. This is what a stop
// from another session, or after `hull run -d` returned, relies on.
func TestJobOpensByNameAfterTheCreatorExited(t *testing.T) {
	name := jobObjectName(t.TempDir(), "byname")
	pid := startCreator(t, name, true)

	job, err := openJob(name)
	if err != nil {
		t.Fatalf("open %s after the creator exited: %v", name, err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	if in, err := jobHasProcess(job, uint32(pid)); err != nil || !in {
		t.Fatalf("jobHasProcess(%d) = %v, %v; want true", pid, in, err)
	}
	if !vmmAlive(pid) {
		t.Fatalf("the child %d is not running", pid)
	}
	if err := terminateJob(job, 7); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatalf("the child %d outlived TerminateJobObject", pid)
	}
}

// With no handle to the job in the child, the job has none left once the
// creator exits, and the name goes with it. This is why hvi is given one.
// The observation is logged either way; the child is ended in any case.
func TestJobNameDoesNotOutliveItsHandles(t *testing.T) {
	name := jobObjectName(t.TempDir(), "nohandle")
	pid := startCreator(t, name, false)
	job, err := openJob(name)
	if err == nil {
		defer func() { _ = windows.CloseHandle(job) }()
		t.Logf("the job %s is still openable with no handle in the child; the handle is passed anyway", name)
		_ = terminateJob(job, 1)
		return
	}
	t.Logf("open %s with no handle in the child: %v (child %d still running: %v)", name, err, pid, vmmAlive(pid))
}

func TestCreateJobRefusesATakenName(t *testing.T) {
	name := jobObjectName(t.TempDir(), "taken")
	job, err := createJob(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	if _, err := createJob(name, false); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second createJob error = %v, want one saying the job already exists", err)
	}
}

// A job is created owned by this user, with a protected DACL that lets this
// user and SYSTEM in and nobody else, so another user can neither open it
// nor have created it.
func TestCreateJobIsOwnedByTheUserAndClosedToOthers(t *testing.T) {
	name := jobObjectName(t.TempDir(), "owned")
	job, err := createJob(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	sd, err := windows.GetSecurityInfo(job, windows.SE_KERNEL_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	user, err := tokenUserSID()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	// The SIDs are compared, not the SDDL text: SDDL writes some accounts as
	// an alias, the built-in Administrator as LA, where tokenUserSID gives
	// the full S-1-5-21-...-500.
	sddl := sd.String()
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	if !owner.Equals(user) {
		t.Fatalf("job descriptor %s is not owned by %s", sddl, user)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("job descriptor %s has no DACL: %v", sddl, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("job descriptor %s has a DACL that is not protected", sddl)
	}
	if dacl.AceCount != 2 {
		t.Fatalf("job descriptor %s has %d ACEs, want 2 (the user and SYSTEM)", sddl, dacl.AceCount)
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || (!sid.Equals(user) && !sid.Equals(system)) {
			t.Fatalf("job descriptor %s has ACE %d for %s, want only allows for the user and SYSTEM", sddl, i, sid)
		}
	}
	if _, err := openJob(name); err != nil {
		t.Fatalf("this user cannot open its own job: %v", err)
	}
}

// A name that is taken by a job this user cannot open, as one another user
// created would be, is refused: hvi is never put in it, and stop never
// opens it.
func TestCreateJobRefusesANameAnotherUserHolds(t *testing.T) {
	name := jobObjectName(t.TempDir(), "squatted")
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	// A protected, empty DACL lets nobody open the job. Its owner keeps only
	// READ_CONTROL and WRITE_DAC, so this user stands for any other.
	sd, err := windows.SecurityDescriptorFromString("D:P")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	squatter, err := windows.CreateJobObject(&sa, namePtr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(squatter) }()

	job, err := createJob(name, true)
	if err == nil {
		_ = windows.CloseHandle(job)
		t.Fatal("createJob took a name another user holds")
	}
	if !strings.Contains(err.Error(), "another user") {
		t.Fatalf("createJob error = %v, want one saying another user holds the name", err)
	}
	if h, err := openJob(name); err == nil {
		_ = windows.CloseHandle(h)
		t.Fatal("openJob opened a job this user cannot use")
	}
}

// CreateJobObjectW hands back the job that is there for a name that is
// taken. createJobObject turns that into errJobExists and closes the handle,
// so the existing job is never used.
func TestCreateJobObjectReportsATakenName(t *testing.T) {
	name := jobObjectName(t.TempDir(), "exists")
	job, err := createJob(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := createJobObject(&sa, namePtr)
	if !errors.Is(err, errJobExists) {
		if err == nil {
			_ = windows.CloseHandle(h)
		}
		t.Fatalf("createJobObject of a taken name = %v, want errJobExists", err)
	}
	// A fresh name is created, whatever a call before left in the last
	// error.
	fresh, err := createJobObject(&sa, mustUTF16(t, jobObjectName(t.TempDir(), "fresh")))
	if err != nil {
		t.Fatalf("createJobObject of a fresh name after a taken one: %v", err)
	}
	_ = windows.CloseHandle(fresh)
}

func TestOwnerIsUser(t *testing.T) {
	user, err := tokenUserSID()
	if err != nil {
		t.Fatal(err)
	}
	world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerIsUser(user, user); err != nil {
		t.Fatalf("the user's own job was refused: %v", err)
	}
	if err := ownerIsUser(world, user); err == nil {
		t.Fatal("a job owned by Everyone was accepted")
	}
	if err := ownerIsUser(nil, user); err == nil {
		t.Fatal("a job with no owner was accepted")
	}
}

func mustUTF16(t *testing.T, s string) *uint16 {
	t.Helper()
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Closing the last handle of a kill-on-close job ends what is in it, which is
// how a foreground hvi dies with a hull that was killed.
func TestKillOnCloseEndsTheChild(t *testing.T) {
	self, _ := os.Executable()
	pid, job := startHelper(t, self, "sleep", nil, 0)
	if !vmmAlive(pid) {
		t.Fatal("helper is not running")
	}
	if err := windows.CloseHandle(job); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("the child outlived the close of its job")
	}
}

func TestEnvBlock(t *testing.T) {
	got, err := envBlock([]string{"A=1", "B=2"})
	if err != nil {
		t.Fatal(err)
	}
	want := []uint16{'A', '=', '1', 0, 'B', '=', '2', 0, 0}
	if len(got) != len(want) {
		t.Fatalf("block %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("block %v, want %v", got, want)
		}
	}
	if _, err := envBlock([]string{"A=1\x00B=2"}); err == nil {
		t.Fatal("an entry with a NUL was accepted")
	}
}
