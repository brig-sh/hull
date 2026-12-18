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

package hvicmd

import (
	"fmt"
	"net"
	"strings"
)

// Net is how the guest kernel configures eth0.
type Net struct {
	// DHCP asks the kernel for a lease. When set it wins over Address.
	DHCP bool
	// Address, Gateway and Mask are a static configuration, dotted quads.
	Address, Gateway, Mask string
	// DNS is the nameserver the kernel's ip= names.
	DNS string
	// Hostname is the host name field of a static ip=. The caller checks
	// it; "" names urunc's default, urunc.
	Hostname string
}

// ContainerBootInit is the init the boot initrd starts for a container
// boot, which finds its root from the markers in the initrd.
const ContainerBootInit = "/init"

// defaultHostname is the host name urunc puts in a static ip= when it is
// given none.
const defaultHostname = "urunc"

// ContainerBootCmdline is the kernel command line of a container boot whose
// root is described by the initrd's /urunc-rootfs-* files, so it names no
// root=. It is what urunc's Linux.CommandString builds for hull's container
// boot, without the monitor switch: the console is the caller's, and extra
// parameters, such as tsc_early_khz=N, go before the init.
func ContainerBootCmdline(console string, n Net, extra ...string) string {
	parts := []string{"panic=-1", "console=" + console}
	if ip := n.ipParam(); ip != "" {
		parts = append(parts, ip)
	}
	if n.needsDefaultRoute() {
		parts = append(parts, "URUNIT_DEFROUTE=1")
	}
	for _, e := range extra {
		if e != "" {
			parts = append(parts, e)
		}
	}
	parts = append(parts, "rdinit="+ContainerBootInit)
	return strings.Join(parts, " ")
}

func (n Net) ipParam() string {
	switch {
	case n.DHCP:
		return "ip=dhcp"
	case n.Address != "":
		hostname := n.Hostname
		if hostname == "" {
			hostname = defaultHostname
		}
		ip := fmt.Sprintf("ip=%s::%s:%s:%s:eth0:off", n.Address, n.Gateway, n.Mask, hostname)
		if n.DNS != "" {
			ip += ":" + n.DNS
		}
		return ip
	}
	return ""
}

// needsDefaultRoute reports whether the guest's static address is outside
// the gateway's subnet, so the guest needs a default route the kernel's
// ip= does not install. DHCP and an absent network never do.
func (n Net) needsDefaultRoute() bool {
	if n.DHCP || n.Address == "" {
		return false
	}
	ip := net.ParseIP(n.Address)
	gw := net.ParseIP(n.Gateway)
	mask := net.IPMask(net.ParseIP(n.Mask).To4())
	if ip == nil || gw == nil || mask == nil {
		return true
	}
	return !ip.Mask(mask).Equal(gw.Mask(mask))
}
