// Copyright (c) 2023-2026, Nubificus LTD
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hypervisors

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Qemu must emit the HVF accelerator, the Homebrew firmware path, and a
// stream netdev for the user-mode gateway — never the KVM/tap Linux flags.
func TestNewQemuDarwinCommand(t *testing.T) {
	q := NewQemuDarwin("/opt/homebrew/bin/qemu-system-aarch64")
	q.SetQMPSocket("/run/i/qmp.sock")
	args := ExecArgs{
		UnikernelPath: "/img/kernel",
		KernelPath:    "/img/kernel",
		Command:       "console=hvc0",
		Net:           NetDevParams{UnixSocket: "/tmp/gw.sock", MAC: "52:54:00:aa:bb:cc"},
	}
	out, err := q.BuildExecCmd(args)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	for _, want := range []string{"-accel hvf", "-L /opt/homebrew/share/qemu", "-netdev stream", "-qmp unix:/run/i/qmp.sock,"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in darwin command:\n%s", want, joined)
		}
	}
	for _, notWant := range []string{"-enable-kvm", "-netdev tap"} {
		if strings.Contains(joined, notWant) {
			t.Errorf("unexpected Linux flag %q in darwin command", notWant)
		}
	}
}

// On darwin QEMU itself attaches the container rootfs: BlockDevPath as a raw
// disk, a RootfsPath directory over 9p under tag rootfs, a RootfsPath file as
// an initrd, and one 9p export per SharedDirs entry.
func TestQemuDarwinRootfsArgs(t *testing.T) {
	q := NewQemuDarwin("/opt/homebrew/bin/qemu-system-aarch64")
	dir := t.TempDir()
	file := filepath.Join(dir, "rootfs.cpio")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		args ExecArgs
		want []string
	}{
		{
			name: "block device",
			args: ExecArgs{BlockDevPath: "/img/root.img", RootfsPath: dir},
			want: []string{"-drive format=raw,file=/img/root.img,if=virtio"},
		},
		{
			name: "directory",
			args: ExecArgs{RootfsPath: dir},
			want: []string{
				"-fsdev local,id=rootdev,security_model=none,path=" + dir,
				"-device virtio-9p-pci,fsdev=rootdev,mount_tag=rootfs",
			},
		},
		{
			name: "file",
			args: ExecArgs{RootfsPath: file},
			want: []string{"-initrd " + file},
		},
		{
			name: "shared dirs",
			args: ExecArgs{SharedDirs: []SharedDirParams{{Path: "/host/data", Tag: "data"}}},
			want: []string{
				"-fsdev local,id=data,security_model=none,path=/host/data",
				"-device virtio-9p-pci,fsdev=data,mount_tag=data",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.args.UnikernelPath = "/img/kernel"
			tt.args.Command = "console=hvc0"
			out, err := q.BuildExecCmd(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(out, " ")
			for _, want := range tt.want {
				if !strings.Contains(joined, want) {
					t.Errorf("expected %q in %s", want, joined)
				}
			}
		})
	}
}

// A disk.img next to the unikernel boots with EDK2, without -kernel or
// -append.
func TestQemuDarwinDiskImageBootsWithEDK2(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "disk.img"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	q := NewQemuDarwin("/opt/homebrew/bin/qemu-system-aarch64")
	out, err := q.BuildExecCmd(ExecArgs{
		UnikernelPath: filepath.Join(dir, "kernel"),
		Command:       "console=hvc0",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	for _, want := range []string{
		"-drive format=raw,file=" + filepath.Join(dir, "disk.img") + ",if=virtio",
		"-bios /opt/homebrew/share/qemu/edk2-aarch64-code.fd",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in %s", want, joined)
		}
	}
	if slices.Contains(out, "-kernel") || slices.Contains(out, "-append") {
		t.Errorf("a disk image boots without -kernel and -append: %v", out)
	}
}

// A backend nobody gave a socket starts no QMP server: a default path in a
// shared directory would be one another user could claim.
func TestNewQemuDarwinHasNoDefaultQMPSocket(t *testing.T) {
	out, err := NewQemuDarwin("qemu-system-aarch64").BuildExecCmd(ExecArgs{
		UnikernelPath: "/img/kernel",
		KernelPath:    "/img/kernel",
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(out, "-qmp") {
		t.Errorf("a QMP socket without SetQMPSocket: %q", out)
	}
}

// A qemu binary planted in a directory any local user can write to would run
// with the operator's privileges. /tmp was once a candidate.
func TestQemuCandidatesAreNotInWorldWritableDirs(t *testing.T) {
	for _, c := range qemuCandidates {
		dir := filepath.Dir(c)
		for _, bad := range []string{"/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"} {
			if dir == bad || strings.HasPrefix(dir, bad+"/") {
				t.Errorf("qemu candidate %s is under %s", c, bad)
			}
		}
	}
}

// darwinQemuPath takes a candidate that is a file before PATH, and PATH when
// no candidate is one.
func TestDarwinQemuPathOrder(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "qemu-system-aarch64")
	if err := os.WriteFile(file, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	oldCandidates, oldLookPath := qemuCandidates, lookPath
	t.Cleanup(func() { qemuCandidates, lookPath = oldCandidates, oldLookPath })
	lookPath = func(string) (string, error) { return "/from/path/qemu-system-aarch64", nil }

	qemuCandidates = []string{filepath.Join(dir, "missing"), dir, file}
	if got, err := darwinQemuPath(); err != nil || got != file {
		t.Errorf("with a candidate file: got %q, %v; want %q", got, err, file)
	}
	qemuCandidates = []string{filepath.Join(dir, "missing"), dir}
	if got, err := darwinQemuPath(); err != nil || got != "/from/path/qemu-system-aarch64" {
		t.Errorf("without one: got %q, %v; want the PATH result", got, err)
	}

	// A file in a directory any user can write to is not taken.
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(open, "qemu-system-aarch64")
	if err := os.WriteFile(planted, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	qemuCandidates = []string{planted, file}
	if got, err := darwinQemuPath(); err != nil || got != file {
		t.Errorf("with a world-writable candidate first: got %q, %v; want %q", got, err, file)
	}
}
