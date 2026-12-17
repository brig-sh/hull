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

// NetDevParams describes the guest's network device and, for a unikernel,
// the address it is told to take.
type NetDevParams struct {
	IP      string // The guest's address
	Mask    string // The guest's netmask
	Gateway string // The guest's gateway
	MAC     string // The MAC address of the guest network device
	TapDev  string // Set when the guest uses vmnet-shared
	// UnixSocket is a unix socket that carries the guest's network traffic
	// to a user-mode network gateway: a QEMU stream netdev or hvi's
	// --net-gateway.
	UnixSocket string
}

type SharedfsParams struct {
	Type     string // The type of shared-fs 9p or virtiofs
	Path     string // The path in the host to share with guest
	Tag      string // The guest mount tag; empty means the backend default
	ReadOnly bool   // Export the share read-only
}

// SharedDirParams describes an extra host directory that a backend exports
// to the guest next to the rootfs share.
type SharedDirParams struct {
	Path     string // The host directory
	Tag      string // The guest mount tag
	ReadOnly bool   // Export the directory read-only
}

// BlockDevSpec describes one disk image attached to the guest as virtio-blk.
type BlockDevSpec struct {
	Path     string // The path to the disk image on the host
	ReadOnly bool   // Attach the disk read-only
}

// ExecArgs holds the data a backend needs to build the monitor's argv.
type ExecArgs struct {
	ContainerID   string // The container ID
	Command       string // The guest's kernel command line
	MemSizeB      uint64 // The size of the memory provided to the VM in bytes
	VCPUs         uint   // The number of vCPUs to allocate
	UnikernelPath string // The path of the unikernel inside rootfs
	InitrdPath    string // The path to the initrd of the guest
	Net           NetDevParams
	Sharedfs      SharedfsParams

	KernelPath    string            // The kernel image, when it is not UnikernelPath
	RootfsPath    string            // A directory or file rootfs for the guest
	BlockDevPath  string            // A raw image attached as virtio-blk
	AgentSockPath string            // The host unix socket the VMM bridges to the guest agent
	SharedDirs    []SharedDirParams // Extra host directories exported to the guest
	// BlockDevs are the disks to attach, in the order they go on the VMM's
	// command line. The guest finds each one by its serial, disk<N>, where N
	// is its position here, so the order matters. BlockDevPath is the older
	// single-disk form; it counts as one writable disk when BlockDevs is
	// empty, and is ignored otherwise. Use EffectiveBlockDevs to read both.
	// Read by hvi and Vz.
	BlockDevs []BlockDevSpec
	GuestUID  uint32 // The uid that owns the exported files in the guest
	GuestGID  uint32 // The gid that owns the exported files in the guest
	GUI       bool   // Open a window for the guest display
	GUITitle  string // The title of that window
	// NestedVirt gives the guest EL2, so its kernel can run KVM. Read by
	// hvi, which takes it as --nested-virt. vz-runner takes the same flag
	// from hull's own append, as it does --rosetta.
	NestedVirt bool
}

// EffectiveBlockDevs returns the disks to attach, in order: BlockDevs when
// it is set, else BlockDevPath as a single writable disk, else nil.
func (a ExecArgs) EffectiveBlockDevs() []BlockDevSpec {
	if len(a.BlockDevs) > 0 {
		return a.BlockDevs
	}
	if a.BlockDevPath != "" {
		return []BlockDevSpec{{Path: a.BlockDevPath}}
	}
	return nil
}
