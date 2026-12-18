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

package procinit

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// becomeSubreaper makes the init the reaper of the orphans below it when it
// is not PID 1 of a PID namespace. PID 1 is their reaper already.
func becomeSubreaper() {
	if os.Getpid() == 1 {
		return
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		fmt.Fprintf(os.Stderr, "hull %s: cannot become a subreaper, so orphans go to the reaper above it: %v\n",
			CommandName, err)
	}
}

// killSandbox does nothing on Linux, where the init is PID 1 of the
// container: once it exits, the kernel kills every other process of the PID
// namespace.
func killSandbox() error { return nil }
