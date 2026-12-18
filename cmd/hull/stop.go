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

//go:build darwin || windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/internal/qmp"
	"github.com/brig-sh/hull/pkg/store"
)

// markStopped records a deliberate stop: the instance ended, and it ended
// because someone asked. Every stop path goes through here so the
// StoppedByUser marker cannot be forgotten on one of them — the project
// supervisor refuses to restart a service carrying it, so a path that
// skipped it would have its stop undone within a poll.
// markIntent persists "a person asked for this" without touching Status, so
// the supervisor sees the marker for the whole duration of the stop.
//
// The marker goes onto the record as it is now, read again, and state takes
// that record: the copy the stop read first may predate a save of the run's,
// as a process instance's run saves its pid after its starting record, and
// saving that copy would put the pid-less record back. A process instance's
// run saves under its start lock, so the read and the save are made under it.
// afterStopRead runs once stopInstanceIn has read the record, a seam so a
// test can land a run's save between that read and the stop's first write.
var afterStopRead = func() {}

func markIntent(s *store.Store, state *store.InstanceState) {
	if state.StoppedByUser {
		return
	}
	if state.Isolation == isolation.Process {
		if unlock, err := lockProcessStart(s, state.ID); err == nil {
			defer unlock()
		} else {
			log.Debugf("instance %s: %v", state.ID, err)
		}
	}
	if cur, err := s.GetInstance(state.ID); err == nil {
		*state = *cur
	}
	state.StoppedByUser = true
	_ = s.SaveInstance(state)
}

// clearIntent undoes markIntent when the stop did not finish, so a failed
// stop cannot leave a service permanently exempt from its restart policy.
func clearIntent(s *store.Store, instanceID string) {
	st, err := s.GetInstance(instanceID)
	if err != nil || !st.StoppedByUser || st.Status == "stopped" {
		return
	}
	st.StoppedByUser = false
	_ = s.SaveInstance(st)
}

func markStopped(s *store.Store, state *store.InstanceState, clearPID bool) {
	state.Status = "stopped"
	state.ExitedAt = time.Now()
	state.StoppedByUser = true
	if clearPID {
		state.PID = 0
	}
	_ = s.SaveInstance(state)
	// A detached VM (compose service, agent sandbox) reports its
	// lifetime here -- nothing was attached to observe the exit. Guarded
	// to fire once, so a foreground run that is also `stop`ped does not
	// double-report.
	sendEndOnce(s, state)
}

func stopInstance(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args()
	if args.Len() == 0 {
		return errors.New("instance ID required")
	}
	s, err := globalStore(cmd)
	if err != nil {
		return err
	}
	return stopInstanceIn(s, args.First(), int(cmd.Int("timeout")))
}

// stopInstanceIn is stopInstance without the CLI plumbing, so the signal
// paths can be exercised by a test. Every path that ends an instance here
// goes through markStopped: a path that skipped it would have its stop
// undone by the project supervisor within one poll.
func stopInstanceIn(s *store.Store, instanceID string, timeoutSecs int) error {
	timeout := int64(timeoutSecs)

	state, err := s.GetInstance(instanceID)
	if err != nil {
		return instanceReadError(instanceID, err)
	}
	afterStopRead()
	// Refused before anything is written: a record this hull does not know
	// the isolation of is not stopped as either kind.
	iso, err := recordedIsolation(state)
	if err != nil {
		return err
	}

	// A process instance's record can say stopped while a process of it is
	// left: one an exec started outlived the run's, or one would not die at
	// the last stop. The record is not the word on it; its processes are.
	stoppedButAlive := false
	if iso == isolation.Process && state.Status == "stopped" {
		if stoppedButAlive, err = instanceAlive(s, state); err != nil {
			return err
		}
	}

	if state.Status == "stopped" && !stoppedButAlive {
		// Still record the intent. The natural operator sequence is: the
		// service crashed, 'ps' reaped the record, and 'stop' is run to keep
		// it down -- and without the marker the supervisor undoes that at the
		// next tick.
		if !state.StoppedByUser {
			state.StoppedByUser = true
			if state.ExitedAt.IsZero() {
				state.ExitedAt = time.Now()
			}
			_ = s.SaveInstance(state)
		}
		fmt.Printf("Instance %s is already stopped\n", instanceID)
		return nil
	}

	// A creating record is a pull still inside runInstance. It has no pid
	// because no VMM has been spawned, and marking it stopped would be a
	// lie: launch builds a fresh record and overwrites this one, then boots.
	// There is nothing here to signal. The hull process still pulling is
	// what has to be interrupted.
	if state.Status == store.StatusCreating {
		return fmt.Errorf("instance %s is still being created; there is no VMM to stop", instanceID)
	}

	// Record the intent before the first signal, not after the VM is
	// confirmed dead: the gap between them is one poll interval wide, and the
	// supervisor restarts a service it sees dead without a marker. Status is
	// deliberately left alone until the process really ends -- claiming
	// "stopped" on a live VM would invite a duplicate boot.
	markIntent(s, state)
	// If this stop does not complete, the marker must not linger: it is the
	// only thing standing between a crashed service and its restart policy,
	// and nothing else in the codebase ever clears it.
	stopped := false
	defer func() {
		if !stopped {
			clearIntent(s, instanceID)
		}
	}()

	if iso == isolation.Process {
		// A process instance has no VMM to ask: its whole tree is frozen,
		// then killed. A "starting" record with no pid is a run that died
		// before recording one; its processes are still found by the group,
		// the exec records and the instance token.
		pidless := state.PID <= 0 && state.Status == store.StatusStarting
		if pidless {
			log.Warnf("instance %s never got past starting, so no pid was recorded; "+
				"marking it stopped", instanceID)
		}
		// The kill is not graceful, so --timeout only bounds the wait for
		// the killed processes to go; a zero would report every one of them.
		wait := max(time.Duration(timeout)*time.Second, time.Second)
		err := processStop(s, state, wait)
		stopped = true
		if err != nil {
			return err
		}
		if pidless {
			fmt.Printf("Instance %s marked as stopped\n", instanceID)
		} else {
			fmt.Printf("Instance %s stopped\n", instanceID)
		}
		return nil
	}

	if state.PID <= 0 {
		// A record still at "starting" with no pid is a run that died between
		// spawning its VMM and recording the pid, so there may well be a live
		// VMM here that this stop cannot reach. Marking it stopped is still
		// right -- it keeps the supervisor off it and lets `rm` proceed -- but
		// saying nothing would imply the host is clean, which it may not be.
		if state.Status == store.StatusStarting {
			// Telling the operator to go and grep for it was the wrong answer:
			// we recorded the argv before the spawn for exactly this case, so
			// look for it ourselves.
			if reapOrphanVMM(s, state) {
				log.Warnf("instance %s never got past starting; a VMM it had already "+
					"spawned was still running and has been killed", instanceID)
			} else {
				log.Warnf("instance %s never got past starting, so no pid was recorded; "+
					"marking it stopped. No matching VMM process was found", instanceID)
			}
		}
		markStopped(s, state, false)
		stopped = true
		fmt.Printf("Instance %s marked as stopped\n", instanceID)
		return nil
	}

	// --timeout is the TOTAL graceful budget (docker semantics): the QMP
	// stage and the SIGTERM stage split whatever remains, instead of each
	// getting the full value (which made the worst case ~2x the timeout).
	budgetDeadline := time.Now().Add(time.Duration(timeout) * time.Second)

	// Verify the recorded pid still belongs to our VMM before signaling —
	// a crashed VMM plus pid reuse would otherwise TERM an innocent process.
	// A process that cannot be examined is neither: it is not signalled,
	// and the record is not marked stopped while a VM may still be running.
	switch m, err := matchRecordedVMM(state.PID, state); m {
	case vmmNotRecorded:
		markStopped(s, state, true)
		stopped = true
		fmt.Printf("Instance %s stopped (process already gone)\n", instanceID)
		return nil
	case vmmUnknown:
		return fmt.Errorf("instance %s: cannot tell whether pid %d is still its VMM, "+
			"so it is neither stopped nor marked stopped: %w", instanceID, state.PID, err)
	}

	// Try graceful shutdown via QMP first
	if state.QMPSocket != "" {
		log.Debugf("Attempting graceful shutdown via QMP")
		qmpClient, err := qmp.Dial(state.QMPSocket, 5*time.Second)
		if err == nil {
			defer func() { _ = qmpClient.Close() }()
			if err := qmpClient.SystemPowerdown(); err == nil {
				if waitForExit(state.PID, time.Until(budgetDeadline)/2) {
					markStopped(s, state, true)
					stopped = true
					fmt.Printf("Instance %s stopped\n", instanceID)
					return nil
				}
				// Timeout - fall through to SIGTERM/SIGKILL
				log.Warnf("QMP shutdown timeout for instance %s", instanceID)
			}
		}
	}

	// Graceful shutdown via SIGTERM: vz-runner traps it and calls
	// VZVirtualMachine.requestStop (ACPI-style), and QEMU also exits
	// cleanly. Previously the Vz path went straight to SIGKILL.
	log.Debugf("Sending SIGTERM to PID %d", state.PID)
	if err := requestVMMStop(s, state, budgetDeadline); err == nil {
		// Where the host has a second stage, the guest gets half of what
		// is left and the second stage the rest, so --timeout stays the
		// whole budget.
		guestDeadline := stageDeadline(time.Now(), budgetDeadline, secondVMMStop != nil)
		if waitForExit(state.PID, time.Until(guestDeadline)) {
			markStopped(s, state, true)
			stopped = true
			fmt.Printf("Instance %s stopped\n", instanceID)
			return nil
		}
		if secondVMMStop != nil && time.Now().Before(budgetDeadline) {
			if err := secondVMMStop(state, budgetDeadline); err != nil {
				log.Warnf("instance %s: %v", instanceID, err)
			} else if waitForExit(state.PID, time.Until(budgetDeadline)) {
				markStopped(s, state, true)
				stopped = true
				fmt.Printf("Instance %s stopped\n", instanceID)
				return nil
			}
		}
		log.Warnf("SIGTERM timeout for instance %s, using SIGKILL", instanceID)
	}

	// Fall back to SIGKILL
	log.Debugf("Sending SIGKILL to PID %d", state.PID)
	err = killRecordedVMM(state)
	if err != nil && !os.IsNotExist(err) {
		// Check if process exists first
		if !vmmAlive(state.PID) {
			markStopped(s, state, true)
			stopped = true
			return nil
		}
		return fmt.Errorf("failed to kill process: %w", err)
	}

	// Wait a bit for process to be reaped
	time.Sleep(100 * time.Millisecond)

	markStopped(s, state, true)
	stopped = true
	fmt.Printf("Instance %s stopped\n", instanceID)
	return nil
}

// stageDeadline returns when the guest's own shutdown has to be done by:
// the budget's deadline, or, where the host has a second stage, halfway from
// now to it, so the second stage gets the other half.
func stageDeadline(now, deadline time.Time, staged bool) time.Time {
	if !staged || !now.Before(deadline) {
		return deadline
	}
	return now.Add(deadline.Sub(now) / 2)
}
