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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

// detachedCreationFlags are the creation flags of a detached hvi. It gets a
// console of its own that has no window, because hvi reacts to console
// control events and a process with no console at all cannot receive one,
// and a group of its own so a Ctrl-C at hull's console does not reach it.
const detachedCreationFlags = windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP

// foregroundCreationFlags are the creation flags of a foreground hvi. With
// a console on stdin hvi shares it, and hull's process group, so a Ctrl-C
// there reaches hvi as it reaches hull. With none, hvi would be given a
// visible console of its own; it gets the hidden one and the group a
// detached hvi gets instead, so that hull can still send it the console
// event that stops it, and to it alone.
func foregroundCreationFlags(stdinIsConsole bool) uint32 {
	if stdinIsConsole {
		return 0
	}
	return detachedCreationFlags
}

// leadsGroup reports whether an hvi started with flags leads a process
// group of its own, which is what makes a console event safe to send it.
func leadsGroup(flags uint32) bool {
	return flags&windows.CREATE_NEW_PROCESS_GROUP != 0
}

// quickExitWait is the longest a detached start waits to see whether hvi
// exits at once, which it does for a command line it rejects. A start that
// shows a sign of life earlier does not wait out the rest.
const quickExitWait = 750 * time.Millisecond

// startPoll is how often a detached start looks for a sign of life.
const startPoll = 10 * time.Millisecond

// startedMarker is the text in hvi's log that says it parsed its command
// line and is setting up the guest. A command line hvi rejects never gets
// there.
const startedMarker = "lockdown:"

// hviStarted reports whether hvi shows a sign of life: its agent socket
// exists, or its log holds startedMarker.
func hviStarted(argv []string, logFile string) bool {
	for i, a := range argv {
		if a == "--agent-sock" && i+1 < len(argv) {
			if _, err := os.Lstat(argv[i+1]); err == nil {
				return true
			}
		}
	}
	f, err := os.Open(logFile)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head, _ := io.ReadAll(io.LimitReader(f, 64<<10))
	return bytes.Contains(head, []byte(startedMarker))
}

// awaitStart waits for hvi to show that it started or to exit, and for no
// longer than window. It reports whether the process exited. A process that
// shows no sign of life inside the window is taken to be running, as it was
// when the wait was a fixed one.
func awaitStart(proc windows.Handle, started func() bool, window time.Duration) (exited bool) {
	deadline := time.Now().Add(window)
	for {
		if ev, _ := windows.WaitForSingleObject(proc, uint32(startPoll/time.Millisecond)); ev == windows.WAIT_OBJECT_0 {
			return true
		}
		if started() || !time.Now().Before(deadline) {
			return false
		}
	}
}

// notifyRunSignals returns a context that is canceled by Ctrl-C, Ctrl-Break
// and SIGTERM.
func notifyRunSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

// stdHandle returns the handle behind f, or a handle to NUL when f is not a
// usable one: a hull started with no console, as a service is, has none.
func stdHandle(f *os.File, nul windows.Handle) windows.Handle {
	h := windows.Handle(f.Fd())
	if h == 0 || h == windows.InvalidHandle {
		return nul
	}
	return h
}

// launchVMM starts hvi for the assembled command line, records the
// instance, and in foreground mode holds the console until hvi exits. The
// returned bool reports whether hvi was started: once it was, the caller
// keeps the instance directory even on error.
//
// The record is written before the spawn, so that no hvi runs without one,
// and the pid after it. A spawn that fails puts back what was there.
func launchVMM(ctx context.Context, cmd *cli.Command, s *store.Store, state *store.InstanceState,
	argv []string, detach bool) (bool, error) {
	ctx, stopSignals := notifyRunSignals(ctx)
	defer stopSignals()
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// A foreground job ends hvi when hull's last handle to it closes, so
	// hvi cannot outlive a hull that is killed, and hvi must not hold a
	// handle itself. A detached job has no such limit and hvi holds the
	// one handle that keeps its name open after hull has gone.
	job, err := createJob(jobObjectName(s.RootDir(), state.ID), !detach)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(job) }()

	nul, err := openNUL()
	if err != nil {
		return false, fmt.Errorf("open NUL: %w", err)
	}
	defer func() { _ = windows.CloseHandle(nul) }()

	spec := spawnSpec{Args: argv, Job: job, InheritJob: detach}
	if detach {
		// The guest's console: everything the VM prints, which can include
		// what an agent echoes. The file takes the instance directory's
		// access control, which is the owner's.
		logFile, err := os.OpenFile(state.LogFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return false, fmt.Errorf("failed to open log file: %w", err)
		}
		defer func() { _ = logFile.Close() }()
		h := windows.Handle(logFile.Fd())
		spec.Stdin, spec.Stdout, spec.Stderr = nul, h, h
		spec.Flags = detachedCreationFlags
	} else {
		spec.Stdin = stdHandle(os.Stdin, nul)
		spec.Stdout = stdHandle(os.Stdout, nul)
		spec.Stderr = stdHandle(os.Stderr, nul)
		spec.Flags = foregroundCreationFlags(isTerminal(int(os.Stdin.Fd())))
		defer restoreConsoleModes(prepareConsoleModes())
	}

	prevRecord, prevErr := s.GetInstance(state.ID)
	state.PID = 0
	state.Status = store.StatusStarting
	state.StartTime = time.Now()
	state.CmdLine = argv
	state.VMMGroupLeader = leadsGroup(spec.Flags)
	if err := s.SaveInstance(state); err != nil {
		return false, fmt.Errorf("failed to record instance before starting the VMM: %w", err)
	}

	fmt.Fprintf(os.Stderr, "Starting VMM: %s\n", strings.Join(argv, " "))
	log.Debugf("Starting VMM: %v", argv)
	var proc *spawnedProc
	startErr := ctx.Err()
	if startErr == nil {
		if detach {
			// A detached VM should outlive the session that started it, and
			// a login session, an SSH one among them, ends with its job
			// object. Leave that job when the system lets this process.
			breakaway := spec
			breakaway.Flags |= windows.CREATE_BREAKAWAY_FROM_JOB
			proc, startErr = spawnInJob(breakaway)
			if errors.Is(startErr, windows.ERROR_ACCESS_DENIED) {
				log.Warn("this session's job object does not allow leaving it: " +
					"the VM ends when the session does")
				proc, startErr = spawnInJob(spec)
			}
		} else {
			proc, startErr = spawnInJob(spec)
		}
	}
	if startErr != nil {
		// No process exists, so the record describes nothing.
		if prevErr == nil {
			if rbErr := s.SaveInstance(prevRecord); rbErr != nil {
				log.WithError(rbErr).Warnf("failed to restore the previous state of instance %s", state.ID)
			}
		} else if rbErr := s.DeleteInstanceRecord(state.ID); rbErr != nil {
			log.WithError(rbErr).Warnf("failed to remove the starting record for instance %s", state.ID)
		}
		return false, fmt.Errorf("failed to start VMM: %w", startErr)
	}
	defer func() { _ = windows.CloseHandle(proc.Process) }()
	fmt.Fprintf(os.Stderr, "VMM started (PID %d)\n", proc.Pid)

	state.PID = int(proc.Pid)
	state.Status = "running"
	if err := s.SaveInstance(state); err != nil {
		log.WithError(err).Warn("failed to save instance state")
	}

	// Behind a gateway the address is static and known now. Record it, and
	// check that the guest agreed, because nothing else does: a guest that
	// ignores the address and asks for a lease comes up healthy at the wrong
	// one. A guest that agreed never asks the gateway for anything, so the
	// wait is paid in full on the good path: a foreground run spends it in
	// the background, and a detached one only when asked to with --wait-ip.
	if cidr := cmd.String("gateway-cidr"); cidr != "" {
		if addr, _, _, err := gatewayNetConfig(cidr); err == nil {
			recordInstanceIP(s, state.ID, addr)
			state.IP = addr // so the later saves of state keep it
			apiSock := gatewayAPISock(cmd.String("gateway-sock"))
			if !detach {
				go warnOnLeaseMismatch(apiSock, state.MAC, addr, 15*time.Second)
			} else if cmd.Bool("wait-ip") {
				if _, err := os.Stat(apiSock); err != nil {
					log.Warnf("--wait-ip cannot check the guest's lease: no gateway API socket at %s. "+
						"Start the gateway with --api %s, the name hull run looks for", apiSock, apiSock)
				} else {
					warnOnLeaseMismatchContext(ctx, apiSock, state.MAC, addr, 5*time.Second)
				}
			}
		}
	}

	finish := func(waitErr error) (bool, error) {
		state.Status = "stopped"
		state.PID = 0
		if state.ExitedAt.IsZero() {
			state.ExitedAt = time.Now()
		}
		_ = s.SaveInstance(state)
		sendEndOnce(s, state)
		if detach {
			waitErr = errors.Join(ctx.Err(), waitErr)
		}
		return true, waitErr
	}

	if detach {
		// A Ctrl-C while --wait-ip waits ends the wait and not the VM: the
		// user asked for a VM that outlives this command, and hvi, in a group
		// and on a console of its own, did not get the Ctrl-C either.
		if ctx.Err() != nil {
			log.Warnf("interrupted while waiting for instance %s; it was started detached "+
				"and keeps running: `hull stop %s` ends it", state.ID, state.ID)
			fmt.Println(state.ID)
			return true, nil
		}
		// An hvi that rejects its command line exits at once with an error.
		// Say so now, with where the reason is, rather than printing an id
		// for nothing. The wait ends as soon as hvi shows it started, so a
		// healthy start pays only for the time hvi takes to get there. An
		// hvi that exits 0 inside the window is a guest that finished and
		// powered off: that is a run that worked.
		if awaitStart(proc.Process, func() bool { return hviStarted(argv, state.LogFile) }, quickExitWait) {
			if _, err := finish(exitError(proc.Process)); err != nil {
				return true, fmt.Errorf("%w; see `hull logs %s`", err, state.ID)
			}
		}
		fmt.Println(state.ID)
		return true, nil
	}

	waitDone := make(chan error, 1)
	go func() {
		_, _ = windows.WaitForSingleObject(proc.Process, windows.INFINITE)
		waitDone <- exitError(proc.Process)
	}()

	select {
	case <-ctx.Done():
		// A Ctrl-C at a console hvi shares reaches hvi itself, which stops
		// its guest. An hvi on a console of its own, the one a hull with no
		// console on stdin gives it, gets nothing from the Ctrl-C, so it is
		// sent the console event that stops it. A signal sent to hull alone
		// reaches neither, so hvi gets the grace period either way and the
		// job is ended when it runs out.
		log.Debug("Received signal, waiting for hvi to stop")
		grace := time.Duration(cmd.Int("stop-grace")+5) * time.Second
		graceEnd := time.Now().Add(grace)
		if state.VMMGroupLeader {
			if err := requestRunStop(state, graceEnd); err != nil {
				log.Debugf("could not send hvi the console event: %v", err)
			}
		}
		select {
		case waitErr := <-waitDone:
			return finish(waitErr)
		case <-time.After(time.Until(graceEnd)):
			log.Debug("VMM did not exit in time, terminating its job")
			_ = terminateJob(job, 1)
			<-waitDone
			return finish(nil)
		}
	case err := <-waitDone:
		return finish(err)
	}
}

// requestRunStop sends CTRL_BREAK to the hvi of a foreground run that
// leads a group on a console of its own, for a Ctrl-C at hull's console
// that did not reach it. It is the event hvi stops on, sent through the
// same helper `hull stop` uses, and it gives up at deadline.
func requestRunStop(state *store.InstanceState, deadline time.Time) error {
	if !state.VMMGroupLeader {
		return fmt.Errorf("hvi (pid %d) leads no process group of its own", state.PID)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return runCtrlEventHelper(ctx, state)
}

// exitError turns the exit code of a finished hvi into an error. hvi exits
// 0 whether the guest powered off, reset or was asked to stop, so any other
// code is hvi's own failure.
func exitError(process windows.Handle) error {
	var code uint32
	if err := windows.GetExitCodeProcess(process, &code); err != nil {
		return fmt.Errorf("read the exit code of hvi: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("hvi exited with code %d", code)
	}
	return nil
}

// consoleModes remembers what a foreground run changed on hull's console.
type consoleModes struct {
	in, out       windows.Handle
	inOld, outOld uint32
	inSet, outSet bool
}

// prepareConsoleModes puts hull's console where a guest serial console
// needs it, and returns what restoreConsoleModes needs to put it back.
// Output gets virtual terminal processing, so the guest's escape sequences
// are drawn rather than printed. Input is made raw: no line editing and no
// local echo, since the guest's own line discipline does both and a
// canonical host console would double every keystroke. Processed input
// stays on, so Ctrl-C still raises an event, which stops hvi.
//
// A handle that is not a console, a pipe or a file, is left alone.
//
// Typed input behaved the same on a run through ssh -tt with this left out
// (hvi 0.0.0+gf2b1bff sets the modes it needs and restores them), so this
// is a guard for an hvi that does not.
func prepareConsoleModes() consoleModes {
	var m consoleModes
	m.out = windows.Handle(os.Stdout.Fd())
	if err := windows.GetConsoleMode(m.out, &m.outOld); err == nil {
		m.outSet = windows.SetConsoleMode(m.out,
			m.outOld|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT) == nil
	}
	m.in = windows.Handle(os.Stdin.Fd())
	if err := windows.GetConsoleMode(m.in, &m.inOld); err == nil {
		raw := (m.inOld &^ (windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT)) |
			windows.ENABLE_VIRTUAL_TERMINAL_INPUT | windows.ENABLE_PROCESSED_INPUT
		m.inSet = windows.SetConsoleMode(m.in, raw) == nil
	}
	return m
}

// restoreConsoleModes undoes prepareConsoleModes.
func restoreConsoleModes(m consoleModes) {
	if m.outSet {
		_ = windows.SetConsoleMode(m.out, m.outOld)
	}
	if m.inSet {
		_ = windows.SetConsoleMode(m.in, m.inOld)
	}
}
