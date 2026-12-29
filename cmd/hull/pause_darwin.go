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
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/pkg/store"
)

const pausePlatform = true

// pauseConfirmTimeout is how long pause and resume wait for the VMM process
// to read back in the state the signal asked for.
const pauseConfirmTimeout = 2 * time.Second

// hostVMM is the process view of this host. Tests replace it.
var hostVMM vmmProcess = darwinVMM{}

type darwinVMM struct{}

// isVMM is the identity check stop makes before it signals.
func (darwinVMM) isVMM(pid int, state *store.InstanceState) bool {
	return processIsAVMM(pid, state)
}

func (darwinVMM) signal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// stopped reads the process state ps reports: "T" is stopped.
func (darwinVMM) stopped(pid int) (bool, error) {
	out, err := exec.Command("/bin/ps", "-p", strconv.Itoa(pid), "-o", "state=").Output()
	if err != nil {
		return false, fmt.Errorf("cannot read the state of pid %d: %w", pid, err)
	}
	state := strings.TrimSpace(string(out))
	if state == "" || strings.HasPrefix(state, "Z") {
		return false, fmt.Errorf("pid %d has exited", pid)
	}
	return strings.HasPrefix(state, "T"), nil
}

func (darwinVMM) waitExit(pid int, timeout time.Duration) bool { return waitForExit(pid, timeout) }

func pauseAction(pause bool) cli.ActionFunc {
	return func(_ context.Context, cmd *cli.Command) error {
		args := cmd.Args()
		if args.Len() == 0 {
			return errors.New("instance ID required")
		}
		s, err := globalStore(cmd)
		if err != nil {
			return err
		}
		return setPaused(s, hostVMM, args.First(), pause, pauseConfirmTimeout)
	}
}
