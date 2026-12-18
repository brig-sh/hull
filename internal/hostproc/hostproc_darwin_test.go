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

package hostproc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestStartTimeOfSelfIsStable(t *testing.T) {
	a, err := StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	b, err := StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("start time moved: %q then %q", a, b)
	}
	if !regexp.MustCompile(`^[1-9][0-9]*\.[0-9]{6}$`).MatchString(a) {
		t.Fatalf("start time %q is not <sec>.<usec>", a)
	}
	if _, err := StartTime(0); err == nil {
		t.Error("pid 0 has a start time")
	}
}

func TestAliveRejectsAnotherStart(t *testing.T) {
	self, err := StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !Alive(os.Getpid(), self) {
		t.Fatal("this process is not alive by its own start time")
	}
	if Alive(os.Getpid(), "1.000000") {
		t.Error("this process is alive by another start time")
	}
	if Alive(os.Getpid(), "") {
		t.Error("an empty start matches")
	}
	launchd, err := StartTime(1)
	if err != nil {
		t.Fatal(err)
	}
	if Alive(0, self) || Alive(1, launchd) {
		t.Error("pid 0 or 1 reads as an instance's process")
	}
}

func TestTableHasSelfWithParentAndGroup(t *testing.T) {
	table, err := Table()
	if err != nil {
		t.Fatal(err)
	}
	self, ok := table[os.Getpid()]
	if !ok {
		t.Fatal("the table has no row for this process")
	}
	if self.PPID != os.Getppid() || self.Pgid != unix.Getpgrp() {
		t.Fatalf("self: %+v; want ppid %d, pgid %d", self, os.Getppid(), unix.Getpgrp())
	}
	start, err := StartTime(os.Getpid())
	if err != nil || self.Start != start {
		t.Fatalf("self start %q, StartTime %q, %v", self.Start, start, err)
	}
}

func TestGroupMembersFindsAChild(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	table, err := Table()
	if err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if got := GroupMembers(table, pid); !slices.Equal(got, []int{pid}) {
		t.Fatalf("group %d members %v, want [%d]", pid, got, pid)
	}
	if got := GroupMembers(table, 1); got != nil {
		t.Fatalf("group 1 members %v, want none", got)
	}
}

// startGroup starts script under /bin/sh in a process group of its own. The
// cleanup kills the group only while the shell is unreaped, so it never
// signals a group id the kernel may have handed on.
func startGroup(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	})
	return cmd
}

// childrenOf returns the pids in t whose parent is ppid, sorted.
func childrenOf(t map[int]Entry, ppid int) []int {
	var out []int
	for pid, e := range t {
		if e.PPID == ppid {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// waitFor reads the table until cond holds on it, failing after 5 s.
func waitFor(t *testing.T, what string, cond func(map[int]Entry) bool) map[int]Entry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		table, err := Table()
		if err != nil {
			t.Fatal(err)
		}
		if cond(table) {
			return table
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// assertGone fails unless pid is out of the table or has another start.
func assertGone(t *testing.T, table map[int]Entry, pid int, start string) {
	t.Helper()
	if e, ok := table[pid]; ok && e.Start == start {
		t.Errorf("pid %d (start %s) is still there: %+v", pid, start, e)
	}
}

func TestStopTreeStopsAForkingTree(t *testing.T) {
	cmd := startGroup(t, `while :; do sleep 60 & sleep 0.05; done`)
	pid := cmd.Process.Pid
	before := waitFor(t, "the shell to fork a few children", func(table map[int]Entry) bool {
		return len(childrenOf(table, pid)) >= 3
	})
	start := before[pid].Start

	survivors, err := StopTree([]int{pid}, 5*time.Second)
	if err != nil || len(survivors) != 0 {
		t.Fatalf("StopTree: survivors %v, %v", survivors, err)
	}
	after, err := Table()
	if err != nil {
		t.Fatal(err)
	}
	if kids := childrenOf(after, pid); len(kids) != 0 {
		t.Errorf("the shell's children survived: %v", kids)
	}
	assertGone(t, after, pid, start)
	for _, kid := range childrenOf(before, pid) {
		assertGone(t, after, kid, before[kid].Start)
	}
	_ = cmd.Wait()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
		t.Errorf("the shell ended with %v, want SIGKILL", cmd.ProcessState)
	}
}

func TestStopTreeCatchesAChildForkedOnSIGTERM(t *testing.T) {
	cmd := startGroup(t, `trap "sleep 300 & wait" TERM; sleep 300 & wait`)
	pid := cmd.Process.Pid
	first := waitFor(t, "the shell's first sleep", func(table map[int]Entry) bool {
		return len(childrenOf(table, pid)) == 1
	})
	firstSleep := childrenOf(first, pid)[0]

	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	second := waitFor(t, "the sleep the TERM handler forks", func(table map[int]Entry) bool {
		return len(childrenOf(table, pid)) == 2
	})
	var forked int
	for _, kid := range childrenOf(second, pid) {
		if kid != firstSleep {
			forked = kid
		}
	}

	survivors, err := StopTree([]int{pid}, 5*time.Second)
	if err != nil || len(survivors) != 0 {
		t.Fatalf("StopTree: survivors %v, %v", survivors, err)
	}
	after, err := Table()
	if err != nil {
		t.Fatal(err)
	}
	assertGone(t, after, forked, second[forked].Start)
	assertGone(t, after, firstSleep, first[firstSleep].Start)
	assertGone(t, after, pid, first[pid].Start)
}

// signal is one call StopTree made through the kill seam.
type signal struct {
	pid int
	sig syscall.Signal
}

func TestStopTreeIgnoresAReusedPid(t *testing.T) {
	// Pids past the kernel's maximum, so nothing real is ever named.
	const root, child, stranger = 900001, 900002, 900003
	var sent []signal
	calls := 0
	reused := map[int]Entry{
		root:     {PPID: 1, Pgid: root, Start: "10.000000"},
		child:    {PPID: root, Pgid: root, Start: "12.000000"},
		stranger: {PPID: child, Pgid: root, Start: "13.000000"},
	}
	tables := []map[int]Entry{
		// Walk 1 finds the root.
		{root: {PPID: 1, Pgid: root, Start: "10.000000"}},
		// Walk 2 finds the child the root forked.
		{
			root:  {PPID: 1, Pgid: root, Start: "10.000000"},
			child: {PPID: root, Pgid: root, Start: "11.000000"},
		},
		// Walk 3: the child exited and another process took its pid,
		// still under the root, with a child of its own. Nothing is new,
		// so the walks end.
		reused,
		// The read before the SIGKILL sees the same.
		reused,
		// The root is gone after its SIGKILL.
		{
			child:    {PPID: 1, Pgid: root, Start: "12.000000"},
			stranger: {PPID: 1, Pgid: root, Start: "13.000000"},
		},
	}
	defer func(k func(int, syscall.Signal) error, r func() (map[int]Entry, error)) {
		kill, readTable = k, r
	}(kill, readTable)
	kill = func(pid int, sig syscall.Signal) error {
		sent = append(sent, signal{pid, sig})
		return nil
	}
	readTable = func() (map[int]Entry, error) {
		i := min(calls, len(tables)-1)
		calls++
		return tables[i], nil
	}

	survivors, err := StopTree([]int{root}, time.Second)
	if err != nil || len(survivors) != 0 {
		t.Fatalf("StopTree: survivors %v, %v", survivors, err)
	}
	want := []signal{
		{root, syscall.SIGSTOP},
		{child, syscall.SIGSTOP},
		{root, syscall.SIGKILL},
	}
	if !slices.Equal(sent, want) {
		t.Fatalf("signals %v, want %v: the reused pid and its child are not the tree's", sent, want)
	}
}

func TestStopTreeReturnsTheRootsOnATableError(t *testing.T) {
	defer func(k func(int, syscall.Signal) error, r func() (map[int]Entry, error)) {
		kill, readTable = k, r
	}(kill, readTable)
	kill = func(pid int, sig syscall.Signal) error {
		t.Errorf("signalled %d with %v", pid, sig)
		return nil
	}
	readTable = func() (map[int]Entry, error) { return nil, syscall.EIO }
	survivors, err := StopTree([]int{900005, 900004, 900005}, time.Second)
	if err == nil || !slices.Equal(survivors, []int{900004, 900005}) {
		t.Fatalf("survivors %v, %v; want the roots and an error", survivors, err)
	}
}

func TestStopTreeFindsGroupMembersGivenAsRoots(t *testing.T) {
	cmd := startGroup(t, `sleep 300 & exit 0`)
	pgid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	table := waitFor(t, "the orphaned sleep", func(table map[int]Entry) bool {
		return len(GroupMembers(table, pgid)) == 1
	})
	orphan := GroupMembers(table, pgid)[0]
	start := table[orphan].Start
	t.Cleanup(func() {
		if Alive(orphan, start) {
			_ = syscall.Kill(orphan, syscall.SIGKILL)
		}
	})
	if orphan == pgid || table[orphan].PPID == pgid {
		t.Fatalf("pid %d is not an orphan of the exited leader %d: %+v", orphan, pgid, table[orphan])
	}

	survivors, err := StopTree(GroupMembers(table, pgid), 5*time.Second)
	if err != nil || len(survivors) != 0 {
		t.Fatalf("StopTree: survivors %v, %v", survivors, err)
	}
	if Alive(orphan, start) {
		t.Errorf("orphan %d is still alive", orphan)
	}
}

// sandboxFixture is a store-like directory every profile of the test
// closes, with the files the marks of two sandboxes name.
type sandboxFixture struct {
	dir          string
	a, b         SandboxMark
	profA, profB string
}

// newSandboxFixture writes profiles A and B, each closing the store and
// allowing back its own marker file, as hull's do. It skips without
// sandbox-exec.
func newSandboxFixture(t *testing.T) *sandboxFixture {
	t.Helper()
	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skipf("sandbox-exec: %v", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, "store")
	f := &sandboxFixture{dir: dir}
	for _, inst := range []struct {
		name string
		mark *SandboxMark
		prof *string
	}{{"a", &f.a, &f.profA}, {"b", &f.b, &f.profB}} {
		idir := filepath.Join(store, inst.name)
		if err := os.MkdirAll(idir, 0o700); err != nil {
			t.Fatal(err)
		}
		*inst.mark = SandboxMark{Allowed: filepath.Join(idir, "marker"), Control: filepath.Join(idir, "profile.sb")}
		*inst.prof = inst.mark.Control
		profile := fmt.Sprintf("(version 1)\n(allow default)\n(deny file-read* file-write* (subpath %q))\n"+
			"(allow file-read-data file-read-metadata (literal %q))\n", store, inst.mark.Allowed)
		if err := os.WriteFile(inst.mark.Allowed, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(*inst.prof, []byte(profile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// startSandboxed starts argv under sandbox-exec with profile and waits until
// the kernel holds the process in a sandbox: sandbox-exec applies the profile
// to itself after it starts, then execs argv in place.
func startSandboxed(t *testing.T, profile string, argv ...string) int {
	t.Helper()
	c := exec.Command("/usr/bin/sandbox-exec", append([]string{"-f", profile}, argv...)...)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	waitSandboxed(t, c.Process.Pid)
	return c.Process.Pid
}

// waitSandboxed waits until pid runs in a sandbox, failing after 5 s.
func waitSandboxed(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for sandboxCheck(pid, "", sandboxFilterNone, "") != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d is not in a sandbox after 5 s", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A mark holds a process of its own sandbox and no other: not one of a
// sandbox that closes the store and allows another marker, not one in no
// sandbox, and not one in a sandbox that allows every read.
func TestSandboxMarkHoldsOnlyItsSandbox(t *testing.T) {
	f := newSandboxFixture(t)
	a := startSandboxed(t, f.profA, "/bin/sleep", "30")
	b := startSandboxed(t, f.profB, "/bin/sleep", "30")
	permissive := filepath.Join(f.dir, "permissive.sb")
	if err := os.WriteFile(permissive, []byte("(version 1)\n(allow default)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := startSandboxed(t, permissive, "/bin/sleep", "30")
	plain := exec.Command("/bin/sleep", "30")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Process.Kill(); _ = plain.Wait() })
	if got := sandboxCheck(plain.Process.Pid, "", sandboxFilterNone, ""); got != 0 {
		t.Fatalf("sandbox_check of a plain child = %d, want 0 (no sandbox)", got)
	}
	// Both read the marker: the sandbox alone tells them from A's process.
	for _, pid := range []int{open, plain.Process.Pid} {
		if got := sandboxCheck(pid, "file-read-data", sandboxFilterPath, f.a.Allowed); got != 0 {
			t.Errorf("pid %d: sandbox_check on the marker = %d, want 0 (allowed)", pid, got)
		}
	}
	for _, c := range []struct {
		name string
		mark SandboxMark
		pid  int
		want bool
	}{
		{"A's process", f.a, a, true},
		{"B's process", f.a, b, false},
		{"B's own", f.b, b, true},
		{"A's process under B's mark", f.b, a, false},
		{"a permissive sandbox", f.a, open, false},
		{"no sandbox", f.a, plain.Process.Pid, false},
		{"a missing control", SandboxMark{Allowed: f.a.Allowed, Control: filepath.Join(f.dir, "none")}, a, false},
		{"a missing marker", SandboxMark{Allowed: filepath.Join(f.dir, "none"), Control: f.a.Control}, a, false},
		{"pid 1", f.a, 1, false},
	} {
		if got := c.mark.Holds(c.pid); got != c.want {
			t.Errorf("%s: Holds = %v, want %v", c.name, got, c.want)
		}
	}
}

// A process that leaves its group with setsid, runs with an empty environment
// and whose parent exits is adopted by launchd: nothing about its group,
// parent or environment leads back to where it started, and its sandbox
// still does.
func TestSandboxMembersFindsASetsidDaemon(t *testing.T) {
	f := newSandboxFixture(t)
	pidFile := filepath.Join(f.dir, "pid")
	c := exec.Command("/usr/bin/sandbox-exec", "-f", f.profA, "/usr/bin/perl", "-MPOSIX", "-e",
		`if (fork) { exit 0 } POSIX::setsid(); open(F, ">", $ARGV[0]) or die; print F "$$\n"; close F; sleep 30`,
		pidFile)
	c.Env = []string{}
	if err := c.Run(); err != nil {
		t.Skipf("perl: %v", err)
	}
	var out []byte
	deadline := time.Now().Add(5 * time.Second)
	for len(out) == 0 && time.Now().Before(deadline) {
		out, _ = os.ReadFile(pidFile)
		time.Sleep(20 * time.Millisecond)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		t.Fatalf("daemon pid %q: %v", out, err)
	}
	t.Cleanup(func() { _ = unix.Kill(pid, unix.SIGKILL) })
	table := waitFor(t, "the daemon to be adopted", func(t map[int]Entry) bool {
		e, ok := t[pid]
		return ok && e.PPID == 1
	})
	if got := SandboxMembers(table, os.Getuid(), f.a); !slices.Equal(got, []int{pid}) {
		t.Errorf("SandboxMembers = %v, want [%d]", got, pid)
	}
	if got := SandboxMembers(table, os.Getuid(), f.b); slices.Contains(got, pid) {
		t.Errorf("SandboxMembers of another sandbox holds %d", pid)
	}
	if got := SandboxMembers(table, os.Getuid()+1, f.a); slices.Contains(got, pid) {
		t.Errorf("SandboxMembers of another uid holds %d", pid)
	}
	survivors, err := StopTree(SandboxMembers(table, os.Getuid(), f.a), 5*time.Second)
	if err != nil || len(survivors) > 0 {
		t.Errorf("StopTree: %v, %v", survivors, err)
	}
}
