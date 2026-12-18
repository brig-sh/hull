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

package procinit

import (
	"errors"
	"os"

	"github.com/brig-sh/hull/internal/hostproc"
	"golang.org/x/sys/unix"
)

// becomeSubreaper does nothing on macOS. macOS has no subreaper and no PID
// namespace, so an orphan goes to launchd and the init reaps only its own
// descendants.
func becomeSubreaper() {}

// killSandbox sends SIGKILL to every process the init may signal, which in
// hull's profile is every process of the init's own sandbox: the profile
// allows a signal to the same sandbox alone, and the kernel applies that to
// kill(-1) as to any other kill. kill(-1) on macOS takes the init too, so it
// does not return. Outside a sandbox kill(-1) would reach every
// process of the user, so the init refuses it there.
func killSandbox() error {
	if !hostproc.Sandboxed(os.Getpid()) {
		return errors.New("the init is not in a sandbox, so it killed the command's group alone")
	}
	return unix.Kill(-1, unix.SIGKILL)
}
