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
	"io"
	"net"
	"time"

	"github.com/brig-sh/hull/internal/netgw"
)

// controlByteWindow is how long the gateway waits for the first byte of a
// connection to the control socket. A proxy member sends it right after it
// dials.
const controlByteWindow = 2 * time.Second

// handleGatewayMember serves a proxy member's join and closes any other
// connection to the control socket. A member of the vz kind hands the
// gateway one end of a datagram socketpair as a descriptor in the
// connection, and AF_UNIX on Windows cannot carry one. Members of this build
// join the stream socket (`<sock>.qemu`) that hvi dials, which needs no
// descriptor, or join as a proxy member, which sends proxyJoinByte first.
func handleGatewayMember(ctx context.Context, vn *netgw.Network, conn *net.UnixConn) {
	first := make([]byte, 1)
	_ = conn.SetReadDeadline(time.Now().Add(controlByteWindow))
	if _, err := io.ReadFull(conn, first); err == nil && first[0] == proxyJoinByte {
		serveProxyJoin(ctx, vn, conn)
		return
	}
	_ = conn.Close()
	log.Warn("gateway: a connection to the control socket was closed: " +
		"it was not a proxy join, and a VMM's join needs descriptor passing, which AF_UNIX on Windows does not offer; " +
		"VMM members join through the stream socket, <sock>.qemu")
}

// verifyControlSocket refuses a control socket that the user cannot tell is
// the user's own, before a proxy member joins it. See verifyGatewaySocket.
func verifyControlSocket(path string) error {
	return verifyGatewaySocket(path)
}
