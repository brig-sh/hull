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

package main

import (
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/hvicmd"
	"github.com/brig-sh/hull/internal/hypervisors"
	"github.com/brig-sh/hull/internal/unikernels"
)

// The Windows run path builds the hvi command line in internal/hvicmd, since
// internal/hypervisors, urunc's builder trimmed for hull, finds and builds
// the macOS monitors only. These tests hold the two to the same output for
// the same inputs, so they cannot drift apart.

func TestHvicmdArgsMatchUruncHviDarwin(t *testing.T) {
	const hvi = "/opt/hvi"
	cases := []struct {
		name string
		args hypervisors.ExecArgs
		boot hvicmd.Boot
	}{
		{
			name: "container boot with two disks, a share and the gateway",
			args: hypervisors.ExecArgs{
				KernelPath: "/k/bzImage", InitrdPath: "/k/initrd",
				MemSizeB: 768 << 20, VCPUs: 3, Command: "panic=-1 console=ttyS0",
				BlockDevs: []hypervisors.BlockDevSpec{
					{Path: "/i/rootfs.ext4", ReadOnly: true}, {Path: "/i/upper.ext4"},
				},
				SharedDirs:    []hypervisors.SharedDirParams{{Path: "/ws", Tag: "share0", ReadOnly: true}},
				Net:           hypervisors.NetDevParams{UnixSocket: "/g/gw.sock.qemu", MAC: "52:54:00:aa:bb:cc"},
				AgentSockPath: "/i/agent.sock",
				GuestUID:      1000, GuestGID: 100,
			},
			boot: hvicmd.Boot{
				Path: hvi, Kernel: "/k/bzImage", Initramfs: "/k/initrd",
				MemMiB: 768, CPUs: 3, Cmdline: "panic=-1 console=ttyS0",
				Disks:      []hvicmd.Disk{{Path: "/i/rootfs.ext4", ReadOnly: true}, {Path: "/i/upper.ext4"}},
				Shares:     []hvicmd.Share{{Tag: "share0", Path: "/ws", ReadOnly: true, UID: 1000, GID: 100}},
				NetGateway: "/g/gw.sock.qemu", NetMAC: "52:54:00:aa:bb:cc",
				AgentSock: "/i/agent.sock",
			},
		},
		{
			name: "defaults",
			args: hypervisors.ExecArgs{KernelPath: "/k"},
			boot: hvicmd.Boot{Path: hvi, Kernel: "/k"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := hypervisors.NewHviDarwin(hvi).BuildExecCmd(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			got, err := tc.boot.Args()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("hvicmd\n got %q\nurunc %q", got, want)
			}
		})
	}
}

func TestHvicmdArgsRefuseWhatUruncRefuses(t *testing.T) {
	const hvi = "/opt/hvi"
	cases := []struct {
		name string
		args hypervisors.ExecArgs
		boot hvicmd.Boot
	}{
		{"comma in a disk path",
			hypervisors.ExecArgs{KernelPath: "/k", BlockDevs: []hypervisors.BlockDevSpec{{Path: "/a,b"}}},
			hvicmd.Boot{Path: hvi, Kernel: "/k", Disks: []hvicmd.Disk{{Path: "/a,b"}}}},
		{"duplicate disk",
			hypervisors.ExecArgs{KernelPath: "/k", BlockDevs: []hypervisors.BlockDevSpec{{Path: "/a"}, {Path: "/a"}}},
			hvicmd.Boot{Path: hvi, Kernel: "/k", Disks: []hvicmd.Disk{{Path: "/a"}, {Path: "/a"}}}},
		{"empty disk",
			hypervisors.ExecArgs{KernelPath: "/k", BlockDevs: []hypervisors.BlockDevSpec{{}}},
			hvicmd.Boot{Path: hvi, Kernel: "/k", Disks: []hvicmd.Disk{{}}}},
		{"comma in a share",
			hypervisors.ExecArgs{KernelPath: "/k", SharedDirs: []hypervisors.SharedDirParams{{Path: "/a,b", Tag: "t"}}},
			hvicmd.Boot{Path: hvi, Kernel: "/k", Shares: []hvicmd.Share{{Path: "/a,b", Tag: "t"}}}},
		{"duplicate tag",
			hypervisors.ExecArgs{KernelPath: "/k", SharedDirs: []hypervisors.SharedDirParams{{Path: "/a", Tag: "t"}, {Path: "/b", Tag: "t"}}},
			hvicmd.Boot{Path: hvi, Kernel: "/k", Shares: []hvicmd.Share{{Path: "/a", Tag: "t"}, {Path: "/b", Tag: "t"}}}},
		{"no kernel", hypervisors.ExecArgs{}, hvicmd.Boot{Path: hvi}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := hypervisors.NewHviDarwin(hvi).BuildExecCmd(tc.args); err == nil {
				t.Fatal("urunc accepted it; the case is not a refusal")
			}
			if _, err := tc.boot.Args(); err == nil {
				t.Fatal("hvicmd accepted what urunc refuses")
			}
		})
	}
}

// TestContainerBootCmdlineMatchesUrunc compares the builder with urunc's
// Linux.CommandString for hull's container boot. The console differs by
// architecture in urunc and is an input here; the tsc parameter is Windows
// only and is left out of the comparison.
func TestContainerBootCmdlineMatchesUrunc(t *testing.T) {
	console := "ttyS0"
	if runtime.GOARCH == "arm64" {
		console = "ttyAMA0"
	}
	cases := []struct {
		name string
		urun unikernels.LinuxNet
		host string
		mine hvicmd.Net
	}{
		{"none", unikernels.LinuxNet{}, "", hvicmd.Net{}},
		{"dhcp", unikernels.LinuxNet{DHCP: true}, "", hvicmd.Net{DHCP: true}},
		{"static in subnet",
			unikernels.LinuxNet{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}, "",
			hvicmd.Net{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}},
		{"static with a host name",
			unikernels.LinuxNet{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}, "web",
			hvicmd.Net{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1", Hostname: "web"}},
		{"static outside subnet",
			unikernels.LinuxNet{Address: "10.88.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}, "",
			hvicmd.Net{Address: "10.88.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := containerBootCmdline(hypervisors.HviVmm, containerRootOverlayBlock, tc.urun, tc.host)
			got := hvicmd.ContainerBootCmdline(console, tc.mine)
			if got != want {
				t.Fatalf("hvicmd %q\nurunc  %q", got, want)
			}
			if !strings.HasSuffix(got, " rdinit=/init") {
				t.Fatalf("no /init entry in %q", got)
			}
		})
	}
}
