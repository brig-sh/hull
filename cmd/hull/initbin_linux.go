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
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"

	"github.com/brig-sh/hull/internal/containerd"
)

// elfMachines are the ELF machines of the architectures hull builds for on
// Linux.
var elfMachines = map[string]elf.Machine{
	"386":     elf.EM_386,
	"amd64":   elf.EM_X86_64,
	"arm":     elf.EM_ARM,
	"arm64":   elf.EM_AARCH64,
	"loong64": elf.EM_LOONGARCH,
	"ppc64le": elf.EM_PPC64,
	"riscv64": elf.EM_RISCV,
	"s390x":   elf.EM_S390,
}

// idView is how the user namespace a process instance runs in sees the
// owner of hull's binary, which its init binds without an id mapping.
type idView int

const (
	// viewHost is no user namespace: ids are the host's.
	viewHost idView = iota
	// viewUserns is hull's own user namespace: the owner is no id it maps.
	viewUserns
	// viewRootless is a rootless daemon's user namespace: the user who
	// runs it is its uid and gid 0, and no other owner is mapped.
	viewRootless
)

// rootlessHostIDs are the host uid and gid a rootless daemon's user
// namespace maps to its 0, which are the user's who runs hull. A variable,
// so a test picks them.
var rootlessHostIDs = func() (uint32, uint32) { return uint32(os.Getuid()), uint32(os.Getgid()) }

// staticLinuxBinary checks that the hull at path can run as the init of a
// process instance. It must be a static ELF of this architecture (see
// staticLinuxELF), and executable by the user that runs it (see
// executableBy).
func staticLinuxBinary(path string, uid, gid uint32, view idView) error {
	err := staticLinuxELF(path)
	if err != nil {
		return err
	}
	return executableBy(path, uid, gid, view)
}

// staticLinuxELF checks that the hull at path is an ELF of this architecture
// that loads no interpreter and no library, since the image's userland may
// have neither.
func staticLinuxELF(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("hull at %s cannot run inside the container: %w; pass --init none", path, err)
	}
	defer func() { _ = f.Close() }()
	if want, ok := elfMachines[runtime.GOARCH]; !ok || f.Machine != want {
		return fmt.Errorf("hull at %s is built for %s, and the container runs %s binaries; pass --init none",
			path, f.Machine, runtime.GOARCH)
	}
	var deps []string
	for _, p := range f.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		b := make([]byte, p.Filesz)
		_, err = p.ReadAt(b, 0)
		if err != nil {
			return fmt.Errorf("hull at %s: read its interpreter: %w", path, err)
		}
		deps = append(deps, "interpreter "+strings.TrimRight(string(b), "\x00"))
	}
	libs, err := f.ImportedLibraries()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return fmt.Errorf("hull at %s: read its libraries: %w", path, err)
	}
	deps = append(deps, libs...)
	if len(deps) > 0 {
		return fmt.Errorf("hull at %s is dynamically linked (%s), so it cannot run inside the container; "+
			"build it with CGO_ENABLED=0 (make linux does) or pass --init none", path, strings.Join(deps, ", "))
	}
	return nil
}

// executableBy checks the execute bit of path that applies to uid and gid,
// as the kernel picks it: the owner's, else the group's, else the others'.
// Root needs any of them.
//
// uid and gid are ids of the instance, and view says how its namespace sees
// the file's owner. In hull's user namespace only the others' bit applies:
// the bind of the init is not id-mapped, so its owner is no id the namespace
// maps. Under a rootless daemon the file's owner and group read as 0 when
// they are the user's who runs the daemon, and as no id otherwise; root of
// that namespace overrides the bits only of a file whose owner it maps.
func executableBy(path string, uid, gid uint32, view idView) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("hull at %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("hull at %s is not a regular file; pass --init none", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("hull at %s: its file info has no owner", path)
	}
	owner, group, ownerMapped := st.Uid, st.Gid, true
	if view == viewRootless {
		hostUID, hostGID := rootlessHostIDs()
		owner, group = unmappedID, unmappedID
		if st.Uid == hostUID {
			owner = 0
		}
		if st.Gid == hostGID {
			group = 0
		}
		ownerMapped = owner == 0 && group == 0
	}
	var bit os.FileMode
	var who string
	switch {
	case view == viewUserns:
		bit, who = 0o001, "others, as the instance's user namespace sees it"
	case uid == 0 && ownerMapped:
		bit, who = 0o111, "root"
	case owner == uid:
		bit, who = 0o100, fmt.Sprintf("its owner, uid %d", uid)
	case group == gid:
		bit, who = 0o010, fmt.Sprintf("its group, gid %d", gid)
	case view == viewRootless:
		bit, who = 0o001, fmt.Sprintf("others, which uid %d of the rootless daemon's user namespace is", uid)
	default:
		bit, who = 0o001, fmt.Sprintf("others, which uid %d is", uid)
	}
	if fi.Mode().Perm()&bit == 0 {
		return fmt.Errorf("hull at %s is not executable by %s (mode %s); chmod it or pass --init none",
			path, who, fi.Mode().Perm())
	}
	return nil
}

// unmappedID is the id a user namespace shows for an id it does not map,
// the overflow id.
const unmappedID = 65534

// resolveLinuxInit returns the init of a process instance for the --init
// mode, and a notice for the run to print, or "". hasCommand is whether the
// instance has a command: --exec-host, the run's arguments, or the image's
// Entrypoint or Cmd, none of which an idle run has. binErr is why hull's own binary cannot run as the
// init, or nil. The returned spec names no binary.
//
// auto picks hull's init when it can run, and else runs the command as PID
// 1 and says so. It never picks urunit, which reboots and exits 1 when its
// command exits, and cannot idle without one.
func resolveLinuxInit(mode string, hasCommand bool, binErr error) (containerd.InitSpec, string, error) {
	switch mode {
	case initAuto:
		if binErr == nil {
			return containerd.InitSpec{Mode: containerd.InitHull}, "", nil
		}
		if !hasCommand {
			return containerd.InitSpec{}, "", fmt.Errorf("the image has no command and none was given, and "+
				"hull's init, which would keep the instance up without one, cannot run: %w", binErr)
		}
		return containerd.InitSpec{Mode: containerd.InitNone},
			fmt.Sprintf("its command runs as PID 1, without hull's init: %v", binErr), nil
	case initHull:
		if binErr != nil {
			return containerd.InitSpec{}, "", fmt.Errorf("--init hull: %w", binErr)
		}
		return containerd.InitSpec{Mode: containerd.InitHull}, "", nil
	case initURunit:
		if !hasCommand {
			return containerd.InitSpec{}, "", errors.New("--init urunit needs a command: urunit reboots when it " +
				"has none, and the image has none and none was given")
		}
		return containerd.InitSpec{Mode: containerd.InitURunit},
			"its exit status reads 1 whatever its command's: urunit reboots when the command exits", nil
	case initNone:
		if !hasCommand {
			return containerd.InitSpec{}, "", errors.New("--init none needs a command: the image has none " +
				"and none was given")
		}
		return containerd.InitSpec{Mode: containerd.InitNone}, "", nil
	}
	_, err := parseInitMode(mode)
	return containerd.InitSpec{}, "", err
}
