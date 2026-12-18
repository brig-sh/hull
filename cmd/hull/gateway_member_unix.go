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

//go:build darwin || linux

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/brig-sh/hull/internal/netgw"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/unix"
)

// handleGatewayMember receives the member's descriptor via SCM_RIGHTS and
// serves it until the member disappears. A socket, the datagram socket
// vz-runner sends, is a vfkit-protocol endpoint (one Ethernet frame per
// datagram) that lives as long as the control connection. Anything else is a
// tap device, which hull's OCI hook sends for a process instance on Linux;
// serveTapMember says how long that one lives.
//
// A first byte of proxyJoinByte with no descriptor is a proxy member's join,
// which serveProxyJoin serves.
func handleGatewayMember(ctx context.Context, vn *netgw.Network, conn *net.UnixConn) {
	first, dataFD, err := recvJoin(conn)
	if err == nil && dataFD < 0 {
		if first == proxyJoinByte {
			serveProxyJoin(ctx, vn, conn)
			return
		}
		err = fmt.Errorf("the connection to the control socket sent %q with no descriptor, and that is not a proxy join", first)
	}
	defer func() { _ = conn.Close() }()
	if err != nil {
		log.WithError(err).Warn("gateway: failed to receive member fd")
		return
	}
	var st unix.Stat_t
	if err := unix.Fstat(dataFD, &st); err != nil {
		_ = unix.Close(dataFD)
		log.WithError(err).Warn("gateway: cannot stat member fd")
		return
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		_ = conn.Close()
		serveTapMember(ctx, vn, dataFD)
		return
	}
	f := os.NewFile(uintptr(dataFD), "vm-port")
	defer func() { _ = f.Close() }()
	fileConn, err := net.FileConn(f)
	if err != nil {
		log.WithError(err).Warn("gateway: fd is not a socket")
		return
	}
	defer func() { _ = fileConn.Close() }()
	log.Debug("gateway: member joined")

	memberCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The control connection closing (VMM exit) tears the member down.
	go func() {
		one := make([]byte, 1)
		for {
			if _, err := conn.Read(one); err != nil {
				break
			}
		}
		cancel()
	}()
	// Cancelling memberCtx does not interrupt the switch: it checks the
	// context only between frames, and waits for the next one in a read on
	// fileConn. A datagram socket has no end of stream, so that read need not
	// fail when vz-runner exits. Closing fileConn makes it fail, and
	// AcceptVfkit returns, which is when the gateway forgets the member's MAC.
	// A member kept past its VMM leaves the gateway sending a restarted
	// guest's frames to that MAC.
	stop := context.AfterFunc(memberCtx, func() { _ = fileConn.Close() })
	defer stop()

	if err := vn.AcceptVfkit(memberCtx, fileConn); err != nil && memberCtx.Err() == nil {
		log.WithError(err).Debug("gateway: member connection ended")
	}
	log.Debug("gateway: member left")
}

// serveTapMember serves a tap device's descriptor until a read on it fails or
// the gateway stops. Nothing watches the control connection: the hook that
// sent the tap exits as soon as it has, and the device's lifetime is the
// member's. The kernel fails a read on a tap whose device was deleted or whose
// network namespace died, and that is when the gateway forgets the member.
func serveTapMember(ctx context.Context, vn *netgw.Network, fd int) {
	// A non-blocking descriptor makes the File pollable, so closing it ends
	// a pending read when the gateway stops.
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		log.WithError(err).Warn("gateway: cannot make the tap member's fd non-blocking")
		return
	}
	f := os.NewFile(uintptr(fd), "tap")
	log.Debug("gateway: tap member joined")
	if err := vn.AcceptTap(ctx, f); err != nil && ctx.Err() == nil {
		log.WithError(err).Debug("gateway: tap member ended")
	}
	log.Debug("gateway: tap member left")
}

// recvJoin reads the first byte of a control connection and the file
// descriptor passed with it via SCM_RIGHTS. The descriptor is -1 when the
// byte came with no control message.
func recvJoin(conn *net.UnixConn) (byte, int, error) {
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return 0, -1, err
	}
	if flags&unix.MSG_CTRUNC != 0 {
		return 0, -1, fmt.Errorf("control message truncated")
	}
	if oobn == 0 {
		if n == 0 {
			return 0, -1, io.EOF
		}
		return buf[0], -1, nil
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		return 0, -1, fmt.Errorf("no control message: %v", err)
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) == 0 {
		return 0, -1, fmt.Errorf("no fd in control message: %v", err)
	}
	syscall.CloseOnExec(fds[0])
	return buf[0], fds[0], nil
}

// verifyControlSocket refuses a control socket that the user cannot tell is
// the user's own gateway, before a member joins it. A proxy member's join
// reply names the loopback port the instance's sandbox then allows, so
// whoever serves the socket picks a port on the host the instance may reach.
// A VM's join, through the control socket or the QEMU stream socket beside
// it, hands over the guest's frames, and every connection the guest makes
// with them.
//
// The socket must be a socket owned by the user or root, in a directory
// owned by the user or root that nobody else may enter (store.VerifyOwnerOnly,
// the check a Windows gateway socket's directory takes). Nobody else can then
// put another socket at the path between this check and the dial. Under
// sudo, the user sudo ran hull for (SUDO_UID) counts as the user too, so a
// root hull joins the gateway its caller started.
func verifyControlSocket(path string) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("refusing to join the gateway socket %s: %s", path, fmt.Sprintf(format, args...))
	}
	uid := uint32(os.Geteuid())
	trusted := func(owner uint32) bool {
		if owner == uid || owner == 0 {
			return true
		}
		caller, err := strconv.ParseUint(os.Getenv("SUDO_UID"), 10, 32)
		return uid == 0 && err == nil && uint32(caller) == owner
	}
	dir := filepath.Dir(path)
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return refuse("its directory: %v", err)
	}
	if !trusted(st.Uid) {
		return refuse("its directory %s belongs to uid %d, not to you or root", dir, st.Uid)
	}
	if err := store.VerifyOwnerOnly(dir); err != nil {
		return refuse("its directory is not owner-only: %v", err)
	}
	if err := unix.Lstat(path, &st); err != nil {
		return refuse("%v", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return refuse("it is not a socket")
	}
	if !trusted(st.Uid) {
		return refuse("it belongs to uid %d, not to you or root", st.Uid)
	}
	return nil
}
