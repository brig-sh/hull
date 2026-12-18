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

// Package procinit is hull's init, the first process of a process instance.
// It starts the instance's command, reaps the processes left under it,
// forwards signals to the command's process group and exits with the
// command's status. Without a command it idles, so a detached instance stays
// up for hull exec.
//
// hull runs it as `hull __init`. On Linux it is PID 1 of the container, from
// a read-only bind of a static hull. On macOS it runs inside the Seatbelt
// sandbox, and on Windows from the hull copy in the instance's bin directory.
// macOS and Windows have no PID namespace, so there the init reaps only its
// own descendants.
package procinit

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// CommandName is the argument that makes hull run as the init. main checks
// for it before anything else runs.
const CommandName = "__init"

// The init exits with the command's own status, or with 128+n when signal n
// killed the command. The statuses below are the ones it reports itself,
// with the values a shell uses for the same cases.
const (
	// exitInitFailed is a failure of the init itself, such as bad
	// arguments or a fork that failed.
	exitInitFailed = 125
	// exitCannotExec is a command that exists and cannot be executed.
	exitCannotExec = 126
	// exitNotFound is a command that is not on PATH or does not exist.
	exitNotFound = 127
)

// Config is what the init runs, as ParseArgs reads it.
type Config struct {
	// Command is the program and its arguments. Nil means no command, and
	// the init idles until it is told to stop.
	Command []string
	// HoldFD is a descriptor the init keeps open for its whole life and
	// hides from the command, or -1 for none. On macOS it is hull's
	// connection to the gateway, which keeps the instance's proxy member
	// alive. When its peer closes it the init stops the instance and exits
	// 125: the member's loopback port is free then, and the sandbox still
	// allows it.
	HoldFD int
	// StopSandbox, with HoldFD, has the init kill every process its macOS
	// sandbox lets it signal when the held connection closes, not only the
	// command's group. hull's profile lets a process signal its own sandbox
	// alone. The init refuses it outside a sandbox.
	StopSandbox bool
	// Status is a FIFO the init writes one status line to once it has
	// started the command or, without one, has begun to idle, or "" for
	// none. On Linux hull reads it before it reports the instance started,
	// so a command that cannot be executed fails the run. See ParseStatus.
	Status string
}

// The status line the init writes to Config.Status: statusStarted, or
// statusFailed and why the command did not start.
const (
	statusStarted = "started"
	statusFailed  = "failed "
)

// ParseStatus reads the status line the init wrote, without its newline. It
// returns nil when the init started the command or idles, and the reason
// the command did not start otherwise.
func ParseStatus(line string) error {
	switch {
	case line == statusStarted:
		return nil
	case strings.HasPrefix(line, statusFailed):
		return errors.New(strings.TrimPrefix(line, statusFailed))
	}
	return fmt.Errorf("hull %s wrote an unknown status %q", CommandName, line)
}

// statusLine returns the line the init writes for err, the reason the
// command did not start, or for a start when err is nil.
func statusLine(err error) string {
	if err == nil {
		return statusStarted + "\n"
	}
	// One line: a newline in the reason would end it early.
	return statusFailed + strings.ReplaceAll(err.Error(), "\n", " ") + "\n"
}

// ParseArgs reads `[--hold-fd N [--stop-sandbox]] [--status PATH]
// [-- cmd args...]`. Any other argument before `--` is an error. With no
// `--`, or nothing after it, Command is nil.
func ParseArgs(args []string) (Config, error) {
	cfg := Config{HoldFD: -1}
args:
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--":
			if rest := args[i+1:]; len(rest) > 0 {
				cfg.Command = rest
			}
			break args
		case "--hold-fd":
			if i+1 >= len(args) {
				return Config{}, errors.New("--hold-fd needs a descriptor number")
			}
			fd, err := strconv.Atoi(args[i+1])
			if err != nil || fd < 0 {
				return Config{}, fmt.Errorf("--hold-fd %q: want a descriptor number", args[i+1])
			}
			cfg.HoldFD = fd
			i++
		case "--stop-sandbox":
			cfg.StopSandbox = true
		case "--status":
			if i+1 >= len(args) || args[i+1] == "" {
				return Config{}, errors.New("--status needs a path")
			}
			cfg.Status = args[i+1]
			i++
		default:
			return Config{}, fmt.Errorf("unknown argument %q; put -- before the command", args[i])
		}
	}
	if cfg.StopSandbox && cfg.HoldFD < 0 {
		return Config{}, errors.New("--stop-sandbox needs --hold-fd")
	}
	return cfg, nil
}

// Main runs the init with args, the arguments after CommandName, and returns
// the status hull exits with.
func Main(args []string) int {
	cfg, err := ParseArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hull %s: %v\n", CommandName, err)
		return exitInitFailed
	}
	return run(cfg)
}
