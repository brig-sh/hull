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

// A read-only tagged share must go out over --share-ro, and a read-write one
// over --share. The flag carries the mode rather than a third positional, so
// the argument shape stays fixed; getting this wrong would hand the guest a
// writable mount of a directory the caller asked to protect.
func TestVzDarwinSharedDirReadOnly(t *testing.T) {
	args := ExecArgs{
		UnikernelPath: "/img/kernel",
		KernelPath:    "/img/kernel",
		Command:       "console=hvc0",
		SharedDirs: []SharedDirParams{
			{Path: "/host/rw", Tag: "rwtag"},
			{Path: "/host/ro", Tag: "rotag", ReadOnly: true},
		},
	}
	out, err := NewVzDarwin().BuildExecCmd(args)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	if !strings.Contains(joined, "--share /host/rw rwtag") {
		t.Errorf("read-write share should use --share:\n%s", joined)
	}
	if !strings.Contains(joined, "--share-ro /host/ro rotag") {
		t.Errorf("read-only share should use --share-ro:\n%s", joined)
	}
	// The dangerous regression: a read-only share silently emitted as --share.
	if strings.Contains(joined, "--share /host/ro") {
		t.Errorf("read-only share was emitted read-write:\n%s", joined)
	}
}

// Legacy root shares remain writable by default. Generic container boot opts
// into a read-only lower layer explicitly in the next test.
func TestVzDarwinRootShareStaysWritable(t *testing.T) {
	args := ExecArgs{
		UnikernelPath: "/img/kernel",
		KernelPath:    "/img/kernel",
		Command:       "console=hvc0",
		Sharedfs:      SharedfsParams{Path: "/host/root"},
		SharedDirs:    []SharedDirParams{{Path: "/host/ro", Tag: "rotag", ReadOnly: true}},
	}
	out, err := NewVzDarwin().BuildExecCmd(args)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	if !strings.Contains(joined, "--share /host/root fs0") {
		t.Errorf("root share must stay read-write:\n%s", joined)
	}
}

func TestVzDarwinContainerBootRootShareIsTaggedReadOnly(t *testing.T) {
	args := ExecArgs{
		UnikernelPath: "/host/Image",
		KernelPath:    "/host/Image",
		InitrdPath:    "/instance/container-initrd",
		Command:       "rdinit=/init console=hvc0",
		Sharedfs: SharedfsParams{
			Path: "/store/ubuntu/rootfs", Tag: "rootfs", ReadOnly: true,
		},
	}
	out, err := NewVzDarwin().BuildExecCmd(args)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	for _, want := range []string{
		"--kernel /host/Image",
		"--initrd /instance/container-initrd",
		"--share-ro /store/ubuntu/rootfs rootfs",
		"--cmdline rdinit=/init console=hvc0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in Vz command:\n%s", want, joined)
		}
	}
}

// The whole argv for a disk-backed guest with a MAC, a legacy RootfsPath
// that the block device overrides, and a QMP socket.
func TestVzDarwinCommand(t *testing.T) {
	v := &VzDarwin{vzRunnerPath: "/opt/hull/vz-runner"}
	v.SetQMPSocket("/run/hull/vz.qmp")
	out, err := v.BuildExecCmd(ExecArgs{
		KernelPath:   "/img/Image",
		MemSizeB:     512 * 1024 * 1024,
		VCPUs:        2,
		Command:      "console=hvc0 root=/dev/vda",
		BlockDevPath: "/img/root.img",
		RootfsPath:   t.TempDir(),
		Net:          NetDevParams{MAC: "52:54:00:aa:bb:cc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"/opt/hull/vz-runner",
		"--kernel", "/img/Image",
		"--mem", "512",
		"--cpus", "2",
		"--cmdline", "console=hvc0 root=/dev/vda",
		"--mac", "52:54:00:aa:bb:cc",
		"--rootfs", "/img/root.img",
		"--qmp", "/run/hull/vz.qmp",
	}; !slices.Equal(out, want) {
		t.Fatalf("got %v, want %v", out, want)
	}
}

// vz-runner relays the agent socket to the guest's vsock port, after --qmp.
func TestVzDarwinAgentSock(t *testing.T) {
	v := &VzDarwin{vzRunnerPath: "/opt/hull/vz-runner"}
	v.SetQMPSocket("/run/hull/vz.qmp")
	out, err := v.BuildExecCmd(ExecArgs{
		KernelPath:    "/img/Image",
		AgentSockPath: "/run/hull/agent.sock",
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--qmp", "/run/hull/vz.qmp", "--agent-sock", "/run/hull/agent.sock"}; !slices.Equal(out[len(out)-4:], want) {
		t.Fatalf("got %v, want it to end in %v", out, want)
	}
}

// vz-runner gets the instance name as --sandbox-id, as hvi does, after the
// agent socket.
func TestVzDarwinSandboxID(t *testing.T) {
	v := &VzDarwin{vzRunnerPath: "/opt/hull/vz-runner"}
	out, err := v.BuildExecCmd(ExecArgs{
		KernelPath:    "/img/Image",
		AgentSockPath: "/run/hull/agent.sock",
		ContainerID:   "alpine-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--agent-sock", "/run/hull/agent.sock", "--sandbox-id", "alpine-test"}; !slices.Equal(out[len(out)-4:], want) {
		t.Fatalf("got %v, want it to end in %v", out, want)
	}
	out, err = v.BuildExecCmd(ExecArgs{KernelPath: "/img/Image"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(out, "--sandbox-id") {
		t.Fatalf("no ContainerID, yet --sandbox-id was passed: %v", out)
	}
}

func TestVzDarwinGUI(t *testing.T) {
	tests := []struct {
		name  string
		gui   bool
		title string
		want  []string
	}{
		{name: "no window", title: "ignored", want: []string{}},
		{name: "window", gui: true, want: []string{"--gui"}},
		{name: "titled window", gui: true, title: "ubuntu", want: []string{"--gui", "--gui-title", "ubuntu"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := &VzDarwin{vzRunnerPath: "/opt/hull/vz-runner"}
			out, err := v.BuildExecCmd(ExecArgs{
				KernelPath:    "/img/Image",
				AgentSockPath: "/run/hull/agent.sock",
				GUI:           tt.gui,
				GUITitle:      tt.title,
			})
			if err != nil {
				t.Fatal(err)
			}
			idx := slices.Index(out, "/run/hull/agent.sock")
			if idx == -1 {
				t.Fatalf("no agent socket in %v", out)
			}
			if !slices.Equal(out[idx+1:], tt.want) {
				t.Fatalf("got %v, want %v", out[idx+1:], tt.want)
			}
		})
	}
}

// The QEMU darwin builder has no graphics window.
func TestQemuDarwinIgnoresGUI(t *testing.T) {
	q := NewQemuDarwin("/opt/homebrew/bin/qemu-system-aarch64")
	out, err := q.BuildExecCmd(ExecArgs{
		UnikernelPath: "/img/kernel",
		Command:       "console=hvc0",
		GUI:           true,
		GUITitle:      "ubuntu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(out, " "), "gui") || !slices.Contains(out, "-display") {
		t.Fatalf("QEMU must not open a window: %v", out)
	}
}

// A legacy RootfsPath directory is shared under tag rootfs.
func TestVzDarwinLegacyRootfsShare(t *testing.T) {
	dir := t.TempDir()
	out, err := NewVzDarwin().BuildExecCmd(ExecArgs{
		KernelPath: "/img/Image",
		RootfsPath: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(out, " "), "--share "+dir+" rootfs") {
		t.Fatalf("legacy root share missing: %v", out)
	}
}

func TestVzDarwinNeedsKernelPath(t *testing.T) {
	_, err := NewVzDarwin().BuildExecCmd(ExecArgs{UnikernelPath: "/img/kernel"})
	if err == nil || err.Error() != "kernel path required for Vz backend" {
		t.Fatalf("got %v", err)
	}
}

// PreExec creates the directory of the QMP socket.
func TestVzDarwinPreExecCreatesQMPDir(t *testing.T) {
	sockDir := filepath.Join(t.TempDir(), "run", "hull")
	v := NewVzDarwin()
	v.SetQMPSocket(filepath.Join(sockDir, "vz.qmp"))
	if err := v.PreExec(ExecArgs{}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sockDir)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", sockDir)
	}
}

// NewVMM("vz") fails only because no vz-runner sits next to the test binary.
func TestNewVMMVz(t *testing.T) {
	runner := NewVzDarwin().vzRunnerPath
	if _, err := os.Stat(runner); err == nil {
		vmm, err := NewVMM(VzVmm)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := vmm.(*VzDarwin); !ok {
			t.Fatalf("got %T", vmm)
		}
		return
	}
	_, err := NewVMM(VzVmm)
	if err == nil || !strings.Contains(err.Error(), "vz-runner not found at "+runner+": ") {
		t.Fatalf("got %v", err)
	}
}

func TestVzDarwinDisks(t *testing.T) {
	cases := []struct {
		name string
		args ExecArgs
		want []string
	}{
		{
			name: "no disk",
			args: ExecArgs{},
			want: nil,
		},
		{
			name: "legacy BlockDevPath is the root disk",
			args: ExecArgs{BlockDevPath: "/instance/root.ext4"},
			want: []string{"--rootfs", "/instance/root.ext4"},
		},
		{
			// vz-runner numbers the serials over --disk and --disk-ro only,
			// so the order here is the order of disk0, disk1.
			name: "BlockDevs keep their order and mode",
			args: ExecArgs{BlockDevs: []BlockDevSpec{
				{Path: "/store/lower.ext4", ReadOnly: true},
				{Path: "/instance/upper.ext4"},
			}},
			want: []string{"--disk-ro", "/store/lower.ext4", "--disk", "/instance/upper.ext4"},
		},
		{
			name: "BlockDevs win over BlockDevPath",
			args: ExecArgs{
				BlockDevPath: "/instance/root.ext4",
				BlockDevs:    []BlockDevSpec{{Path: "/store/lower.ext4", ReadOnly: true}},
			},
			want: []string{"--disk-ro", "/store/lower.ext4"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.args.KernelPath = "/host/Image"
			argv, err := NewVzDarwin().BuildExecCmd(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			got := diskArgs(argv)
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("disks: got %q, want %q\nargv: %v", got, tc.want, argv)
			}
		})
	}
}

func TestVzDarwinDisksRejected(t *testing.T) {
	cases := []struct {
		name  string
		disks []BlockDevSpec
		want  string
	}{
		{
			name:  "empty path",
			disks: []BlockDevSpec{{Path: "/store/lower.ext4", ReadOnly: true}, {}},
			want:  "vz: block device 1 has no path",
		},
		{
			name: "duplicate path",
			disks: []BlockDevSpec{
				{Path: "/instance/disk.ext4", ReadOnly: true},
				{Path: "/instance/disk.ext4"},
			},
			want: `vz: duplicate block device "/instance/disk.ext4"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewVzDarwin().BuildExecCmd(ExecArgs{
				KernelPath: "/host/Image",
				BlockDevs:  tc.disks,
			})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got error %v, want %q", err, tc.want)
			}
		})
	}
}

// Disks in BlockDevs leave the RootfsPath share in place, as they do the
// Sharedfs root share.
func TestVzDarwinDisksKeepRootfsPathShare(t *testing.T) {
	dir := t.TempDir()
	out, err := NewVzDarwin().BuildExecCmd(ExecArgs{
		KernelPath: "/host/Image",
		RootfsPath: dir,
		BlockDevs:  []BlockDevSpec{{Path: "/instance/upper.ext4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	for _, want := range []string{
		"--share " + dir + " rootfs",
		"--disk /instance/upper.ext4",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in Vz command:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "--rootfs") {
		t.Errorf("BlockDevs must not emit --rootfs:\n%s", joined)
	}
}

// The legacy root disk replaces the root share. Disks in BlockDevs do not:
// an overlay boot needs both the share and the disks on the command line.
func TestVzDarwinDisksKeepRootShare(t *testing.T) {
	share := SharedfsParams{Path: "/store/rootfs", ReadOnly: true}

	out, err := NewVzDarwin().BuildExecCmd(ExecArgs{
		KernelPath: "/host/Image",
		Sharedfs:   share,
		BlockDevs: []BlockDevSpec{
			{Path: "/store/lower.ext4", ReadOnly: true},
			{Path: "/instance/upper.ext4"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, " ")
	for _, want := range []string{
		"--share-ro /store/rootfs fs0",
		"--disk-ro /store/lower.ext4 --disk /instance/upper.ext4",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in Vz command:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "--rootfs") {
		t.Errorf("BlockDevs must not emit --rootfs:\n%s", joined)
	}

	out, err = NewVzDarwin().BuildExecCmd(ExecArgs{
		KernelPath:   "/host/Image",
		Sharedfs:     share,
		BlockDevPath: "/instance/root.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(out, " ")
	if !strings.Contains(joined, "--rootfs /instance/root.ext4") {
		t.Errorf("legacy root disk missing:\n%s", joined)
	}
	if strings.Contains(joined, "fs0") {
		t.Errorf("legacy root disk must replace the root share:\n%s", joined)
	}
}
