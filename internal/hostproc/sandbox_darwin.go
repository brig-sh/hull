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

package hostproc

import (
	"os"
	"slices"
	"syscall"
	"unsafe"
)

// sandbox_check(3) is in libsystem_sandbox, which libSystem re-exports. It is
// called as x/sys/unix calls libSystem, through a trampoline (sandbox_darwin.s)
// and the runtime's libc call, so hull still builds without cgo.
//
//go:cgo_import_dynamic libc_sandbox_check sandbox_check "/usr/lib/libSystem.B.dylib"

var libc_sandbox_check_trampoline_addr uintptr

// syscall_syscall6 calls a libc function on the system stack. It puts the
// fourth argument on the stack as well, where arm64 macOS passes the first
// variadic argument of sandbox_check: its path.
//
//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// The filter types of sandbox_check, from <sandbox/private.h>, and the flag
// that keeps a denied check out of the system log.
const (
	sandboxFilterNone = 0
	sandboxFilterPath = 1
	sandboxNoReport   = 0x40000000
)

// sandboxCheck is sandbox_check(pid, op, filter|NO_REPORT, path): 0 when the
// sandbox of pid allows op on path, 1 when it denies it, -1 on an error. With
// no op and no filter it is 1 when pid runs in a sandbox and 0 when it does
// not. A test seam.
var sandboxCheck = func(pid int, op string, filter int, path string) int {
	var opp, pathp *byte
	var err error
	if op != "" {
		if opp, err = syscall.BytePtrFromString(op); err != nil {
			return -1
		}
	}
	if path != "" {
		if pathp, err = syscall.BytePtrFromString(path); err != nil {
			return -1
		}
	}
	r, _, _ := syscall_syscall6(libc_sandbox_check_trampoline_addr, uintptr(pid), uintptr(unsafe.Pointer(opp)),
		uintptr(filter|sandboxNoReport), uintptr(unsafe.Pointer(pathp)), 0, 0)
	return int(int32(r))
}

// SandboxMark tells the processes of one sandbox from every other process by
// what the kernel says their sandbox lets them read. The profile allows
// Allowed, a file no other profile hull writes allows, and denies Control.
// sandbox_check answers from the profile the kernel holds for the process,
// which the process cannot change or shed, whatever it does to its
// environment, group, session or parent.
//
// Control is what keeps out a sandbox that allows everything Allowed's
// directory holds, as a profile built on allow default with nothing denied
// there does: the sandboxes of cfprefsd and secd on macOS 27 read both files
// of a store under /private/tmp. Both must be regular files: sandbox_check
// reports a path that does not exist as denied, so a missing Allowed would
// match nothing and a missing Control would let such a sandbox through.
type SandboxMark struct {
	Allowed string
	Control string
}

// Holds reports whether pid runs in a sandbox that allows reading m.Allowed
// and denies reading m.Control. Any error, a missing file or a process that
// is gone among them, is a no.
func (m SandboxMark) Holds(pid int) bool {
	return m.ready() && m.holds(pid)
}

// SandboxMembers returns the processes in t that run as uid and that m
// holds, sorted. A process that left its group with setsid, and one launchd
// adopted when its parent exited, are found as any other.
func SandboxMembers(t map[int]Entry, uid int, m SandboxMark) []int {
	if !m.ready() {
		return nil
	}
	var out []int
	for pid, e := range t {
		if e.UID == uid && m.holds(pid) {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// ready reports whether both files of m are there to be asked about.
func (m SandboxMark) ready() bool {
	return regularFile(m.Allowed) && regularFile(m.Control)
}

// holds is Holds once ready has said yes.
func (m SandboxMark) holds(pid int) bool {
	return pid > 1 &&
		sandboxCheck(pid, "", sandboxFilterNone, "") == 1 &&
		sandboxCheck(pid, "file-read-data", sandboxFilterPath, m.Allowed) == 0 &&
		sandboxCheck(pid, "file-read-data", sandboxFilterPath, m.Control) == 1
}

// regularFile reports whether p names a regular file, without following a
// link.
func regularFile(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

// Sandboxed reports whether pid runs in a sandbox.
func Sandboxed(pid int) bool {
	return sandboxCheck(pid, "", sandboxFilterNone, "") == 1
}
