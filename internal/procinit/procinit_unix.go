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

//go:build linux || darwin

package procinit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// forwarded are the signals the init passes on to the command's process
// group.
var forwarded = []os.Signal{
	syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT,
	syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH,
}

// run supervises cfg's command and returns the status the init exits with.
//
// The command starts in a process group of its own, and the init forwards
// the signals it gets to that group. With a HoldFD, the end of that
// connection is the end of the instance (see gatewayLost). The init reaps
// every child that exits, and returns once the command itself has been
// reaped. On Linux the init is PID 1 of the container, or a subreaper when
// it is not, so the orphans of the whole instance end up as its children.
// macOS has no PID namespace and no subreaper, so there the init reaps only
// its own descendants.
//
// The init never calls (*os.Process).Wait. It reaps with wait4 on every
// SIGCHLD, so an orphan and the command go through the same path.
func run(cfg Config) int {
	if cfg.HoldFD >= 0 {
		// The descriptor stays open until the init exits. Only the command
		// must not get a copy.
		if _, err := unix.FcntlInt(uintptr(cfg.HoldFD), unix.F_GETFD, 0); err != nil {
			return initFailed("--hold-fd %d: %v", cfg.HoldFD, err)
		}
		syscall.CloseOnExec(cfg.HoldFD)
	}
	lost := watchHold(cfg.HoldFD)
	becomeSubreaper()
	status := openStatus(cfg.Status)

	// Notify before the command starts, so neither its exit nor an early
	// signal is lost.
	sigs := make(chan os.Signal, 64)
	signal.Notify(sigs, append([]os.Signal{syscall.SIGCHLD}, forwarded...)...)
	defer signal.Stop(sigs)

	if len(cfg.Command) == 0 {
		report(status, nil)
		return idle(sigs, lost, cfg.StopSandbox)
	}

	path := cfg.Command[0]
	if !strings.Contains(path, "/") {
		found, err := exec.LookPath(path)
		if err != nil && !errors.Is(err, exec.ErrDot) {
			err = fmt.Errorf("%s: command not found", path)
			fmt.Fprintf(os.Stderr, "hull %s: %v\n", CommandName, err)
			report(status, err)
			return exitNotFound
		}
		path = found
	}

	attr := &syscall.SysProcAttr{Setpgid: true}
	foreground := ownsTerminal()
	if foreground {
		// Ctty is the command's descriptor 0, which is the init's stdin.
		attr.Foreground = true
		attr.Ctty = 0
	}
	proc, err := os.StartProcess(path, cfg.Command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Sys:   attr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "hull %s: %v\n", CommandName, err)
		report(status, err)
		return startStatus(err)
	}
	// StartProcess returns once the command has been executed.
	report(status, nil)
	pid := proc.Pid
	// The command leads its own group, so the group id is its pid.
	pgid := pid
	stopped := func(sig syscall.Signal) { terminalStop(pgid, sig, foreground) }

	for {
		select {
		case <-lost:
			return gatewayLost(pgid, cfg.StopSandbox)
		case sig := <-sigs:
			if sig != syscall.SIGCHLD {
				if err := syscall.Kill(-pgid, sig.(syscall.Signal)); err != nil && !errors.Is(err, syscall.ESRCH) {
					fmt.Fprintf(os.Stderr, "hull %s: forward %v: %v\n", CommandName, sig, err)
				}
				continue
			}
			if status, done := reap(pid, stopped); done {
				if foreground {
					takeTerminal()
				}
				return status
			}
		}
	}
}

// idle reaps until it gets TERM, INT, HUP or QUIT, and then returns 0. It
// ignores USR1, USR2 and WINCH, since there is no command to pass them to.
// The end of the held connection ends it as it ends a command's run.
func idle(sigs <-chan os.Signal, lost <-chan struct{}, stopSandbox bool) int {
	for {
		select {
		case <-lost:
			return gatewayLost(0, stopSandbox)
		case sig := <-sigs:
			switch sig {
			case syscall.SIGCHLD:
				reap(-1, nil)
			case syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT:
				return 0
			}
		}
	}
}

// reap collects every child that has exited. It returns the command's
// status and true when one of them was cmd. A cmd of -1 matches no child.
// A stop of cmd by SIGTSTP, SIGTTIN or SIGTTOU is handed to stopped, when it
// is not nil.
func reap(cmd int, stopped func(syscall.Signal)) (int, bool) {
	status, done := 0, false
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG|syscall.WUNTRACED, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return status, done
		}
		if isStopped(ws) {
			if sig := syscall.Signal(ws >> 8 & 0xff); pid == cmd && stopped != nil && isTerminalStop(sig) {
				stopped(sig)
			}
			continue
		}
		if pid == cmd {
			status, done = exitStatus(ws), true
		}
	}
}

// terminalStop handles a stop of the command's group pgid by sig, one of a
// terminal's job-control stops. foreground says whether the init owned the
// terminal when it started the command. A SIGSTOP from outside, such as hull
// freezing the instance, never comes here and stays.
//
// A ^Z (SIGTSTP) of a command the init made the foreground group is undone
// with SIGCONT: nothing else could resume it. A SIGTTIN or SIGTTOU means the
// command touched the terminal while another group was in front, one a
// descendant put there and left. When the init owns the terminal it gives
// the foreground back to the command's group and then continues it; sending
// SIGCONT alone would only have the read or write raise the same signal
// again, round and round. Otherwise the command stays stopped, and the init
// says so.
func terminalStop(pgid int, sig syscall.Signal, foreground bool) {
	if !foreground {
		fmt.Fprintf(os.Stderr, "hull %s: the command stopped on %v: the init does not own the terminal, "+
			"so it stays stopped until it gets SIGCONT\n", CommandName, sig)
		return
	}
	if sig != syscall.SIGTSTP {
		if err := giveTerminal(pgid); err != nil {
			fmt.Fprintf(os.Stderr, "hull %s: the command stopped on %v, and the terminal cannot be given "+
				"back to it, so it stays stopped until it gets SIGCONT: %v\n", CommandName, sig, err)
			return
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGCONT)
}

// giveTerminal makes pgid the terminal's foreground group. It fails when
// pgid is in front already: a stop on the terminal then has another cause,
// and continuing the command would only stop it again.
func giveTerminal(pgid int) error {
	front, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	if err != nil {
		return err
	}
	if front == pgid {
		return errors.New("the command's group is in front already")
	}
	// tcsetpgrp from a background group raises SIGTTOU.
	signal.Ignore(syscall.SIGTTOU)
	return unix.IoctlSetPointerInt(0, unix.TIOCSPGRP, pgid)
}

// watchHold returns a channel that is closed when a read on the held
// descriptor fd returns, which is when its peer has closed it, or nil for
// no fd. The gateway sends nothing on a proxy member's connection after the
// join, so a read returns only at its end.
func watchHold(fd int) <-chan struct{} {
	if fd < 0 {
		return nil
	}
	lost := make(chan struct{})
	f := os.NewFile(uintptr(fd), "hold")
	go func() {
		defer close(lost)
		b := make([]byte, 64)
		for {
			if _, err := f.Read(b); err != nil {
				return
			}
		}
	}()
	return lost
}

// gatewayLost ends the instance once the held connection, the gateway's proxy
// member, is gone: its loopback port is free for any local process to take,
// and the sandbox would still let the instance reach it. It kills the
// command's group pgid, when there is one, and returns 125. With stopSandbox
// it kills every process of the init's sandbox as well (killSandbox), which
// on macOS takes the init with them: the instance then ends by SIGKILL.
func gatewayLost(pgid int, stopSandbox bool) int {
	fmt.Fprintf(os.Stderr, "hull %s: the held connection to the gateway closed, so the instance's proxy "+
		"member is gone; stopping the instance\n", CommandName)
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if stopSandbox {
		if err := killSandbox(); err != nil {
			fmt.Fprintf(os.Stderr, "hull %s: --stop-sandbox: %v\n", CommandName, err)
		}
	}
	return exitInitFailed
}

// isStopped reports whether ws is a stop. It reads the raw status, since
// WaitStatus.Stopped is false for SIGSTOP on the BSDs and a stopped command
// would be taken for an exited one.
func isStopped(ws syscall.WaitStatus) bool {
	return ws&0xff == 0x7f
}

// isTerminalStop reports whether sig is a signal a terminal's job control
// stops a group with.
func isTerminalStop(sig syscall.Signal) bool {
	return sig == syscall.SIGTSTP || sig == syscall.SIGTTIN || sig == syscall.SIGTTOU
}

// exitStatus returns the status a shell reports for ws, with 128+n for a
// command that signal n killed.
func exitStatus(ws syscall.WaitStatus) int {
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ws.ExitStatus()
}

// startStatus returns the status for a command that did not start: 127 when
// it does not exist, 126 when it exists and cannot run, and 125 when the
// init could not fork.
func startStatus(err error) int {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return exitCannotExec
	}
	switch errno {
	case syscall.ENOENT, syscall.ENOTDIR:
		return exitNotFound
	case syscall.EAGAIN, syscall.ENOMEM:
		return exitInitFailed
	}
	return exitCannotExec
}

// ownsTerminal returns whether fd 0 is a terminal whose foreground group is
// the init's own group. Only then does the command become the foreground
// group, so it can read the terminal and gets ^C from it.
func ownsTerminal() bool {
	pgrp, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	return err == nil && pgrp == syscall.Getpgrp()
}

// takeTerminal makes the init's group the terminal's foreground group again,
// after the command's group has gone. tcsetpgrp from a background group
// raises SIGTTOU, so the init ignores it first.
func takeTerminal() {
	signal.Ignore(syscall.SIGTTOU)
	_ = unix.IoctlSetPointerInt(0, unix.TIOCSPGRP, syscall.Getpgrp())
}

// openStatus opens the --status FIFO for writing, or returns nil for none.
// The open does not block: with no reader, which is hull not waiting for
// the status, there is no one to tell, and the init runs on without it. The
// descriptor is close-on-exec, so the command never gets it.
func openStatus(path string) *os.File {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if !errors.Is(err, syscall.ENXIO) {
			fmt.Fprintf(os.Stderr, "hull %s: --status: %v\n", CommandName, err)
		}
		return nil
	}
	return f
}

// report writes the status line for err to f and closes it. A nil f is
// none.
func report(f *os.File, err error) {
	if f == nil {
		return
	}
	if _, werr := f.WriteString(statusLine(err)); werr != nil {
		fmt.Fprintf(os.Stderr, "hull %s: --status: %v\n", CommandName, werr)
	}
	_ = f.Close()
}

// initFailed prints the init's own failure and returns 125.
func initFailed(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "hull %s: %s\n", CommandName, fmt.Sprintf(format, args...))
	return exitInitFailed
}
