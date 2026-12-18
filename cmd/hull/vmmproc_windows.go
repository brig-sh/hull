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
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

// An hvi process is identified by three things together, none of which a
// recycled pid can have: its image is hvi.exe, its image path is the file
// the record's command line starts with (compared after the system has
// resolved both), and it was created no later than a few seconds after the
// record was written. hviPath only hands out a file named hvi.exe, so the
// name check holds for any record hull wrote.

// strayVMMHint is how to look for a VMM no record names.
const strayVMMHint = "check for a stray hvi.exe with `tasklist /fi \"imagename eq hvi.exe\" /v`"

// vmmImageName is the program hull spawns as a VMM on Windows.
const vmmImageName = "hvi.exe"

// startSlack is how long after the record's start time a process may have
// been created and still be the VMM that record describes. The record is
// written before the spawn; a process that is minutes younger is a reused
// pid. The same slack the macOS check uses.
const startSlack = 5 * time.Second

// stillActive is the exit code GetExitCodeProcess reports for a running
// process.
const stillActive = 259

// procInfo is what hull asks the system about a process.
type procInfo struct {
	image   string
	created time.Time
	active  bool
}

// queryProcess reads a process's image path, creation time and whether it
// is still running. It fails when the pid names no process, or one this
// user cannot open.
func queryProcess(pid int) (procInfo, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return procInfo{}, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return queryHandle(h, pid)
}

// queryHandle is queryProcess on a handle opened with
// PROCESS_QUERY_LIMITED_INFORMATION.
func queryHandle(h windows.Handle, pid int) (procInfo, error) {
	// An exited process whose handle someone still holds has no image path
	// to ask for, so whether it runs is asked first.
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return procInfo{}, fmt.Errorf("exit code of process %d: %w", pid, err)
	}
	var info procInfo
	if code != stillActive {
		return info, nil
	}
	info.active = true

	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return procInfo{}, fmt.Errorf("image path of process %d: %w", pid, err)
	}
	info.image = windows.UTF16ToString(buf[:size])

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return procInfo{}, fmt.Errorf("times of process %d: %w", pid, err)
	}
	info.created = time.Unix(0, creation.Nanoseconds())
	return info, nil
}

// canonicalPath returns the path the system itself names p by: 8.3 short
// names expanded, junctions and symbolic links followed, subst and mapped
// drives resolved to their volume. A path that cannot be opened is returned
// cleaned, so two spellings of a file that does not exist still compare by
// their text.
func canonicalPath(p string) string {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return filepath.Clean(p)
	}
	h, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return filepath.Clean(p)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || int(n) > len(buf) {
		return filepath.Clean(p)
	}
	final := windows.UTF16ToString(buf[:n])
	switch {
	case strings.HasPrefix(final, `\\?\UNC\`):
		final = `\\` + final[len(`\\?\UNC\`):]
	case strings.HasPrefix(final, `\\?\`):
		final = final[len(`\\?\`):]
	}
	return filepath.Clean(final)
}

// sameImagePath compares two Windows paths by the file they name: case,
// separators, short names, junctions and drive substitution do not matter.
func sameImagePath(a, b string) bool {
	return strings.EqualFold(canonicalPath(a), canonicalPath(b))
}

// processIsAVMM reports whether pid is a running hvi.exe and, when a record
// is given, the one that record describes. A process that cannot be
// examined is not reported as one; a caller that must not take that for
// "gone" asks matchRecordedVMM.
func processIsAVMM(pid int, state *store.InstanceState) bool {
	m, _ := matchRecordedVMM(pid, state)
	return m == vmmRecorded
}

// queryProcessFn is queryProcess, replaced by a test that needs a process
// this user cannot open.
var queryProcessFn = queryProcess

// matchRecordedVMM is processIsAVMM with a third answer. A pid that names
// no process is vmmNotRecorded. Any other failure to examine the process,
// ERROR_ACCESS_DENIED for one of another user's above all, is vmmUnknown
// with the error: the process exists, and whether it is the VM is not
// known, so it must not be marked stopped or have its directory removed.
func matchRecordedVMM(pid int, state *store.InstanceState) (vmmMatch, error) {
	if pid <= 0 {
		return vmmNotRecorded, nil
	}
	info, err := queryProcessFn(pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return vmmNotRecorded, nil
		}
		return vmmUnknown, fmt.Errorf("cannot examine process %d: %w", pid, err)
	}
	if !info.active || !isTheVMM(info, state) {
		return vmmNotRecorded, nil
	}
	return vmmRecorded, nil
}

// matchRecordForKill is matchRecordedVMM for the pid of a record, for
// `rm --force`.
func matchRecordForKill(state *store.InstanceState) (vmmMatch, error) {
	return matchRecordedVMM(state.PID, state)
}

// isTheVMM reports whether a running process is an hvi.exe and, when a
// record is given, the one that record describes: its image is the file the
// record's command line starts with, and it was created no later than the
// record's start time plus startSlack.
func isTheVMM(info procInfo, state *store.InstanceState) bool {
	if !strings.EqualFold(filepath.Base(info.image), vmmImageName) {
		return false
	}
	if state == nil {
		return true
	}
	if len(state.CmdLine) > 0 && !sameImagePath(state.CmdLine[0], info.image) {
		return false
	}
	if state.StartTime.IsZero() {
		return true
	}
	return !info.created.After(state.StartTime.Add(startSlack))
}

// vmmAlive reports whether the process is running. A process this user
// cannot open is reported alive: hull only asks about its own children,
// and an error is no proof of absence.
func vmmAlive(pid int) bool {
	info, err := queryProcess(pid)
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	return info.active
}

// waitForExit waits until the process is gone or the timeout elapses.
func waitForExit(pid int, timeout time.Duration) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// Nothing with that pid to wait for. Access denied is a process of
		// somebody else's, which is not gone.
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ms := uint32(timeout / time.Millisecond)
	if timeout < 0 {
		ms = 0
	}
	ev, err := windows.WaitForSingleObject(h, ms)
	return err == nil && ev == windows.WAIT_OBJECT_0
}

// warnOnce keeps the missing-stop-channel warning to one a process.
var warnOnce sync.Once

// requestConsoleStop is the second stage of a stop: hvi reacts to a
// console control event and to nothing else a detached process can
// receive, so hull sends CTRL_BREAK to the console hvi owns, from a
// short-lived helper. hvi then stops the VM at once. It is not a shutdown:
// the guest is not told, so its ext4 is not unmounted. why says what made
// the stop come to this stage, for the warning. The helper is ended at
// deadline, the end of the stop's budget.
//
// The event goes only to an hvi the record says leads a process group of
// its own. A foreground hvi shares the user's console and group, and the
// event, sent to a group id that is no group, would reach every process on
// that console, the user's shell among them. Such a run gets an error here
// and stop ends it with TerminateProcess.
func requestConsoleStop(state *store.InstanceState, why string, deadline time.Time) error {
	if !state.VMMGroupLeader {
		return fmt.Errorf("hvi (pid %d) shares a console with the run that started it, "+
			"so no console event can reach it alone", state.PID)
	}
	warnOnce.Do(func() {
		log.Warn(why + ", and hvi has no stop channel on Windows that shuts the guest " +
			"down: the VM is stopped without the guest unmounting its disks")
	})
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := runCtrlEventHelper(ctx, state); err != nil {
		return fmt.Errorf("hvi has no stop channel on Windows and the console event failed: %w", err)
	}
	return nil
}

// killRecordedVMM ends the VMM a record describes with TerminateProcess.
// The process is opened once, its identity is checked on that handle against
// the record (image name, image path and creation time, as stop and ps check
// it), and the same handle is terminated, so a pid that is recycled between
// the check and the kill cannot be the one terminated. A process that is
// already gone is not an error. A process that is not the record's VMM is
// refused and left running.
func killRecordedVMM(state *store.InstanceState) error {
	pid := state.PID
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return fmt.Errorf("open process %d to terminate it: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	info, err := queryHandle(h, pid)
	if err != nil {
		return fmt.Errorf("identify process %d: %w", pid, err)
	}
	if !info.active {
		return nil
	}
	if !isTheVMM(info, state) {
		return fmt.Errorf("process %d is not the hvi.exe recorded for this instance, not terminating it", pid)
	}
	if err := windows.TerminateProcess(h, 1); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !vmmAlive(pid) {
			return nil
		}
		return fmt.Errorf("terminate process %d: %w", pid, err)
	}
	return nil
}

// killVMM ends hvi with TerminateProcess. The image name is checked again
// right before, so a pid recycled since the caller looked is not terminated.
// It is for a caller with no record. A process that is already gone is not an
// error.
func killVMM(pid int) error {
	if !processIsAVMM(pid, nil) {
		if vmmAlive(pid) {
			return fmt.Errorf("process %d is not an hvi.exe, not terminating it", pid)
		}
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return fmt.Errorf("open process %d to terminate it: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := windows.TerminateProcess(h, 1); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !vmmAlive(pid) {
			return nil
		}
		return fmt.Errorf("terminate process %d: %w", pid, err)
	}
	return nil
}

// reapOrphanVMM ends the VMM of a record that never got its pid, and
// reports whether it ended one. The run named a job for the instance before
// it started hvi, and hvi holds a handle to it, so the job is found by name
// and everything in it terminated.
func reapOrphanVMM(s *store.Store, state *store.InstanceState) bool {
	job, err := openJob(jobObjectName(s.RootDir(), state.ID))
	if err != nil {
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			log.Warnf("instance %s: could not look for its job object: %v", state.ID, err)
		}
		return false
	}
	defer func() { _ = windows.CloseHandle(job) }()

	var list struct {
		assigned, listed uint32
		pids             [16]uintptr
	}
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&list)), uint32(unsafe.Sizeof(list)), nil); err != nil &&
		!errors.Is(err, windows.ERROR_MORE_DATA) {
		log.Warnf("instance %s: could not list its job object: %v", state.ID, err)
		return false
	}
	if list.assigned == 0 {
		return false
	}
	// The same re-check the macOS reaper makes: the record was read before
	// the search, and the instance may have finished starting since.
	if fresh, ferr := s.GetInstance(state.ID); ferr == nil &&
		(fresh.PID > 0 || fresh.Status == "running") {
		log.Warnf("instance %s finished starting while we were looking for its VMM "+
			"(pid %d is now recorded); leaving it alone", state.ID, fresh.PID)
		return false
	}
	log.Warnf("instance %s: found a VMM that was started but never recorded; terminating it", state.ID)
	if err := terminateJob(job, 1); err != nil {
		log.Warnf("instance %s: could not terminate its job object: %v", state.ID, err)
		return false
	}
	return true
}
