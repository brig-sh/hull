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

package unikernels

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A container boot names its root by kind: the virtiofs tag rootfs with
// rootfstype=; a block root names /dev/vda; an overlay-block root is named by
// the initrd's markers, so its line names no root. Vz reboots on a reset, so
// its guest powers off at the end and only stops on a panic; hvi exits on
// either.
func TestLinuxDarwinContainerBoot(t *testing.T) {
	vz := &Linux{
		Monitor:    "vz",
		RootFsType: "virtiofs",
		Net:        LinuxNet{DHCP: true},
	}
	cmdline := vz.CommandString()
	if !strings.HasPrefix(cmdline, "panic=0 ") {
		t.Errorf("vz: %q", cmdline)
	}
	for _, want := range []string{"console=hvc0", "ip=dhcp", "URUNIT_POWEROFF=1",
		"root=rootfs", "rootfstype=virtiofs", "rdinit=/init"} {
		if !slices.Contains(strings.Fields(cmdline), want) {
			t.Errorf("vz: %q lacks %q", cmdline, want)
		}
	}
	for _, notWant := range []string{"vz-init", "fs0", " -- "} {
		if strings.Contains(cmdline, notWant) {
			t.Errorf("vz: %q has %q", cmdline, notWant)
		}
	}

	overlayBlock := &Linux{Monitor: "hvi", RootFsType: "overlay-block"}
	cmdline = overlayBlock.CommandString()
	if strings.Contains(cmdline, "root=") || !strings.HasSuffix(cmdline, " rdinit=/init") {
		t.Errorf("overlay-block: %q", cmdline)
	}

	hvi := &Linux{
		Monitor:      "hvi",
		RootFsType:   "block",
		RootFsFsType: "ext4",
		Net: LinuxNet{Address: "192.168.64.2", Gateway: "192.168.64.1",
			Mask: "255.255.255.0", DNS: "192.168.64.1"},
	}
	cmdline = hvi.CommandString()
	for _, want := range []string{
		"root=/dev/vda rw rootfstype=ext4",
		"ip=192.168.64.2::192.168.64.1:255.255.255.0:urunc:eth0:off:192.168.64.1",
	} {
		if !strings.Contains(cmdline, want) {
			t.Errorf("hvi: %q lacks %q", cmdline, want)
		}
	}
	if !strings.HasPrefix(cmdline, "panic=-1 ") || !strings.HasSuffix(cmdline, " rdinit=/init") ||
		strings.Contains(cmdline, "URUNIT_POWEROFF") || strings.Contains(cmdline, "URUNIT_DEFROUTE") {
		t.Errorf("hvi: %q", cmdline)
	}

	// A gateway off the guest's subnet needs urunit to add the default route.
	offNet := &Linux{Monitor: "hvi", RootFsType: "virtiofs", Net: LinuxNet{
		Address: "10.0.0.2", Gateway: "192.168.64.1", Mask: "255.255.255.0"}}
	if cmdline := offNet.CommandString(); !strings.Contains(cmdline, " URUNIT_DEFROUTE=1") {
		t.Errorf("off-subnet gateway: %q", cmdline)
	}
}

func TestUnikraftNetArgs(t *testing.T) {
	withNet := Params{IP: "10.0.0.2", Gateway: "10.0.0.1", Mask: "255.255.255.0"}

	testCases := []struct {
		name        string
		version     string
		net         Params
		wantNet     UnikraftNet
		wantInitErr error
	}{
		{
			name:    "current with address",
			version: "0.17.0",
			net:     withNet,
			wantNet: UnikraftNet{Address: "netdev.ip=10.0.0.2/24:10.0.0.1:8.8.8.8"},
		},
		{
			name:    "current without address",
			version: "0.17.0",
		},
		{
			name:        "undefined version without address",
			wantInitErr: ErrUndefinedVersion,
		},
		{
			name:    "compat with address",
			version: "0.15.0",
			net:     withNet,
			wantNet: UnikraftNet{
				Address: "netdev.ipv4_addr=10.0.0.2",
				Gateway: "netdev.ipv4_gw_addr=10.0.0.1",
				Mask:    "netdev.ipv4_subnet_mask=255.255.255.0",
			},
		},
		{
			name:    "compat without address",
			version: "0.15.0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := New(UnikraftUnikernel)
			if err != nil {
				t.Fatal(err)
			}
			p := tc.net
			p.CmdLine = []string{"/app"}
			p.Version = tc.version
			p.RootfsType = "initrd"
			err = u.Init(p)
			if !errors.Is(err, tc.wantInitErr) {
				t.Fatalf("Init: got %v, want %v", err, tc.wantInitErr)
			}
			if got := u.(*Unikraft).Net; got != tc.wantNet {
				t.Errorf("net: got %+v, want %+v", got, tc.wantNet)
			}
			cmd, err := u.CommandString()
			if err != nil {
				t.Fatal(err)
			}
			if tc.net.IP == "" && strings.Contains(cmd, "netdev.") {
				t.Errorf("no address, but %q", cmd)
			}
			if tc.net.IP != "" && !strings.Contains(cmd, tc.wantNet.Address) {
				t.Errorf("%q lacks %q", cmd, tc.wantNet.Address)
			}
			if !strings.HasSuffix(cmd, "-- /app") {
				t.Errorf("command must end with the app cmdline: %q", cmd)
			}
		})
	}
}

// New returns every family hull renders a unikernel command line for, and no
// other. A generic container boot's line comes from Linux, not from New.
func TestNewFamilies(t *testing.T) {
	for _, family := range []string{"rumprun", "unikraft", "mirage", "mewz", "hermit", "freebsd"} {
		if _, err := New(family); err != nil {
			t.Errorf("New(%q): %v", family, err)
		}
	}
	for _, family := range []string{"linux", "hermit_rs", "unknown", ""} {
		if _, err := New(family); !errors.Is(err, ErrNotSupportedUnikernel) {
			t.Errorf("New(%q): got %v", family, err)
		}
	}
}

// The command lines urunc ce4d453 rendered for the inputs hull's run path
// passes: the application's arguments, the image's environment, the version
// annotation, the rootfs type, and the address hull's gateway hands out.
// hull also passed the monitor and the initrd path; none of these families
// reads either one when it renders the line. Each want string is urunc's
// output, captured by running its renderer on Linux.
func TestUnikernelCommandLinesMatchUrunc(t *testing.T) {
	args := []string{"/app", "-c", "/etc/app.conf"}
	env := []string{"PATH=/usr/bin:/bin", "GREETING=hello world", `QUOTE="x"`}
	net24 := Params{IP: "10.87.0.10", Mask: "255.255.255.0", Gateway: "10.87.0.1"}
	net16 := Params{IP: "10.87.3.10", Mask: "255.255.0.0", Gateway: "10.87.0.1"}
	with := func(net Params, cmd, env []string, rootfs string) Params {
		net.CmdLine = cmd
		net.EnvVars = env
		net.RootfsType = rootfs
		return net
	}

	testCases := []struct {
		family  string
		name    string
		params  Params
		want    string
		wantErr bool
	}{
		{"rumprun", "address, args, env", with(net24, args, env, "block"),
			`{"cmdline":"/app -c /etc/app.conf","env":"PATH=/usr/bin:/bin","env":"GREETING=hello world","env":"QUOTE=\"x\"","net":{"if":"ukvmif0","cloner":"True","type":"inet","method":"static","addr":"10.87.0.10","mask":"1","gw":"10.87.0.1"}}`, false},
		{"rumprun", "/16 address", with(net16, args, nil, ""),
			`{"cmdline":"/app -c /etc/app.conf","net":{"if":"ukvmif0","cloner":"True","type":"inet","method":"static","addr":"10.87.3.10","mask":"1","gw":"10.87.0.1"}}`, false},
		{"rumprun", "no address, no args, no env", with(Params{}, nil, nil, ""),
			`{"cmdline":""}`, false},
		{"rumprun", "no address, env", with(Params{}, args, env, "initrd"),
			`{"cmdline":"/app -c /etc/app.conf","env":"PATH=/usr/bin:/bin","env":"GREETING=hello world","env":"QUOTE=\"x\""}`, false},
		{"mirage", "address and args", with(net24, args, env, "block"),
			"--ipv4=10.87.0.10/24 --ipv4-gateway=10.87.0.1 /app -c /etc/app.conf", false},
		{"mirage", "/16 address", with(net16, args, nil, ""),
			"--ipv4=10.87.3.10/16 --ipv4-gateway=10.87.0.1 /app -c /etc/app.conf", false},
		{"mirage", "no address, args", with(Params{}, args, nil, ""),
			"  /app -c /etc/app.conf", false},
		{"mirage", "no address, no args", with(Params{}, nil, nil, ""),
			"  ", false},
		{"mewz", "address", with(net24, args, env, ""),
			"ip=10.87.0.10/24 gateway=10.87.0.1", false},
		{"mewz", "/16 address", with(net16, nil, nil, ""),
			"ip=10.87.3.10/16 gateway=10.87.0.1", false},
		{"mewz", "no address", with(Params{}, args, nil, ""),
			"", false},
		{"hermit", "address and args", with(net24, args, env, "initrd"),
			"ip=10.87.0.10/24:10.87.0.1 -- /app -c /etc/app.conf", false},
		{"hermit", "/16 address, no args", with(net16, nil, nil, "initrd"),
			"ip=10.87.3.10/16:10.87.0.1", false},
		{"hermit", "no address, args", with(Params{}, args, nil, ""),
			"/app -c /etc/app.conf", false},
		{"hermit", "no address, no args", with(Params{}, nil, nil, ""),
			"", false},
		{"freebsd", "block root, own init, address", with(net24, []string{"/sbin/init", "-s"}, env, "block"),
			"vfs.root.mountfrom=ufs:/dev/vtbd0 init_path=/sbin/init", false},
		{"freebsd", "9pfs root, own init", with(Params{}, []string{"/sbin/init"}, nil, "9pfs"),
			"vfs.root.mountfrom=p9fs:fs0 init_path=/sbin/init", false},
		{"freebsd", "block root, no args", with(net16, nil, nil, "block"),
			"vfs.root.mountfrom=ufs:/dev/vtbd0", false},
		{"freebsd", "initrd root", with(Params{}, []string{"/sbin/init"}, nil, "initrd"), "", true},
		{"freebsd", "virtiofs root", with(Params{}, []string{"/sbin/init"}, nil, "virtiofs"), "", true},
		{"freebsd", "no root", with(Params{}, []string{"/sbin/init"}, nil, ""), "", true},
		// urunc wrote urunit's configuration to /urunit.conf on the host
		// and failed where it could not create that file.
		{"freebsd", "urunit init", with(net24, []string{"/urunit", "/bin/sh"}, nil, "block"), "", true},
	}

	for _, tc := range testCases {
		t.Run(tc.family+"/"+tc.name, func(t *testing.T) {
			u, err := New(tc.family)
			if err != nil {
				t.Fatal(err)
			}
			err = u.Init(tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Init accepted the input")
				}
				return
			}
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			got, err := u.CommandString()
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
