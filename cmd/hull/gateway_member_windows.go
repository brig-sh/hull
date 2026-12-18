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

//go:build windows

package main

import (
	"context"
	"net"

	"github.com/brig-sh/hull/internal/netgw"
)

// handleGatewayMember closes a connection to the control socket. A member
// of the vz kind hands the gateway one end of a datagram socketpair as a
// descriptor in the connection, and AF_UNIX on Windows cannot carry one.
// Members of this build join the stream socket (`<sock>.qemu`) that hvi
// dials, which needs no descriptor.
func handleGatewayMember(_ context.Context, _ *netgw.Network, conn *net.UnixConn) {
	_ = conn.Close()
	log.Warn("gateway: a connection to the control socket was closed: " +
		"joining it needs descriptor passing, which AF_UNIX on Windows does not offer; " +
		"members join through the stream socket, <sock>.qemu")
}
