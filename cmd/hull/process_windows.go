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
	"io"
	"time"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
)

// The commands shared with macOS dispatch on the isolation an instance was
// run with. A Windows run makes microVMs only, so a process instance is
// refused by name wherever one is met.

// errProcessNotPorted is the refusal of a process instance on Windows.
func errProcessNotPorted() error { return errNotPorted("--isolation " + isolation.Process) }

// instanceAlive reports whether anything of the instance state describes can
// still be running. A microVM is alive while its VMM may be; a record of any
// other isolation is an error.
func instanceAlive(_ *store.Store, state *store.InstanceState) (bool, error) {
	iso, err := recordedIsolation(state)
	if err != nil {
		return false, err
	}
	if iso != isolation.MicroVM {
		return false, errProcessNotPorted()
	}
	return vmmMayBeLive(state), nil
}

// processStop stops a process instance, which a Windows run does not make.
func processStop(*store.Store, *store.InstanceState, time.Duration) error {
	return errProcessNotPorted()
}

// lockProcessStart takes the start lock of a process instance, which a
// Windows run does not make.
func lockProcessStart(*store.Store, string) (func(), error) {
	return nil, errProcessNotPorted()
}

// clearInstanceFlags has nothing to clear on Windows, which has no file
// flags to lock a process instance's directory with.
func clearInstanceFlags(string) {}

// processIO is the standard streams of a command run in a process instance.
type processIO struct {
	In       io.Reader
	Out, Err io.Writer
}

// processExec runs a command in a process instance, which a Windows run does
// not make.
func processExec(*store.Store, *store.InstanceState, []string, string, string, bool, []string, processIO) (int, error) {
	return 0, errProcessNotPorted()
}
