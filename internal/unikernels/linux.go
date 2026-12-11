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
	"fmt"
	"net"
	"regexp"
	"runtime"
)

const (
	// containerBootInit is the init of a generic container boot: /init in the
	// boot initrd. It is the init mode of the urunit binary, which mounts the
	// shared container rootfs, switches to it and becomes the supervisor of
	// the container's command. The exec agent runs inside that supervisor.
	containerBootInit string = "/init"
	defaultHostname   string = "urunc"
	// hullRootfsTag is the virtiofs tag hull shares a container's root under.
	hullRootfsTag = "rootfs"
)

// Linux is the kernel command line of a generic container boot: the boot
// initrd's /init mounts the root the line names and hands over to urunit.
// The container's command and environment reach the guest in files hull
// appends to the initrd, so the line carries neither.
type Linux struct {
	Monitor  string
	Hostname string
	Net      LinuxNet
	// RootFsType is block, virtiofs or overlay-block.
	RootFsType string
	// RootFsFsType is the filesystem of a block rootfs (e.g. ext4), spelled
	// as rootfstype= so the boot initrd's /init can mount /dev/vda.
	RootFsFsType string
}

type LinuxNet struct {
	Address string
	Gateway string
	Mask    string
	// DNS is the nameserver ip= names, read back from /proc/net/pnp in the
	// guest. Empty names none.
	DNS string
	// DHCP asks the kernel to configure eth0 over DHCP, in place of a static
	// address.
	DHCP bool
}

func isIPInSubnet(ln LinuxNet) bool {
	ip := net.ParseIP(ln.Address)
	gw := net.ParseIP(ln.Gateway)
	mask := net.IPMask(net.ParseIP(ln.Mask).To4())
	subnet := gw.Mask(mask)

	return ip.Mask(mask).Equal(subnet)
}

// hostnameRe matches a host name the kernel's ip= can carry: one label of at
// most 64 bytes, the size of the kernel's node name. A '.' ends the host name
// in ip=, a ':' ends the field, and the kernel splits its command line on
// blanks, '\v', '\f', '\r' and 0xA0.
var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// kernelHostname returns the host name for the kernel's ip= argument: the
// container's, or urunc when it is unset or invalid.
func kernelHostname(name string) string {
	if !hostnameRe.MatchString(name) {
		return defaultHostname
	}
	return name
}

// panicParam is how the guest's kernel handles a panic. A panicked guest
// resets at once, which ends the VM on every monitor but Vz:
// Virtualization.framework reboots it, so a guest whose init died would boot
// again and again. On Vz the panic just stops the guest.
func (l *Linux) panicParam() string {
	if l.Monitor == "vz" {
		return "panic=0"
	}
	return "panic=-1"
}

// ipParam is the kernel's ip= for eth0: DHCP, a static address with the
// host name and the nameserver when one is named, or nothing.
func (n LinuxNet) ipParam(hostname string) string {
	switch {
	case n.DHCP:
		return "ip=dhcp"
	case n.Address != "":
		ip := fmt.Sprintf("ip=%s::%s:%s:%s:eth0:off", n.Address, n.Gateway, n.Mask, kernelHostname(hostname))
		if n.DNS != "" {
			ip += ":" + n.DNS
		}
		return ip
	}
	return ""
}

func (l *Linux) CommandString() string {
	bootParams := l.panicParam()

	consoleStr := ""
	switch {
	case l.Monitor == "vz":
		// Vz provides a virtio console (hvc0). Prefer it over the emulated
		// UART, where every output byte costs a VM exit. With no UART in
		// use, also skip the 8250 driver probing at boot.
		consoleStr = "console=hvc0 8250.nr_uarts=0"
	case l.Monitor == "hvi" && runtime.GOARCH == "arm64":
		// hvi has no virtio console. Its arm64 UART is a PL011.
		consoleStr = "console=ttyAMA0"
	default:
		consoleStr = "console=ttyS0"
	}
	bootParams += " " + consoleStr

	switch l.RootFsType {
	case "block":
		rootParams := "root=/dev/vda rw"
		if l.RootFsFsType != "" {
			rootParams += " rootfstype=" + l.RootFsFsType
		}
		bootParams += " " + rootParams
	case "virtiofs":
		// /init mounts the root from root= and rootfstype=, and takes its
		// mount options from rootflags= only. hull asks for an overlay over
		// it with a marker in the initrd when the share is read-only.
		bootParams += " root=" + hullRootfsTag + " rootfstype=virtiofs"
	case "overlay-block":
		// The initrd's /urunc-rootfs-lower and /urunc-rootfs-upper name the
		// root, and /init refuses a root= next to them.
	}
	if ip := l.Net.ipParam(l.Hostname); ip != "" {
		bootParams += " " + ip
	}
	if !isIPInSubnet(l.Net) {
		bootParams += " URUNIT_DEFROUTE=1"
	}
	// Vz restarts the VM on a guest reset instead of exiting, so urunit
	// powers the guest off instead.
	if l.Monitor == "vz" {
		bootParams += " URUNIT_POWEROFF=1"
	}
	return bootParams + " rdinit=" + containerBootInit
}
