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
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// gatewayLeases reads the gateway's DHCP lease table: the address a guest was
// given, keyed by address. Returns nothing when the gateway serves no API
// socket, which is the common case for a gateway hull did not start.
func gatewayLeases(apiSock string) (map[string]string, error) {
	return gatewayLeasesContext(context.Background(), apiSock)
}

// joinGateway connects to a gateway's control socket, creates the datagram
// socketpair, sends one end to the gateway, and returns the local end plus
// the control connection (which must stay open for the member's lifetime).
// It joins only a socket verifyControlSocket passes: whoever serves it gets
// the guest's frames.
func joinGateway(sockPath string) (*os.File, *net.UnixConn, error) {
	if err := verifyGatewayJoin(sockPath); err != nil {
		return nil, nil, err
	}
	raddr, err := net.ResolveUnixAddr("unix", sockPath)
	if err != nil {
		return nil, nil, err
	}
	conn, err := net.DialUnix("unix", nil, raddr)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to reach network gateway at %s: %w", sockPath, err)
	}

	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("socketpair: %w", err)
	}
	// Generous buffers: each datagram is a full Ethernet frame. CLOEXEC so
	// nothing leaks into unrelated children — the VMM inherits its end
	// explicitly via ExtraFiles, which re-dups without the flag.
	for _, fd := range pair {
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4<<20)
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)
		syscall.CloseOnExec(fd)
	}

	rights := unix.UnixRights(pair[1])
	if _, _, err := conn.WriteMsgUnix([]byte{0}, rights, nil); err != nil {
		_ = conn.Close()
		_ = syscall.Close(pair[0])
		_ = syscall.Close(pair[1])
		return nil, nil, fmt.Errorf("failed to send fd to gateway: %w", err)
	}
	// The gateway dup'ed the fd on receive; close our copy of its end.
	_ = syscall.Close(pair[1])

	return os.NewFile(uintptr(pair[0]), "vm-net"), conn, nil
}

// verifyGatewayJoin is verifyControlSocket for a VM's join, which reports a
// socket that is not there as a gateway that is not up, before any dial.
func verifyGatewayJoin(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to reach network gateway at %s: %w", path, err)
	}
	return verifyControlSocket(path)
}
