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
	"github.com/brig-sh/hull/internal/containerd"
	"github.com/urfave/cli/v3"
)

// probeUserns is the host-side user namespace probe, and initBinaryCheck
// the check that a hull can run as a process instance's init. Tests replace
// them.
var (
	probeUserns     = containerd.ProbeUserns
	initBinaryCheck = staticLinuxELF
)

// processInitCapability reports whether this hull can run as the init of a
// process instance: a static executable of this architecture. A hull built
// with cgo cannot, and --init auto then runs the command as PID 1.
func processInitCapability(*cli.Command) bool {
	path, err := initExecutable()
	return err == nil && initBinaryCheck(path) == nil
}

// processUsernsCapability reports whether this host can give a process
// instance a user namespace, as far as the host alone says. The daemon is
// not asked.
func processUsernsCapability() bool {
	return probeUserns(callerOfRun(), nil).On
}

// processProxyCapability reports whether a process instance of run joins a
// gateway as a proxy member. On Linux it joins with a tap device instead.
func processProxyCapability(*cli.Command, bool) bool { return false }
