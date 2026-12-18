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

package main

import (
	"slices"

	"github.com/brig-sh/hull/internal/netgw"
	"github.com/urfave/cli/v3"
)

// gatewayCapabilities is what this build's network-gateway can do, as
// `hull version --json` reports it under capabilities.gateway.
//
// Without it a caller reads --help for a flag name, or starts the gateway with
// a bad --divert and tells the errors apart, and rewording an error breaks
// it. Each value here is read from the gateway command and the code its flags
// feed, never written down on its own, so the report cannot say a build does
// what it does not.
//
// Keys are only ever added. A caller reads a missing key as false.
type gatewayCapabilities struct {
	// API is --api, the HTTP socket for the probe, the leases, /forwards and
	// /diverts. A gateway of this build also serves /members there, which
	// has no key of its own: a caller asks it of a gateway already running,
	// which an older hull may have started, so a key for this binary could
	// say yes to a gateway that answers 404. A caller reads that 404 as no
	// /members.
	API bool `json:"api"`
	// EgressDefault is --egress-default and the egress policy it turns on.
	EgressDefault bool `json:"egressDefault"`
	// Divert is --divert.
	Divert bool `json:"divert"`
	// DivertLinkLocal is a --divert of a 169.254.0.0/16 literal. An older
	// gateway reset link-local before it matched a divert, and its parser
	// refused such a divert for that reason. The value here is read from
	// the parser: it is true when the parser takes the literal. The
	// forwarder's ordering is not asked; it changed in the same commit as
	// the parser and has its own test in internal/netgw.
	DivertLinkLocal bool `json:"divertLinkLocal"`
	// ProxyMembers is a gateway that takes a process instance on macOS or
	// Windows as a proxy member, over its control socket.
	ProxyMembers bool `json:"proxyMembers"`
}

// linkLocalDivert is the --divert the report asks the gateway's own parser
// about. 169.254.169.254 is the metadata service, the address the link-local
// reset exists for, so a parser that takes it takes the range.
const linkLocalDivert = "169.254.169.254:80=" + probeSocketPath

// gatewayCapabilitiesOf reads the capabilities of gw, a network-gateway
// command. It parses one --divert value and starts nothing.
func gatewayCapabilitiesOf(gw *cli.Command) gatewayCapabilities {
	has := func(name string) bool {
		for _, f := range gw.Flags {
			if slices.Contains(f.Names(), name) {
				return true
			}
		}
		return false
	}
	c := gatewayCapabilities{
		API:           has("api"),
		EgressDefault: has("egress-default"),
		Divert:        has("divert"),
		ProxyMembers:  has("socket"),
	}
	if c.Divert {
		_, err := netgw.ParseDiverts([]string{linkLocalDivert})
		c.DivertLinkLocal = err == nil
	}
	return c
}
