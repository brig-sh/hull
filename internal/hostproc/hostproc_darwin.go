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
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// MaxWalks bounds how many times StopTree re-reads the process table looking
// for children forked while it was stopping the ones it had found.
const MaxWalks = 50

// Test seams: StopTree signals through kill and reads the table through
// readTable, so a test can watch what it would signal and hand it a table.
var (
	kill      = unix.Kill
	readTable = Table
)

// pollInterval is how often StopTree reads the table while it waits for the
// members it killed to go.
const pollInterval = 50 * time.Millisecond

// szomb is p_stat of a process that has exited and waits for its parent to
// reap it (SZOMB in <sys/proc.h>).
const szomb = 5

// StartTime returns the kernel's start time of pid as "<sec>.<usec>". With
// the pid it names one process: a recycled pid has a different start.
// A pid with no process is an error.
func StartTime(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("pid %d: no such process", pid)
	}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// x/sys reports a pid with no process as EIO: the sysctl answers
		// with nothing rather than with an error of its own.
		return "", fmt.Errorf("pid %d: %w", pid, err)
	}
	return formatStart(k.Proc.P_starttime), nil
}

// Alive reports whether pid is still the process that started at start.
// Pids 0 and 1 are never an instance's.
func Alive(pid int, start string) bool {
	if pid <= 1 || start == "" {
		return false
	}
	got, err := StartTime(pid)
	return err == nil && got == start
}

// Entry is one row of the process table.
type Entry struct {
	PPID  int
	Pgid  int
	UID   int
	Start string
}

// Table reads the whole process table, keyed by pid. A zombie is left out:
// it has exited and runs nothing, and only its parent's wait removes it, so
// counting it would keep a killed process alive until its parent reaps it.
func Table() (map[int]Entry, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("reading the process table: %w", err)
	}
	t := make(map[int]Entry, len(procs))
	for i := range procs {
		p := &procs[i]
		if p.Proc.P_stat == szomb {
			continue
		}
		t[int(p.Proc.P_pid)] = Entry{
			PPID:  int(p.Eproc.Ppid),
			Pgid:  int(p.Eproc.Pgid),
			UID:   int(p.Eproc.Ucred.Uid),
			Start: formatStart(p.Proc.P_starttime),
		}
	}
	return t, nil
}

// GroupMembers returns the pids in t whose process group is pgid, sorted.
//
// The kernel does not reuse a pid while it is the id of a live process
// group, so a member found by pgid belongs to the group hull recorded
// without a start time to confirm it.
func GroupMembers(t map[int]Entry, pgid int) []int {
	if pgid <= 1 {
		return nil
	}
	var out []int
	for pid, e := range t {
		if e.Pgid == pgid {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// StopTree freezes the tree under roots with SIGSTOP, walking the table again
// for children forked while it froze, then kills every member it froze and
// waits up to wait for them to go. It returns the members still there,
// sorted. It never signals a process group: a group id can outlive the
// processes hull started in it.
//
// Every member is kept with the start time the table gave when it was found.
// A member whose pid later shows another start, or none, has exited: its pid
// is never signalled again, and a process that took the pid over is not
// added back. A frozen process cannot exit on its own, so its pid stays its
// own until the SIGKILL. A table that cannot be read returns the roots as
// survivors with the error.
func StopTree(roots []int, wait time.Duration) (survivors []int, err error) {
	self := os.Getpid()
	tree := map[int]string{}
	gone := map[int]bool{}
	failed := func(err error) ([]int, error) {
		out := slices.Clone(roots)
		slices.Sort(out)
		return slices.Compact(out), err
	}
	// prune drops the members whose pid no longer carries the recorded start.
	prune := func(t map[int]Entry) {
		for pid, start := range tree {
			if e, ok := t[pid]; !ok || e.Start != start {
				delete(tree, pid)
				gone[pid] = true
			}
		}
	}

	for walk := 0; walk < MaxWalks; walk++ {
		t, err := readTable()
		if err != nil {
			return failed(err)
		}
		prune(t)
		added := false
		var queue []int
		freeze := func(pid int) {
			e, ok := t[pid]
			if !ok || pid <= 1 || pid == self || gone[pid] {
				return
			}
			if _, member := tree[pid]; member {
				return
			}
			tree[pid] = e.Start
			_ = kill(pid, unix.SIGSTOP)
			queue = append(queue, pid)
			added = true
		}
		if walk == 0 {
			// A root missing from the first table has exited; its pid is
			// not looked at again.
			for _, pid := range roots {
				freeze(pid)
			}
		}
		children := map[int][]int{}
		for pid, e := range t {
			children[e.PPID] = append(children[e.PPID], pid)
		}
		for pid := range tree {
			queue = append(queue, pid)
		}
		for len(queue) > 0 {
			pid := queue[0]
			queue = queue[1:]
			for _, child := range children[pid] {
				freeze(child)
			}
		}
		if !added {
			break
		}
	}

	t, err := readTable()
	if err != nil {
		return failed(err)
	}
	prune(t)
	for pid := range tree {
		_ = kill(pid, unix.SIGKILL)
	}

	deadline := time.Now().Add(wait)
	for {
		t, err := readTable()
		if err != nil {
			return failed(err)
		}
		prune(t)
		if len(tree) == 0 {
			return nil, nil
		}
		if !time.Now().Before(deadline) {
			left := make([]int, 0, len(tree))
			for pid := range tree {
				left = append(left, pid)
			}
			slices.Sort(left)
			return left, nil
		}
		time.Sleep(pollInterval)
	}
}

// formatStart writes a start time as StartTime returns it.
func formatStart(tv unix.Timeval) string {
	return fmt.Sprintf("%d.%06d", tv.Sec, tv.Usec)
}
