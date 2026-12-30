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

package main

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/hypervisors"
	"github.com/brig-sh/hull/pkg/store"
)

// exitUnsupported is the exit status of a command that this platform or
// backend cannot carry out.
const exitUnsupported = 7

// unsupportedError is that refusal. It does not implement cli.ExitCoder,
// which would have the CLI library exit from inside Run; fatal reads it.
type unsupportedError string

func (e unsupportedError) Error() string { return "unsupported: " + string(e) }

// exitStatus is the status hull ends with for err, and the line it prints.
func exitStatus(err error) (int, string) {
	var unsupported unsupportedError
	if errors.As(err, &unsupported) {
		return exitUnsupported, unsupported.Error()
	}
	return 1, fmt.Sprintf("error: %v", err)
}

var errPaused = errors.New("instance is paused: resume it first")

// requireNotPaused refuses what needs the guest to run, when the record says
// paused or the VMM reads as paused. So it also refuses a VMM that something
// else has continued, until hull resume corrects the record. It never resumes.
func requireNotPaused(proc vmmProcess, state *store.InstanceState) error {
	if !state.Paused && !readsPaused(proc, state) {
		return nil
	}
	if !pauseBackend(state.Backend) {
		// hull resume refuses this backend, so do not point at it.
		return fmt.Errorf("instance's VMM process %d is stopped, or its state cannot be read, and hull cannot resume this backend: if it is stopped, continue it with kill -CONT %d", state.PID, state.PID)
	}
	return errPaused
}

// killIfPaused ends the VMM for stop unless its process positively reads as
// running, whatever the record says, and reports whether it took that path.
// The caller has checked the pid's identity.
func killIfPaused(proc vmmProcess, state *store.InstanceState) (bool, error) {
	if stopped, err := proc.stopped(state.PID); err == nil && !stopped {
		return false, nil
	}
	return true, killVMM(proc, state.ID, state.PID)
}

// vmmProcess is how hull looks at and signals an instance's VMM process. It
// is an interface so that the signal paths can be tested on every platform.
type vmmProcess interface {
	// isVMM reports whether pid is still a VMM, and, when state is given,
	// the VMM that the record describes. Nothing is signalled without it.
	isVMM(pid int, state *store.InstanceState) bool
	signal(pid int, sig syscall.Signal) error
	// stopped reads the process state back. It fails when there is no live
	// process to read.
	stopped(pid int) (bool, error)
	waitExit(pid int, timeout time.Duration) bool
}

// pauseBackend reports whether instances of a backend can be paused, on a
// platform where pausePlatform is true.
func pauseBackend(backend string) bool {
	return backend == string(hypervisors.HviVmm)
}

func pauseCommand() *cli.Command {
	return &cli.Command{
		Name:      "pause",
		Usage:     "pause a running hvi instance",
		ArgsUsage: "<id>",
		Action:    pauseAction(true),
	}
}

func resumeCommand() *cli.Command {
	return &cli.Command{
		Name:      "resume",
		Usage:     "resume a paused hvi instance",
		ArgsUsage: "<id>",
		Action:    pauseAction(false),
	}
}

// setPaused stops the instance's VMM when pause is true and continues it
// otherwise. The record is written only from what the process reads back.
// When the process is already in the wanted state, nothing is signalled and
// only the record is corrected.
func setPaused(s *store.Store, proc vmmProcess, instanceID string, pause bool, timeout time.Duration) error {
	state, err := s.GetInstance(instanceID)
	if err != nil {
		return instanceReadError(instanceID, err)
	}
	if state.Status != "running" || state.PID <= 0 {
		return fmt.Errorf("instance %s is not running (status: %s)", instanceID, state.Status)
	}
	if !pauseBackend(state.Backend) {
		return unsupportedError("backend_no_pause")
	}

	stopped, signalled, err := signalPaused(proc, state, pause, timeout)
	if err != nil {
		return err
	}
	pid := state.PID

	if err := recordPaused(s, instanceID, pid, stopped); err != nil {
		if signalled || stopped {
			return mayBeStopped(instanceID, err)
		}
		return err
	}
	if stopped != pause {
		return mayBeStopped(instanceID, fmt.Errorf("%s not confirmed", pauseVerb(pause)))
	}
	return nil
}

// pauseVerb is the word for what setPaused was asked to do.
func pauseVerb(pause bool) string {
	if pause {
		return "pause"
	}
	return "resume"
}

// signalPaused stops the VMM of a running instance when pause is true and
// continues it otherwise, then reads the process state back until it shows
// the wanted state or timeout passes. It returns the state last read and
// whether it sent a signal. When the process is already in the wanted state
// it signals nothing. A failure after the signal says that the VMM may be
// stopped.
func signalPaused(proc vmmProcess, state *store.InstanceState, pause bool, timeout time.Duration) (stopped, signalled bool, err error) {
	verb, sig := pauseVerb(pause), syscall.SIGCONT
	if pause {
		sig = syscall.SIGSTOP
	}
	instanceID, pid := state.ID, state.PID
	stopped, readErr := proc.stopped(pid)
	// Checked after the read and right before the signal, so that a recycled
	// pid is never signalled. A dead VMM reads as stopped, as ps reports it.
	if !proc.isVMM(pid, state) {
		return false, false, fmt.Errorf("instance %s is not running (status: stopped)", instanceID)
	}
	if readErr != nil {
		return false, false, fmt.Errorf("%s not confirmed: %w", verb, readErr)
	}
	if stopped == pause {
		return stopped, false, nil
	}
	if err := proc.signal(pid, sig); err != nil {
		return stopped, false, fmt.Errorf("failed to %s instance %s (pid %d): %w", verb, instanceID, pid, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		stopped, readErr = proc.stopped(pid)
		if (readErr == nil && stopped == pause) || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Nothing was read, so there is nothing to record.
	if readErr != nil {
		return false, true, mayBeStopped(instanceID, fmt.Errorf("%s not confirmed: %w", verb, readErr))
	}
	return stopped, true, nil
}

// mayBeStopped adds to a failure that can leave the VMM stopped how to
// continue it. hull does not send SIGCONT on its own to undo such a pause.
func mayBeStopped(instanceID string, err error) error {
	return fmt.Errorf("%w; the VMM may be stopped, and \"hull resume %s\" continues it", err, instanceID)
}

// recordPaused writes Paused on a fresh copy of the record, so that a stop or
// a new boot that happened meanwhile is not written over.
func recordPaused(s *store.Store, instanceID string, pid int, paused bool) error {
	state, err := s.GetInstance(instanceID)
	if err != nil {
		return instanceReadError(instanceID, err)
	}
	if state.Status != "running" || state.PID != pid {
		return fmt.Errorf("instance %s is not running (status: %s)", instanceID, state.Status)
	}
	if state.Paused == paused {
		return nil
	}
	state.Paused = paused
	return s.SaveInstance(state)
}

// readsPaused reports whether an instance's VMM process reads as paused, which
// is what ps and inspect say. The process is the truth and the record only a
// hint: a stopped VMM is paused even if the record says otherwise. A VMM whose
// state cannot be read is taken as paused too.
func readsPaused(proc vmmProcess, state *store.InstanceState) bool {
	if state.Status != "running" || state.PID <= 0 || !proc.isVMM(state.PID, state) {
		return false
	}
	stopped, err := proc.stopped(state.PID)
	return err != nil || stopped
}

// killVMM sends SIGKILL, and never SIGCONT first: a paused guest then runs no
// further instruction. It returns once the process is gone, so that nothing
// is deleted from under a VMM that may still be writing.
func killVMM(proc vmmProcess, instanceID string, pid int) error {
	if err := proc.signal(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("failed to kill VMM for %s (pid %d): %w", instanceID, pid, err)
	}
	if !proc.waitExit(pid, forceKillGrace) {
		return fmt.Errorf("VMM for %s (pid %d) is still alive after SIGKILL; "+
			"refusing to delete its directory while it may still be writing to it",
			instanceID, pid)
	}
	return nil
}

// forceKillVMM ends the VMM recorded for an instance, but only once it has
// confirmed that the recorded pid is still that VMM.
//
// The pid in state.json is evidence of nothing on its own: the kernel recycles
// pid numbers, so after a host reboot or a crashed VMM that number names some
// unrelated process belonging to the same user -- an editor, a browser, the
// shell running hull. Signalling it unconditionally is what `rm --force` used
// to do, which made it a way to SIGKILL an arbitrary host process. `stop` and
// `checkpoint` both check the identity before signalling; this path simply
// never did.
func forceKillVMM(proc vmmProcess, instanceID string, pid int) error {
	if !proc.isVMM(pid, nil) {
		// Nothing of ours is there any more, so there is nothing to kill and
		// the record is stale: removing it is exactly what was asked for.
		log.Debugf("instance %s: pid %d is not one of our VMMs, not signalling it", instanceID, pid)
		return nil
	}

	log.Debugf("Force stopping instance %s (pid %d)", instanceID, pid)
	return killVMM(proc, instanceID, pid)
}
