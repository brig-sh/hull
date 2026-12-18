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
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// writeELF writes a minimal 64-bit ELF executable for machine to a file in
// dir with mode, and returns its path. A non-empty interp adds a PT_INTERP
// program header that names it.
func writeELF(t *testing.T, dir string, machine elf.Machine, interp string, mode os.FileMode) string {
	t.Helper()
	const ehsize, phsize = 64, 56
	hdr := elf.Header64{
		Type:      uint16(elf.ET_EXEC),
		Machine:   uint16(machine),
		Version:   uint32(elf.EV_CURRENT),
		Ehsize:    ehsize,
		Phentsize: phsize,
		Shentsize: 64,
	}
	copy(hdr.Ident[:], elf.ELFMAG)
	hdr.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	hdr.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	hdr.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	var progs []elf.Prog64
	payload := []byte(interp + "\x00")
	if interp != "" {
		hdr.Phoff = ehsize
		hdr.Phnum = 1
		progs = append(progs, elf.Prog64{
			Type:   uint32(elf.PT_INTERP),
			Flags:  uint32(elf.PF_R),
			Off:    ehsize + phsize,
			Filesz: uint64(len(payload)),
			Memsz:  uint64(len(payload)),
			Align:  1,
		})
	}
	var buf bytes.Buffer
	for _, v := range []any{hdr, progs} {
		err := binary.Write(&buf, binary.LittleEndian, v)
		if err != nil {
			t.Fatal(err)
		}
	}
	if interp != "" {
		buf.Write(payload)
	}
	path := filepath.Join(dir, "hull")
	err := os.WriteFile(path, buf.Bytes(), mode)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chmod(path, mode)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStaticLinuxBinary(t *testing.T) {
	machine, ok := elfMachines[runtime.GOARCH]
	if !ok {
		t.Skipf("no ELF machine for %s", runtime.GOARCH)
	}
	other := elf.EM_AARCH64
	if machine == other {
		other = elf.EM_X86_64
	}
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())

	static := writeELF(t, t.TempDir(), machine, "", 0o755)
	if err := staticLinuxBinary(static, uid, gid, viewHost); err != nil {
		t.Errorf("a static ELF of this architecture: %v, want it taken", err)
	}
	if err := staticLinuxBinary(static, uid, gid, viewUserns); err != nil {
		t.Errorf("a static ELF, mode 0755, under userns: %v, want it taken", err)
	}

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"wrong arch", writeELF(t, t.TempDir(), other, "", 0o755), "is built for " + other.String()},
		{"interpreter", writeELF(t, t.TempDir(), machine, "/lib/ld-linux.so.2", 0o755),
			"is dynamically linked (interpreter /lib/ld-linux.so.2)"},
		{"not an ELF", writeFile(t, "#!/bin/sh\n"), "cannot run inside the container"},
		{"missing", filepath.Join(t.TempDir(), "hull"), "cannot run inside the container"},
	} {
		err := staticLinuxBinary(tc.path, uid, gid, viewHost)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--init none") {
			t.Errorf("%s: %v, want %q and a pointer to --init none", tc.name, err, tc.want)
		}
	}

	// A real dynamically linked binary, as a hull built with cgo is.
	for _, p := range []string{"/bin/true", "/usr/bin/true"} {
		f, err := elf.Open(p)
		if err != nil {
			continue
		}
		libs, _ := f.ImportedLibraries()
		_ = f.Close()
		if len(libs) == 0 {
			continue
		}
		err = staticLinuxBinary(p, uid, gid, viewHost)
		if err == nil || !strings.Contains(err.Error(), "is dynamically linked") ||
			!strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Errorf("%s: %v, want it refused as dynamically linked", p, err)
		}
		break
	}
}

// writeFile writes content to a file of its own, mode 0755, and returns its
// path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hull")
	err := os.WriteFile(path, []byte(content), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// The execute bit that counts is the one the kernel would check for the
// user that runs the init. executableBy reads nothing from the file, so a
// mode without a read bit tests it as any user.
func TestStaticLinuxBinaryExecBit(t *testing.T) {
	machine, ok := elfMachines[runtime.GOARCH]
	if !ok {
		t.Skipf("no ELF machine for %s", runtime.GOARCH)
	}
	dir := t.TempDir()
	path := writeELF(t, dir, machine, "", 0o755)
	var st syscall.Stat_t
	err := syscall.Stat(path, &st)
	if err != nil {
		t.Fatal(err)
	}
	owner, group := st.Uid, st.Gid
	stranger, strangerGroup := owner+1000, group+1000
	if owner == 0 {
		stranger, strangerGroup = 4321, 4321
	}
	oldIDs := rootlessHostIDs
	t.Cleanup(func() { rootlessHostIDs = oldIDs })
	for _, tc := range []struct {
		mode     os.FileMode
		uid, gid uint32
		view     idView
		// daemonOwns says whether the rootless daemon runs as the file's
		// owner, which its namespace then maps to 0.
		daemonOwns bool
		ok         bool
	}{
		{0o700, owner, group, viewHost, false, true},
		{0o070, owner, group, viewHost, false, owner == 0},
		{0o750, stranger, group, viewHost, false, true},
		{0o705, stranger, group, viewHost, false, false},
		{0o751, stranger, strangerGroup, viewHost, false, true},
		{0o750, stranger, strangerGroup, viewHost, false, false},
		{0o100, 0, 0, viewHost, false, true},
		{0o644, 0, 0, viewHost, false, false},
		{0o755, owner, group, viewUserns, false, true},
		{0o750, owner, group, viewUserns, false, false},
		{0o750, 0, 0, viewUserns, false, false},
		// A rootless daemon run by the file's owner: its root owns the file.
		{0o700, 0, 0, viewRootless, true, true},
		// Its uid 1000 is a subordinate id on the host, not the owner, even
		// when the host's owner is uid 1000.
		{0o750, 1000, 1000, viewRootless, true, false},
		{0o751, 1000, 1000, viewRootless, true, true},
		{0o750, 1000, 0, viewRootless, true, true},
		// A daemon of another user maps neither owner nor group: even its
		// root needs the others' bit.
		{0o750, 0, 0, viewRootless, false, false},
		{0o751, 0, 0, viewRootless, false, true},
	} {
		err := os.Chmod(path, tc.mode)
		if err != nil {
			t.Fatal(err)
		}
		rootlessHostIDs = func() (uint32, uint32) {
			if tc.daemonOwns {
				return owner, group
			}
			return owner + 1, group + 1
		}
		err = executableBy(path, tc.uid, tc.gid, tc.view)
		if tc.ok != (err == nil) {
			t.Errorf("mode %o, uid %d, gid %d, view %d, daemon owns %v: %v, want taken %v", tc.mode, tc.uid,
				tc.gid, tc.view, tc.daemonOwns, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "is not executable by") {
			t.Errorf("mode %o: %v, want it refused for the execute bit", tc.mode, err)
		}
	}
}
