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
	"unsafe"

	"golang.org/x/sys/windows"
)

// The kernel32 calls golang.org/x/sys/windows does not wrap.

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procFreeConsole      = kernel32.NewProc("FreeConsole")
	procAttachConsole    = kernel32.NewProc("AttachConsole")
	procOpenJobObjectW   = kernel32.NewProc("OpenJobObjectW")
	procCreateJobObjectW = kernel32.NewProc("CreateJobObjectW")
	procIsProcessInJob   = kernel32.NewProc("IsProcessInJob")
	procSetLastError     = kernel32.NewProc("SetLastError")
)

// Job object access rights.
const (
	jobObjectTerminate = 0x0008
	jobObjectQuery     = 0x0004
)

func freeConsole() error {
	r, _, e := procFreeConsole.Call()
	if r == 0 {
		return e
	}
	return nil
}

func attachConsole(pid uint32) error {
	r, _, e := procAttachConsole.Call(uintptr(pid))
	if r == 0 {
		return e
	}
	return nil
}

func openJobObject(access uint32, name *uint16) (windows.Handle, error) {
	r, _, e := procOpenJobObjectW.Call(uintptr(access), 0, uintptr(unsafe.Pointer(name)))
	if r == 0 {
		return 0, e
	}
	return windows.Handle(r), nil
}

func isProcessInJob(process, job windows.Handle) (bool, error) {
	var in int32
	r, _, e := procIsProcessInJob.Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&in)))
	if r == 0 {
		return false, e
	}
	return in != 0, nil
}
