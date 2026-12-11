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
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// qemuFirmware is the directory QEMU loads its bios and data from.
const qemuFirmware = "/opt/homebrew/share/qemu"

// Qemu is QEMU with Hypervisor.framework acceleration on macOS.
type Qemu struct {
	binaryPath string
	qmpSocket  string // QMP socket; "" means none
}

// NewQemuDarwin returns the QEMU backend configured for macOS:
// Hypervisor.framework acceleration and Homebrew firmware. It has no QMP
// socket until SetQMPSocket names one.
func NewQemuDarwin(binaryPath string) *Qemu {
	return &Qemu{binaryPath: binaryPath}
}

func (q *Qemu) BuildExecCmd(args ExecArgs) ([]string, error) {
	qemuMem := BytesToStringMB(args.MemSizeB)
	exArgs := []string{
		q.binaryPath,
		"-m", qemuMem + "M",
		"-L", qemuFirmware, // Set the path for qemu bios/data
		"-cpu", "host", // Choose CPU
		"-accel", "hvf",
		"-display", "none", // Disable graphic output
		"-vga", "none",
		"-monitor", "null",
	}
	// The guest boot cmdline selects the console device: a guest asking
	// for hvc0 gets a virtio console, where console I/O rides virtqueues
	// instead of trapping to the VMM on every UART register access. Any
	// other guest keeps the emulated UART on stdio. signal=off leaves
	// terminal signals (e.g. Ctrl-C) to the guest instead of QEMU.
	if strings.Contains(args.Command, "console=hvc0") {
		exArgs = append(exArgs,
			"-chardev", "stdio,id=urunc-console,signal=off",
			"-device", "virtio-serial-pci",
			"-device", "virtconsole,chardev=urunc-console",
		)
	} else {
		exArgs = append(exArgs, "-serial", "stdio")
	}

	// The exec agent transport on macOS, which has no vhost-vsock: a
	// virtio-serial port bridged to a host unix socket. The guest agent
	// finds the port by its name in sysfs, so the name must match the
	// agent's virtio port name. One virtio-serial-pci serves both the
	// console and the agent port.
	if args.AgentSockPath != "" {
		if !slices.Contains(exArgs, "virtio-serial-pci") {
			exArgs = append(exArgs, "-device", "virtio-serial-pci")
		}
		exArgs = append(exArgs,
			"-chardev", "socket,id=uragent0,path="+args.AgentSockPath+",server=on,wait=off",
			"-device", "virtserialport,chardev=uragent0,name=io.urunc.agent.0",
		)
	}

	if args.VCPUs > 0 {
		exArgs = append(exArgs, "-smp", strconv.FormatUint(uint64(args.VCPUs), 10))
	}

	if runtime.GOARCH == "arm64" {
		exArgs = append(exArgs, "-M", "virt")
	}

	// Kernel or disk image. A disk.img next to the unikernel boots directly
	// with EDK2 firmware; otherwise QEMU boots the kernel, KernelPath or else
	// UnikernelPath.
	useDiskImage := false
	kernelPath := args.UnikernelPath
	if args.KernelPath != "" {
		kernelPath = args.KernelPath
	}
	diskImagePath := filepath.Join(filepath.Dir(args.UnikernelPath), "disk.img")
	if _, err := os.Stat(diskImagePath); err == nil {
		exArgs = append(exArgs,
			"-drive", "format=raw,file="+diskImagePath+",if=virtio",
			"-bios", qemuFirmware+"/edk2-aarch64-code.fd",
		)
		useDiskImage = true
	}
	if !useDiskImage {
		exArgs = append(exArgs, "-kernel", kernelPath)
	}

	exArgs = append(exArgs, q.netCli(args)...)

	if args.InitrdPath != "" {
		exArgs = append(exArgs, "-initrd", args.InitrdPath)
	}

	// QEMU also realizes the container rootfs, as a raw disk, a 9p share
	// (directory) or an initrd (file), plus any extra tagged shares.
	exArgs = append(exArgs, q.darwinRootfsArgs(args)...)
	for _, dir := range args.SharedDirs {
		exArgs = append(exArgs,
			"-fsdev", "local,id="+dir.Tag+",security_model=none,path="+dir.Path,
			"-device", "virtio-9p-pci,fsdev="+dir.Tag+",mount_tag="+dir.Tag,
		)
	}

	if q.qmpSocket != "" {
		exArgs = append(exArgs, "-qmp", "unix:"+q.qmpSocket+",server,nowait")
	}

	// A disk image carries its own boot configuration, so -append only
	// goes with a kernel.
	if !useDiskImage {
		exArgs = append(exArgs, "-append", args.Command)
	}
	return exArgs, nil
}

// netCli returns the network arguments: a stream netdev to a user-mode
// gateway socket, or vmnet-shared, or no network.
func (q *Qemu) netCli(args ExecArgs) []string {
	if args.Net.UnixSocket != "" {
		return []string{
			"-netdev", "stream,id=net0,addr.type=unix,addr.path=" + args.Net.UnixSocket,
			"-device", "virtio-net-pci,netdev=net0,mac=" + args.Net.MAC,
		}
	}
	if args.Net.TapDev != "" {
		return []string{
			"-netdev", "vmnet-shared,id=net0",
			"-device", "virtio-net-pci,netdev=net0,mac=" + args.Net.MAC,
		}
	}
	return []string{"-nic", "none"}
}

// darwinRootfsArgs attaches BlockDevPath as a raw virtio disk, or shares a
// RootfsPath directory over 9p (mount tag rootfs), or attaches a RootfsPath
// file as an initrd.
//
// It does not read ExecArgs.Sharedfs, as the hvi and vz backends do: a
// container boot, the only run that sets it, runs on vz or hvi, never on qemu.
func (q *Qemu) darwinRootfsArgs(args ExecArgs) []string {
	if args.BlockDevPath != "" {
		return []string{"-drive", "format=raw,file=" + args.BlockDevPath + ",if=virtio"}
	}
	if args.RootfsPath == "" {
		return nil
	}
	if info, err := os.Stat(args.RootfsPath); err == nil && info.IsDir() {
		return []string{
			"-fsdev", "local,id=rootdev,security_model=none,path=" + args.RootfsPath,
			"-device", "virtio-9p-pci,fsdev=rootdev,mount_tag=rootfs",
		}
	}
	return []string{"-initrd", args.RootfsPath}
}

// PreExec removes a stale QMP socket left by an earlier run, so QEMU can
// bind it again.
func (q *Qemu) PreExec(_ ExecArgs) error {
	if q.qmpSocket != "" {
		if err := os.Remove(q.qmpSocket); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale QMP socket %s: %w", q.qmpSocket, err)
		}
	}
	return nil
}

// SetQMPSocket sets the QMP socket.
func (q *Qemu) SetQMPSocket(path string) { q.qmpSocket = path }

// SetBinaryPath overrides the QEMU binary path.
func (q *Qemu) SetBinaryPath(path string) { q.binaryPath = path }
