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

//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/errdefs"
	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/pkg/store"
)

const pausePlatform = true

// pauseConfirmTimeout is how long pause and resume wait for the VMM process
// to read back in the state the signal asked for.
const pauseConfirmTimeout = 2 * time.Second

// procRoot is where the process table is read. Tests point it elsewhere.
var procRoot = "/proc"

// hostVMM is the process view of this host. Tests replace it.
var hostVMM vmmProcess = linuxVMM{}

// linuxVMM reads and signals the monitor process of a container's task. The
// shim has no pause, and the monitor shares containerd's cgroup, so freezing
// that cgroup would stop every instance and containerd with them. The vCPUs
// are threads of the monitor, and a stop signal stops them all.
type linuxVMM struct{}

// isVMM reports whether pid still runs the monitor the record names. The pid
// is the one containerd gave for the task a moment ago, so this only has to
// catch a task that ended, and a pid handed to another program, since then.
//
// A process that /proc does not show, or one that runs another program, is
// not the monitor. A user who may not read another user's exe link reads the
// program from the first argument instead, which anyone may read. A process
// whose program cannot be read either way is taken as the monitor: it then
// counts as paused where its state cannot be read, and a signal such a user
// sends it is refused by the kernel.
//
// /proc not showing a process does not always mean that it is gone. A /proc
// mounted to hide other users' processes, or a containerd in another PID
// namespace, hides a live monitor the same way, and hull pause then says the
// instance is not running. Nothing is signalled in that case.
func (linuxVMM) isVMM(pid int, state *store.InstanceState) bool {
	if pid <= 0 {
		return false
	}
	backend := ""
	if state != nil {
		backend = state.Backend
	}
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	program, err := os.Readlink(filepath.Join(dir, "exe"))
	switch {
	case err == nil:
		// An updated install leaves the running monitor's file deleted,
		// which the kernel says after the name.
		if runsMonitor(filepath.Base(strings.TrimSuffix(program, " (deleted)")), backend) {
			return true
		}
		// The link has symlinks resolved, so a monitor installed as a symlink
		// to a file of another name does not match by it. hull run accepted
		// that monitor by its first argument, see checkBooted.
		raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			return false
		}
		program, _, _ = strings.Cut(string(raw), "\x00")
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ESRCH):
		return false
	default:
		raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ESRCH):
			return false
		case err != nil:
			return true
		}
		program, _, _ = strings.Cut(string(raw), "\x00")
		// A process with no arguments left is a zombie or a kernel thread.
		if program == "" {
			return false
		}
	}
	return runsMonitor(filepath.Base(program), backend)
}

// runsMonitor reports whether a program's file name is the one urunc execs
// for backend. A record with no backend, or one hull does not know, matches
// any program: the container was made by another client, and hull never
// signals it to pause.
func runsMonitor(name, backend string) bool {
	want, known := monitorBinaries[backend]
	if !known {
		return true
	}
	return isMonitor(name, want)
}

func (linuxVMM) signal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// stopped reads the process state from its stat file: "T" is stopped.
func (linuxVMM) stopped(pid int) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false, fmt.Errorf("cannot read the state of pid %d: %w", pid, err)
	}
	state, err := procStatState(string(raw))
	if err != nil {
		return false, fmt.Errorf("cannot read the state of pid %d: %w", pid, err)
	}
	if state == 'Z' || state == 'X' || state == 'x' {
		return false, fmt.Errorf("pid %d has exited", pid)
	}
	return state == 'T', nil
}

// procStatState is the state field of a stat file's line. The field follows
// the command name, which is in parentheses and can itself hold spaces and
// parentheses, so it is read after the last closing one.
func procStatState(line string) (byte, error) {
	end := strings.LastIndexByte(line, ')')
	if end < 0 || end+2 >= len(line) || line[end+1] != ' ' {
		return 0, errors.New("no state field")
	}
	return line[end+2], nil
}

func (linuxVMM) waitExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pauseAction stops or continues the monitor of a running hvi instance.
// Linux keeps no record of a pause: ps, inspect, exec and stop read the
// monitor's state each time.
func pauseAction(pause bool) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		args := cmd.Args()
		if args.Len() == 0 {
			return errors.New("instance ID required")
		}
		instanceID := args.First()
		if err := store.ValidateInstanceID(instanceID); err != nil {
			return err
		}
		c, err := connectContainerd(ctx, cmd)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		inst, err := containerd.LoadInstance(ctx, c, instanceID)
		if errdefs.IsNotFound(err) {
			return instanceReadError(instanceID, store.ErrInstanceNotFound)
		}
		if err != nil {
			return err
		}
		return setPausedLinux(hostVMM, instanceRecord(inst), pause, pauseConfirmTimeout)
	}
}

// setPausedLinux is setPaused without a record to write: what the monitor
// reads back is the whole answer.
func setPausedLinux(proc vmmProcess, state *store.InstanceState, pause bool, timeout time.Duration) error {
	if state.Status != "running" || state.PID <= 0 {
		return fmt.Errorf("instance %s is not running (status: %s)", state.ID, state.Status)
	}
	if !pauseBackend(state.Backend) {
		return unsupportedError("backend_no_pause")
	}
	stopped, _, err := signalPaused(proc, state, pause, timeout)
	if err != nil {
		return err
	}
	if stopped != pause {
		return mayBeStopped(state.ID, fmt.Errorf("%s not confirmed", pauseVerb(pause)))
	}
	return nil
}

// withPaused sets a record's Paused from the state of its monitor.
func withPaused(proc vmmProcess, rec *store.InstanceState) {
	rec.Paused = readsPaused(proc, rec)
}

// positivelyPaused reports whether a running instance's monitor reads as
// stopped. Unlike readsPaused, a state that cannot be read is not paused.
func positivelyPaused(proc vmmProcess, rec *store.InstanceState) bool {
	if rec.Status != "running" || rec.PID <= 0 || !proc.isVMM(rec.PID, rec) {
		return false
	}
	stopped, err := proc.stopped(rec.PID)
	return err == nil && stopped
}
