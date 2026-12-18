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

package procinit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
)

// run starts cfg's command and returns the status the init exits with.
//
// The command inherits the init's standard handles and environment. It also
// inherits the init's job object and AppContainer, so it runs under the same
// limits. Windows has no PID namespace and no reparenting of orphans, so the
// init waits only for its own command. The job ends the rest of the
// instance's processes.
//
// A console control event reaches every process on the console, so the
// command gets ^C itself. The init ignores os.Interrupt while the command
// runs. Without a command, os.Interrupt ends the init with 0. Otherwise it
// blocks until the job is terminated.
func run(cfg Config) int {
	if cfg.HoldFD >= 0 {
		fmt.Fprintf(os.Stderr, "hull %s: --hold-fd is not supported on Windows\n", CommandName)
		return exitInitFailed
	}
	if cfg.Status != "" {
		fmt.Fprintf(os.Stderr, "hull %s: --status is not supported on Windows\n", CommandName)
		return exitInitFailed
	}

	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)

	if len(cfg.Command) == 0 {
		<-sigs
		return 0
	}

	// LookPath tries the PATHEXT extensions, also for a name with a
	// directory in it.
	path, err := exec.LookPath(cfg.Command[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		fmt.Fprintf(os.Stderr, "hull %s: %s: command not found\n", CommandName, cfg.Command[0])
		return exitNotFound
	}
	proc, err := os.StartProcess(path, cfg.Command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "hull %s: %v\n", CommandName, err)
		if errors.Is(err, os.ErrNotExist) {
			return exitNotFound
		}
		return exitCannotExec
	}

	type result struct {
		state *os.ProcessState
		err   error
	}
	done := make(chan result, 1)
	go func() {
		state, err := proc.Wait()
		done <- result{state, err}
	}()
	for {
		select {
		case <-sigs:
		case r := <-done:
			if r.err != nil {
				fmt.Fprintf(os.Stderr, "hull %s: wait: %v\n", CommandName, r.err)
				return exitInitFailed
			}
			return r.state.ExitCode()
		}
	}
}
