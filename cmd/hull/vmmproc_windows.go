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
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// Telling hvi processes apart and stopping them is not ported to Windows
// yet. The port identifies a VMM by pid, process creation time and image
// path, stops the guest through the agent, and kills through the
// instance's Job Object. Until then hull run is not ported either, so no
// record on Windows has a VMM behind it, and these are reached only for a
// record that did not come from a Windows run.
//
// Nothing here claims a process is gone. Every function that would act on
// a process fails with vmmProcNotPorted, and the questions are answered
// the way that keeps the callers from acting: a recorded pid may be the
// VMM, it is still alive, and it has not exited. So stop and rm --force
// end in the not ported error, ps leaves a running record as it is, and
// nothing deletes the directory of a VM that may still be up.

const vmmProcNotPorted = "managing hvi processes"

// strayVMMHint is how to look for a VMM no record names.
const strayVMMHint = "check for a stray hvi.exe with `tasklist /fi \"imagename eq hvi.exe\" /v`"

// requestVMMStop fails with vmmProcNotPorted; see above.
func requestVMMStop(*store.Store, *store.InstanceState) error {
	return errNotPorted(vmmProcNotPorted)
}

// killVMM fails with vmmProcNotPorted; see above.
func killVMM(int) error {
	return errNotPorted(vmmProcNotPorted)
}

// vmmAlive cannot tell, so it does not say the process is gone.
func vmmAlive(int) bool {
	return true
}

// waitForExit cannot see the process exit, so it reports that it did not.
func waitForExit(int, time.Duration) bool {
	return false
}

// processIsAVMM cannot tell, so it does not say pid is somebody else's.
func processIsAVMM(int, *store.InstanceState) bool {
	return true
}

// vmmProcessMatches is processIsAVMM without a record; see there.
func vmmProcessMatches(int) bool {
	return true
}

// reapOrphanVMM would search for a VMM a record without a pid left
// running. Neither answer is true without that search: false has the
// caller report that no VMM was found, and true that one was killed. So it
// stops with vmmProcNotPorted, which main reports as an error.
func reapOrphanVMM(*store.Store, *store.InstanceState) bool {
	panicNotPorted(vmmProcNotPorted)
	return false
}
