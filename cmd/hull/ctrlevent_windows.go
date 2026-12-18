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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

// ctrlEventCommandName is the hidden command hull stop runs to deliver a
// console control event to an hvi it did not start from its own console.
const ctrlEventCommandName = "__ctrl-event"

// ctrlEventCommand is `hull.exe __ctrl-event <pid> [<created> <image>]`.
// created is the record's start time in nanoseconds since the epoch and
// image the path its command line starts with: when they are given, the
// process has to match them as well as be an hvi.exe. A console control
// event goes to the processes attached to a console, and a process can be
// attached to only one, so a hull that wants to signal another console must
// give up its own. That is done in a helper process that lives for this one
// call, and never in hull stop itself.
func ctrlEventCommand() *cli.Command {
	return &cli.Command{
		Name:   ctrlEventCommandName,
		Hidden: true,
		Usage:  "send CTRL_BREAK to an hvi process (internal)",
		Action: func(_ context.Context, cmd *cli.Command) error {
			pid, rec, err := parseCtrlEventArgs(cmd.Args().Slice())
			if err != nil {
				return err
			}
			return sendCtrlBreak(pid, rec)
		},
	}
}

// parseCtrlEventArgs reads the arguments of the helper: a pid, and
// optionally the start time and image path of the record the pid belongs to,
// which come back as a record that processIsAVMM compares the process with.
func parseCtrlEventArgs(args []string) (int, *store.InstanceState, error) {
	if len(args) == 0 {
		return 0, nil, fmt.Errorf("%s: a process id is required", ctrlEventCommandName)
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 0 {
		return 0, nil, fmt.Errorf("%s: %q is not a process id", ctrlEventCommandName, args[0])
	}
	if len(args) == 1 {
		return pid, nil, nil
	}
	if len(args) != 3 {
		return 0, nil, fmt.Errorf("%s: want <pid> [<created> <image>], got %d arguments", ctrlEventCommandName, len(args))
	}
	created, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %q is not a start time", ctrlEventCommandName, args[1])
	}
	rec := &store.InstanceState{PID: pid, CmdLine: []string{args[2]}}
	if created != 0 {
		rec.StartTime = time.Unix(0, created)
	}
	return pid, rec, nil
}

// sendCtrlBreak attaches to pid's console and generates CTRL_BREAK for the
// process group pid, which is the group a detached hvi leads: it is created
// with CREATE_NEW_PROCESS_GROUP, so the group id is its pid. Naming the
// group keeps the event off this helper, which shares the console while it
// sends it, and off anything else on that console. A group-less event
// ended the helper with STATUS_CONTROL_C_EXIT before its own handlers ran.
//
// It refuses a pid that is not an hvi, and one that is not the process rec
// describes when rec is given, so a recycled pid is not signalled.
//
// The pid must lead a group: the system takes a group id that names no
// group for 0, and sends the event to every process on the console. An hvi
// run in the foreground shares the user's console and leads no group, so
// requestConsoleStop never runs this helper for one; the record's
// VMMGroupLeader says which hvi this is safe for.
func sendCtrlBreak(pid int, rec *store.InstanceState) error {
	if !processIsAVMM(pid, rec) {
		return fmt.Errorf("process %d is not an hvi.exe, not sending it a console event", pid)
	}
	_ = freeConsole()
	if err := attachConsole(uint32(pid)); err != nil {
		return fmt.Errorf("attach to the console of process %d: %w", pid, err)
	}
	defer func() { _ = freeConsole() }()
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)); err != nil {
		return fmt.Errorf("send CTRL_BREAK to process %d: %w", pid, err)
	}
	// The event is delivered by a thread the system starts in the target;
	// leaving the console at once could drop it.
	time.Sleep(200 * time.Millisecond)
	return nil
}

// runCtrlEventHelper runs the helper for the VMM of a record and waits for
// it, until ctx ends: the helper is killed then, so a helper that hangs on
// the console cannot hold a stop past its --timeout. The helper checks the
// process against the record's start time and image path as well as its
// name, as stop did just before.
func runCtrlEventHelper(ctx context.Context, state *store.InstanceState) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("console event helper: no time left: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{ctrlEventCommandName, strconv.Itoa(state.PID)}
	if len(state.CmdLine) > 0 {
		var created int64
		if !state.StartTime.IsZero() {
			created = state.StartTime.UnixNano()
		}
		args = append(args, strconv.FormatInt(created, 10), state.CmdLine[0])
	}
	c := exec.CommandContext(ctx, self, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	// The helper's output pipe is closed this long after it is killed, in
	// case something it started still holds the pipe.
	c.WaitDelay = time.Second
	if msg, err := c.CombinedOutput(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("console event helper: ended at the stop's deadline: %w", ctxErr)
		}
		return fmt.Errorf("console event helper: %w: %s", err, msg)
	}
	return nil
}
