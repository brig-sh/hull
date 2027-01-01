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
	"fmt"
	"os"
	"path/filepath"
)

// VzDarwin implements the VMM interface for Apple Virtualization.framework
type VzDarwin struct {
	vzRunnerPath string
	qmpSocket    string
}

// NewVzDarwin creates a new Vz VMM instance
func NewVzDarwin() *VzDarwin {
	// Find vz-runner in the same directory as the running executable
	exePath, err := os.Executable()
	if err != nil {
		exePath = "./vz-runner"
	} else {
		exePath = filepath.Join(filepath.Dir(exePath), "vz-runner")
	}

	return &VzDarwin{
		vzRunnerPath: exePath,
	}
}

// BuildExecCmd builds the command to launch the VM via vz-runner
func (v *VzDarwin) BuildExecCmd(args ExecArgs) ([]string, error) {
	if args.KernelPath == "" {
		return nil, fmt.Errorf("kernel path required for Vz backend")
	}

	cmdArgs := []string{
		v.vzRunnerPath,
		"--kernel", args.KernelPath,
		"--mem", fmt.Sprintf("%d", args.MemSizeB/(1024*1024)),
		"--cpus", fmt.Sprintf("%d", args.VCPUs),
	}

	// Add initrd if provided
	if args.InitrdPath != "" {
		cmdArgs = append(cmdArgs, "--initrd", args.InitrdPath)
	}

	// Add kernel cmdline
	if args.Command != "" {
		cmdArgs = append(cmdArgs, "--cmdline", args.Command)
	}

	// Deterministic MAC address for the NAT network device, so the guest's
	// DHCP lease (and therefore its IP) can be found on the host by MAC.
	if args.Net.MAC != "" {
		cmdArgs = append(cmdArgs, "--mac", args.Net.MAC)
	}

	// Legacy single block device: attach the ext4 image as the root disk. It
	// takes the place of any root share. Only when BlockDevs is empty; disks
	// listed there go out over --disk below and leave the root share alone.
	switch {
	case len(args.BlockDevs) == 0 && args.BlockDevPath != "":
		cmdArgs = append(cmdArgs, "--rootfs", args.BlockDevPath)
	case args.Sharedfs.Path != "":
		// Root filesystem over virtiofs. Mount tag fs0 matches the shared Linux
		// unikernel builder's cmdline (root=fs0 rootfstype=virtiofs), the same
		// convention the QEMU backend uses, so both monitors boot the identical
		// kernel command line.
		flag := "--share"
		if args.Sharedfs.ReadOnly {
			flag = "--share-ro"
		}
		tag := args.Sharedfs.Tag
		if tag == "" {
			tag = "fs0"
		}
		cmdArgs = append(cmdArgs, flag, args.Sharedfs.Path, tag)
	case args.RootfsPath != "" && args.InitrdPath == "":
		// Legacy root share: a caller that builds its own kernel command line
		// (e.g. the macOS product with root=rootfs) passes RootfsPath instead
		// of Sharedfs; share it under mount tag "rootfs" to match, mirroring
		// the QEMU backend's darwinRootfsArgs.
		info, err := os.Stat(args.RootfsPath)
		if err == nil && info.IsDir() {
			cmdArgs = append(cmdArgs, "--share", args.RootfsPath, "rootfs")
		}
	}

	// Additional disks, one flag per disk in order. vz-runner gives each the
	// serial disk<N> by its position across --disk and --disk-ro (a --rootfs
	// disk is not counted), and the guest finds its disks by serial.
	disks, err := blockDevArgs("vz", args.BlockDevs)
	if err != nil {
		return nil, err
	}
	cmdArgs = append(cmdArgs, disks...)

	// Additional tagged shares (one --share per directory). A read-only share
	// goes over --share-ro, a separate flag rather than a third positional, so
	// the argument shape stays fixed and an older runner cannot mistake a mode
	// for a tag.
	for _, dir := range args.SharedDirs {
		flag := "--share"
		if dir.ReadOnly {
			flag = "--share-ro"
		}
		cmdArgs = append(cmdArgs, flag, dir.Path, dir.Tag)
	}

	// QMP socket for graceful shutdown control
	if v.qmpSocket != "" {
		cmdArgs = append(cmdArgs, "--qmp", v.qmpSocket)
	}

	// Agent transport: vz-runner bridges this host unix socket to guest
	// vsock port 1024, where urunit-agent serves exec sessions.
	if args.AgentSockPath != "" {
		cmdArgs = append(cmdArgs, "--agent-sock", args.AgentSockPath)
	}

	// The instance this VM serves, as hvi gets it: vz-runner names it in its
	// log, and it is on the runner's argv for anything matching processes to
	// instances.
	if args.ContainerID != "" {
		cmdArgs = append(cmdArgs, "--sandbox-id", args.ContainerID)
	}

	// Graphics window: vz-runner attaches a VZVirtioGraphicsDevice and hosts
	// the VM in an NSWindow. Only Vz has it; the QEMU darwin builder never
	// emits these flags.
	if args.GUI {
		cmdArgs = append(cmdArgs, "--gui")
		if args.GUITitle != "" {
			cmdArgs = append(cmdArgs, "--gui-title", args.GUITitle)
		}
	}

	return cmdArgs, nil
}

// PreExec performs any pre-execution setup
func (v *VzDarwin) PreExec(_ ExecArgs) error {
	// Create QMP socket directory if needed
	if v.qmpSocket != "" {
		sockDir := filepath.Dir(v.qmpSocket)
		if err := os.MkdirAll(sockDir, 0700); err != nil {
			return fmt.Errorf("failed to create QMP socket directory: %w", err)
		}
	}
	return nil
}

// Ok checks if the Vz backend is available
func (v *VzDarwin) Ok() error {
	// Check if vz-runner exists and is executable
	info, err := os.Stat(v.vzRunnerPath)
	if err != nil {
		return fmt.Errorf("vz-runner not found at %s: %w", v.vzRunnerPath, err)
	}

	if info.IsDir() {
		return fmt.Errorf("vz-runner is a directory, not an executable")
	}

	return nil
}

// SetQMPSocket sets the QMP socket path for this instance
func (v *VzDarwin) SetQMPSocket(path string) {
	v.qmpSocket = path
}
