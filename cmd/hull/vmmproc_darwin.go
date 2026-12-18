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
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// strayVMMHint is how to look for a VMM no record names.
const strayVMMHint = "check for a stray process with `ps ax | grep vz-runner`"

// requestVMMStop asks the VMM of a running instance to stop its guest.
// SIGTERM: vz-runner traps it and calls VZVirtualMachine.requestStop, and
// QEMU and hvi exit cleanly on it. Sending a signal does not wait, so the
// stop's deadline has nothing to bound here.
func requestVMMStop(_ *store.Store, state *store.InstanceState, _ time.Time) error {
	return syscall.Kill(state.PID, syscall.SIGTERM)
}

// secondVMMStop is the stage stop takes after SIGTERM, before SIGKILL. A
// VMM that SIGTERM did not stop has nothing else to be asked, so there is
// none.
var secondVMMStop func(state *store.InstanceState, deadline time.Time) error

// killVMM ends a VMM with SIGKILL. A process that is already gone is not an
// error.
func killVMM(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// vmmAlive reports whether a signal can still be sent to pid.
func vmmAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// waitForExit polls until the process is gone or the timeout elapses.
func waitForExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// vmmProcessMatches reports whether pid's argv looks like one of our VMMs,
// guarding stop against pid reuse after a VMM crash.
// reapOrphanVMM finds and kills a VMM that was spawned but never had its pid
// recorded, and reports whether it killed one.
//
// The record is written before the spawn precisely so this is possible: a run
// killed between Start() and the pid write leaves "starting" with pid 0 and a
// live VMM. Without this, stop marked that record stopped, rm deleted the
// instance directory -- which is the running VM's rootfs, disk image and log --
// and the name went back into circulation while the VM was still up. The
// process outlived all three.
//
// The match is the whole recorded argv, not a pid and not a substring. A pid is
// exactly what we do not have, and a substring risks killing something else on
// a busy machine; argv is what we recorded, it is unique per instance because
// it carries that instance's own paths, and requiring all of it means a
// coincidence cannot satisfy it.
func reapOrphanVMM(s *store.Store, state *store.InstanceState) bool {
	if len(state.CmdLine) == 0 {
		return false
	}
	want := strings.Join(state.CmdLine, " ")
	// -ww so long argv is not truncated to the terminal width; the paths that
	// make this unique are at the end of the line.
	out, err := exec.Command("/bin/ps", "-axww", "-o", "pid=,command=").Output()
	if err != nil {
		return false
	}
	killed := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		pidStr, cmd, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if strings.TrimSpace(cmd) != want {
			continue
		}
		pid, perr := strconv.Atoi(pidStr)
		if perr != nil || pid <= 0 {
			continue
		}
		// Re-check immediately before signalling.
		//
		// The decision to reap comes from a record read before the `ps` above,
		// and that `ps` costs about 50ms on a busy machine. In that window the
		// instance can finish starting and be recorded "running", or the pid can
		// be recycled. The path this replaced re-verified per pid before
		// signalling; the first version of this one did not, and went straight
		// from a stale snapshot to SIGKILL.
		//
		// Two questions, both cheap: is this still one of our VMMs, and does the
		// record still say nobody owns it?
		if !processIsAVMM(pid, nil) {
			log.Debugf("instance %s: pid %d is no longer one of our VMMs; not signalling it",
				state.ID, pid)
			continue
		}
		if fresh, ferr := s.GetInstance(state.ID); ferr == nil &&
			(fresh.PID > 0 || fresh.Status == "running") {
			log.Warnf("instance %s finished starting while we were looking for its VMM "+
				"(pid %d is now recorded); leaving it alone", state.ID, fresh.PID)
			return false
		}
		log.Warnf("instance %s: found a VMM (pid %d) that was started but never recorded; "+
			"killing it", state.ID, pid)
		if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr != nil {
			log.Warnf("instance %s: could not kill pid %d: %v", state.ID, pid, kerr)
			continue
		}
		killed = true
	}
	return killed
}

func vmmProcessMatches(pid int) bool {
	return processIsAVMM(pid, nil)
}

// vmmRecordMatches is vmmProcessMatches for the pid of a record. The pid is
// all it checks.
func vmmRecordMatches(state *store.InstanceState) bool {
	return vmmProcessMatches(state.PID)
}

// matchRecordedVMM is processIsAVMM as a vmmMatch. ps answers for every pid
// it is asked about, so a macOS VMM is never unknown.
func matchRecordedVMM(pid int, state *store.InstanceState) (vmmMatch, error) {
	if processIsAVMM(pid, state) {
		return vmmRecorded, nil
	}
	return vmmNotRecorded, nil
}

// matchRecordForKill is vmmRecordMatches as a vmmMatch, for `rm --force`.
func matchRecordForKill(state *store.InstanceState) (vmmMatch, error) {
	if vmmRecordMatches(state) {
		return vmmRecorded, nil
	}
	return vmmNotRecorded, nil
}

// killRecordedVMM ends the VMM of a record, as killVMM ends a pid.
func killRecordedVMM(state *store.InstanceState) error {
	return killVMM(state.PID)
}

// vmmExecutables are the program names hull spawns as a VMM.
//
// Matched against argv[0]'s BASE NAME, never as a substring of the whole
// command line. The substring form killed an innocent process on a developer
// machine: an ordinary `tail -f /tmp/vz-runner-notes.log` matched
// "vz-runner", and a stale record pointing at its recycled pid was enough for
// `hull stop` to SIGTERM and then SIGKILL it. Any editor, grep or log tail
// whose arguments happen to mention one of these three strings was a target,
// and so was hull itself.
var vmmExecutables = map[string]bool{
	"vz-runner": true,
	"hvi":       true,
}

// vmmExecutablePrefixes covers the qemu family, whose binary name carries the
// architecture: qemu-system-aarch64, qemu-system-x86_64.
var vmmExecutablePrefixes = []string{"qemu-system-"}

// processIsAVMM reports whether pid is one of our VMMs, and -- when a record is
// given -- whether it is the VMM that record describes.
//
// The started-at check is what defeats pid reuse, which nothing here had before:
// a pid recycled after our VMM died belongs to a process that necessarily
// STARTED LATER than the instance record says the VMM did. A few seconds of
// slack absorbs clock granularity without admitting a process minted minutes
// afterwards.
func processIsAVMM(pid int, state *store.InstanceState) bool {
	if pid <= 0 {
		return false
	}
	out, err := exec.Command("/bin/ps", "-p", strconv.Itoa(pid), "-o", "lstart=,command=").Output()
	if err != nil {
		return false
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return false
	}
	// ps prints lstart as a fixed 24-character date, then the command.
	const lstartLen = 24
	if len(line) <= lstartLen {
		return false
	}
	started, cmdline := strings.TrimSpace(line[:lstartLen]), strings.TrimSpace(line[lstartLen:])

	fields := strings.Fields(cmdline)
	if len(fields) == 0 {
		return false
	}
	base := filepath.Base(fields[0])
	isVMM := vmmExecutables[base]
	if !isVMM {
		for _, prefix := range vmmExecutablePrefixes {
			if strings.HasPrefix(base, prefix) {
				isVMM = true
				break
			}
		}
	}
	if !isVMM {
		return false
	}
	if state == nil {
		return true
	}
	// If the record carries the argv we spawned, that is the strongest signal
	// available and it costs nothing to use.
	if len(state.CmdLine) > 0 && strings.Join(state.CmdLine, " ") == cmdline {
		return true
	}
	if state.StartTime.IsZero() {
		return true
	}
	// ParseInLocation, not Parse: `ps -o lstart=` prints LOCAL wall-clock time
	// with no zone, and parsing it as UTC makes every process look
	// (UTC-offset) hours out. On a UTC+3 machine that made every live VMM
	// appear to have started three hours in the future, so the reuse check
	// rejected it and stop refused to signal a VM it should have stopped.
	when, perr := time.ParseInLocation("Mon Jan  2 15:04:05 2006", started, time.Local)
	if perr != nil {
		// Unparseable: fall back to the name match rather than refusing to act
		// at all, and say so in the log rather than silently.
		log.Debugf("could not parse the start time %q for pid %d: %v", started, pid, perr)
		return true
	}
	return !when.After(state.StartTime.Add(5 * time.Second))
}
