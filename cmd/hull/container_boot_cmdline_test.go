//go:build darwin

package main

import (
	"strings"
	"testing"

	"github.com/urunc-dev/urunc/pkg/unikontainers/hypervisors"
	"github.com/urunc-dev/urunc/pkg/unikontainers/unikernels"
)

func hasParam(cmdline, p string) bool {
	return strings.Contains(" "+cmdline+" ", " "+p+" ")
}

// urunc builds a container boot's command line; these are the parts hull
// relies on. Every boot starts the initrd's /init, which takes the root the
// line names: /dev/vda for a block boot, the virtiofs tag rootfs otherwise,
// and none for overlay-block, whose initrd markers name it. Vz reboots on a
// reset, so its guests power off at the end and only stop on a panic. hvi
// ends the run on a reset, so panic=-1 stops a panicked guest there too.
func TestContainerBootCmdline(t *testing.T) {
	cmd := []string{"/bin/sh", "-c", "echo hi"}
	// hull's own consoleDev picked these before urunc built the line. A
	// change here silences the guest console.
	consoles := map[hypervisors.VmmType][]string{
		hypervisors.HviVmm: {"console=ttyAMA0"},
		hypervisors.VzVmm:  {"console=hvc0", "8250.nr_uarts=0"},
	}
	for _, vmm := range []hypervisors.VmmType{hypervisors.HviVmm, hypervisors.VzVmm} {
		block, err := containerBootCmdline(vmm, containerRootBlock, unikernels.LinuxNet{DHCP: true}, "", cmd)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"rdinit=/init", "root=/dev/vda", "rootfstype=ext4", "ip=dhcp"} {
			if !hasParam(block, want) {
				t.Errorf("%s block cmdline %q lacks %q", vmm, block, want)
			}
		}
		shared, err := containerBootCmdline(vmm, containerRootVirtiofs, unikernels.LinuxNet{}, "", cmd)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"rdinit=/init", "root=rootfs", "rootfstype=virtiofs"} {
			if !hasParam(shared, want) {
				t.Errorf("%s virtiofs cmdline %q lacks %q", vmm, shared, want)
			}
		}
		if strings.Contains(shared, "vz-init") {
			t.Errorf("%s virtiofs cmdline %q starts vz-init, which urunit no longer has", vmm, shared)
		}
		overlay, err := containerBootCmdline(vmm, containerRootOverlayBlock, unikernels.LinuxNet{}, "", cmd)
		if err != nil {
			t.Fatal(err)
		}
		if !hasParam(overlay, "rdinit=/init") || strings.Contains(overlay, "root=") {
			t.Errorf("%s overlay-block cmdline %q: want rdinit=/init and no root=", vmm, overlay)
		}
		// A static address on the gateway's default subnet, 10.87.0.0/24, as a
		// `hull run` with a network passes it.
		static, err := containerBootCmdline(vmm, containerRootVirtiofs, unikernels.LinuxNet{
			Address: "10.87.0.2", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1",
		}, "", cmd)
		if err != nil {
			t.Fatal(err)
		}
		const ip = "ip=10.87.0.2::10.87.0.1:255.255.255.0:urunc:eth0:off:10.87.0.1"
		if !hasParam(static, ip) || hasParam(static, "URUNIT_DEFROUTE=1") {
			t.Errorf("%s static cmdline %q: want %q and no URUNIT_DEFROUTE=1", vmm, static, ip)
		}
		// The boots whose line hull builds spell the network as urunc does.
		staticNet := unikernels.LinuxNet{Address: "10.87.0.2", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}
		if got := kernelIPArg(staticNet, ""); got != " "+ip {
			t.Errorf("kernelIPArg(static) = %q, want %q", got, " "+ip)
		}
		for _, c := range []string{block, shared, overlay, static} {
			if strings.Contains(c, " -- ") || strings.Contains(c, "echo hi") {
				t.Errorf("%s cmdline %q carries the command, which travels in /urunc-cmd", vmm, c)
			}
			for _, want := range consoles[vmm] {
				if !hasParam(c, want) {
					t.Errorf("%s cmdline %q lacks %q", vmm, c, want)
				}
			}
			vz := vmm == hypervisors.VzVmm
			if vz != hasParam(c, "URUNIT_POWEROFF=1") || vz == hasParam(c, "panic=-1") {
				t.Errorf("%s cmdline %q: want URUNIT_POWEROFF=1 and no panic=-1 on vz only", vmm, c)
			}
		}
	}
}

// --hostname reaches the guest on hvi and vz through the static ip= of the
// line urunc builds. Without it the guest stays urunc.
func TestContainerBootCmdlineHostname(t *testing.T) {
	static := unikernels.LinuxNet{Address: "10.87.0.2", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}
	cmd := []string{"/bin/sh"}
	for _, vmm := range []hypervisors.VmmType{hypervisors.HviVmm, hypervisors.VzVmm} {
		for _, tc := range []struct {
			hostname, want string
		}{
			{"claude-tassos-1a2b3c4d", "claude-tassos-1a2b3c4d"},
			{"", "urunc"},
			{"a.b", "urunc"},
			{"a:b", "urunc"},
			// urunc's own check takes these; hull's does not.
			{"-box", "urunc"},
			{strings.Repeat("a", 64), "urunc"},
		} {
			line, err := containerBootCmdline(vmm, containerRootVirtiofs, static, tc.hostname, cmd)
			if err != nil {
				t.Fatal(err)
			}
			ip := "ip=10.87.0.2::10.87.0.1:255.255.255.0:" + tc.want + ":eth0:off:10.87.0.1"
			if !hasParam(line, ip) {
				t.Errorf("%s cmdline for hostname %q is %q, want %q", vmm, tc.hostname, line, ip)
			}
			if got := kernelIPArg(static, tc.hostname); got != " "+ip {
				t.Errorf("kernelIPArg(static, %q) = %q, want %q", tc.hostname, got, " "+ip)
			}
		}
	}
}

func TestKernelIPArg(t *testing.T) {
	for _, tc := range []struct {
		net  unikernels.LinuxNet
		want string
	}{
		{unikernels.LinuxNet{}, ""},
		{unikernels.LinuxNet{DHCP: true}, " ip=dhcp"},
	} {
		if got := kernelIPArg(tc.net, "box"); got != tc.want {
			t.Errorf("kernelIPArg(%+v) = %q, want %q", tc.net, got, tc.want)
		}
	}
	static := unikernels.LinuxNet{Address: "10.87.0.2", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}
	for _, tc := range []struct {
		hostname, want string
	}{
		{"claude-tassos-1a2b3c4d", "claude-tassos-1a2b3c4d"},
		// An unset --hostname leaves the bundle's, which is unikernel.
		{"unikernel", "unikernel"},
		{"", "urunc"},
		{"a.b", "urunc"},
		{"a:b", "urunc"},
	} {
		want := " ip=10.87.0.2::10.87.0.1:255.255.255.0:" + tc.want + ":eth0:off:10.87.0.1"
		if got := kernelIPArg(static, tc.hostname); got != want {
			t.Errorf("kernelIPArg(static, %q) = %q, want %q", tc.hostname, got, want)
		}
	}
}
