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
	"errors"
	"fmt"
	"runtime"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/internal/appcontainer"
)

// spawnSpec describes a process to start inside a job.
type spawnSpec struct {
	// Args is the command line; Args[0] is the executable's path.
	Args []string
	// Env is the whole environment as KEY=VALUE entries, or nil to
	// inherit hull's.
	Env []string
	// Dir is the working directory, or empty for hull's.
	Dir string
	// Stdin, Stdout and Stderr are the child's standard handles. They must
	// be valid; spawnInJob marks them inheritable.
	Stdin, Stdout, Stderr windows.Handle
	// Flags are creation flags, such as CREATE_NO_WINDOW. CREATE_SUSPENDED
	// and the extended startup info flag are added.
	Flags uint32
	// Job is the job the process is put in before its first instruction.
	Job windows.Handle
	// InheritJob also hands the child a handle to Job. A detached run
	// needs it, since the handle is what keeps a named job openable after
	// hull exits. A foreground run must not have it: a job that kills on
	// close would never close while its own child held a handle.
	InheritJob bool
	// AppContainer, when set, starts the process in an AppContainer with
	// its process mitigations (see internal/appcontainer).
	AppContainer *appcontainer.Attributes
}

// spawnedProc is a process spawnInJob started.
type spawnedProc struct {
	Pid     uint32
	Process windows.Handle
}

// spawnInJob starts the process suspended, puts it in the job and then
// resumes it, so nothing it does runs outside the job. os/exec cannot do
// this: it closes the thread handle, and the process runs at once.
//
// Only the standard handles and, when asked for, the job are inherited: the
// handle list attribute names them, and no other handle of hull's leaks
// into the child.
func spawnInJob(spec spawnSpec) (*spawnedProc, error) {
	if len(spec.Args) == 0 || spec.Args[0] == "" {
		return nil, errors.New("spawn: no program")
	}
	if spec.Job == 0 {
		return nil, errors.New("spawn: no job")
	}
	app, err := windows.UTF16PtrFromString(spec.Args[0])
	if err != nil {
		return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(spec.Args))
	if err != nil {
		return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
	}
	var dir *uint16
	if spec.Dir != "" {
		if dir, err = windows.UTF16PtrFromString(spec.Dir); err != nil {
			return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
		}
	}
	flags := spec.Flags | windows.CREATE_SUSPENDED | windows.EXTENDED_STARTUPINFO_PRESENT
	var env *uint16
	if spec.Env != nil {
		block, err := envBlock(spec.Env)
		if err != nil {
			return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
		}
		env = &block[0]
		flags |= windows.CREATE_UNICODE_ENVIRONMENT
	}

	var list []windows.Handle
	add := func(h windows.Handle) error {
		for _, have := range list {
			if have == h {
				return nil
			}
		}
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return fmt.Errorf("make handle %#x inheritable: %w", uintptr(h), err)
		}
		list = append(list, h)
		return nil
	}
	for _, h := range []windows.Handle{spec.Stdin, spec.Stdout, spec.Stderr} {
		if err := add(h); err != nil {
			return nil, err
		}
	}
	if spec.InheritJob {
		if err := add(spec.Job); err != nil {
			return nil, err
		}
	}

	count := uint32(1)
	if spec.AppContainer != nil {
		count += spec.AppContainer.Count()
	}
	attrs, err := windows.NewProcThreadAttributeList(count)
	if err != nil {
		return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
	}
	defer attrs.Delete()
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&list[0]), uintptr(len(list))*unsafe.Sizeof(list[0])); err != nil {
		return nil, fmt.Errorf("spawn %s: handle list: %w", spec.Args[0], err)
	}
	if spec.AppContainer != nil {
		if err := spec.AppContainer.Update(attrs); err != nil {
			return nil, fmt.Errorf("spawn %s: %w", spec.Args[0], err)
		}
	}

	var si windows.StartupInfoEx
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = spec.Stdin, spec.Stdout, spec.Stderr
	si.ProcThreadAttributeList = attrs.List()

	var pi windows.ProcessInformation
	err = windows.CreateProcess(app, cmdline, nil, nil, true, flags, env, dir, &si.StartupInfo, &pi)
	runtime.KeepAlive(list)
	runtime.KeepAlive(spec.AppContainer)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Args[0], err)
	}
	defer func() { _ = windows.CloseHandle(pi.Thread) }()

	if err := windows.AssignProcessToJobObject(spec.Job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Process)
		return nil, fmt.Errorf("put %s in its job object: %w", spec.Args[0], err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Process)
		return nil, fmt.Errorf("resume %s: %w", spec.Args[0], err)
	}
	return &spawnedProc{Pid: pi.ProcessId, Process: pi.Process}, nil
}

// envBlock is the UTF-16 environment block CreateProcess takes: each entry
// NUL-terminated and one more NUL at the end. An entry with a NUL in it
// would end the block early, so it is refused.
func envBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, e := range env {
		for i := 0; i < len(e); i++ {
			if e[i] == 0 {
				return nil, fmt.Errorf("environment entry %q has a NUL", e)
			}
		}
		block = append(block, utf16.Encode([]rune(e))...)
		block = append(block, 0)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

// openNUL opens an inheritable handle to NUL, for a standard handle the
// child should not have.
func openNUL() (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(sa))
	return windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, &sa, windows.OPEN_EXISTING, 0, 0)
}
