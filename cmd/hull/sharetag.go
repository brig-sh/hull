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

//go:build darwin || windows

package main

import (
	"fmt"
	"strings"
)

// hostShare is one host directory exported to the guest: where it comes from,
// where the init wrapper mounts it, the virtiofs or 9p tag that carries it and
// whether the guest may write to it.
type hostShare struct {
	host, guest, tag string
	readOnly         bool
}

func shareTag(i int) string { return fmt.Sprintf("share%d", i) }

// checkScriptGuestPath refuses a guest path the guest's init script cannot
// carry: the script that mounts the shares names the path unquoted, so a
// space or a tab would split it and a quote would open a string.
func checkScriptGuestPath(guestPath string) error {
	if strings.ContainsAny(guestPath, " \t'\"") {
		return fmt.Errorf("guest path %q must not contain spaces or quotes", guestPath)
	}
	return nil
}

// containerBootResolver returns the resolver that the generic boot initrd can
// install before switch_root. A static kernel ip= configuration does not fill
// /proc/net/pnp, so a gateway guest is handed the gateway's resolver here.
//
// There is no hvi case. hvi's built-in stack answers DNS at 10.0.2.3, but its
// resolver cannot reach anything from inside the VMM's sandbox, and
// checkHviNetworking refuses every hvi run that would have used it.
func containerBootResolver(gatewayCIDR string) (string, error) {
	if gatewayCIDR == "" {
		return "", nil
	}
	_, gateway, _, err := gatewayNetConfig(gatewayCIDR)
	return gateway, err
}
