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

//go:build linux

package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// kvmDevice is the device hvi opens to boot a guest. A variable, so tests
// can stand in for a host whose device they cannot control.
var kvmDevice = "/dev/kvm"

// admitMonitor lets the monitor of an instance whose image runs as uid
// connect to the gateway at socket. urunc starts hvi as that user, and a
// connection takes write permission on the socket, which belongs to whoever
// started the gateway. hvi exits when it is refused, so the guest would not
// boot.
//
// The socket gets one ACL entry, for the one host user hvi runs as, and no
// wider mode: whoever can connect is on the gateway's network, behind its
// egress policy and its diverts. The entry stays until the gateway removes
// its socket. A user who reaches the socket's directory gets no more from it
// than the guest has.
//
// stateDir is the state directory of the rootlesskit the daemon runs under,
// or "" under a rootful daemon. What keeps hvi out still is a warning and
// not an error, since the check is hull's reading of the host, and urunc and
// hvi decide.
func admitMonitor(w io.Writer, uid uint32, socket, stateDir string) {
	// Root, which rootlesskit maps to the user hull runs as.
	if uid == 0 {
		return
	}
	hostUID, err := monitorUID(uid, stateDir)
	if err == nil {
		err = allowWrite(socket, hostUID)
	}
	if err != nil {
		_, _ = fmt.Fprintf(w, "warning: the image runs as uid %d, and hvi joins the network gateway as that user. "+
			"hull could not let it write to %s, so the guest is unlikely to boot: %v\n", uid, socket, err)
		return
	}
	// A rootful daemon's urunc makes the monitor a /dev/kvm of its own. In
	// rootlesskit's user namespace it can only bind the host's.
	if stateDir == "" {
		return
	}
	ok, err := mayWrite(kvmDevice, hostUID)
	if err == nil && !ok {
		_, _ = fmt.Fprintf(w, "warning: the image runs as uid %d, host uid %d under this rootless daemon, and hvi opens %s "+
			"as that user. It may not, so the guest is unlikely to boot. Run an image whose user is root, "+
			"or let that host user open the device. With the brig bundle, brig-ctl rootless --open-devices "+
			"lets every user of the host\n", uid, hostUID, kvmDevice)
	}
}

// monitorUID returns the host uid of the user uid of an instance: the same
// under a rootful daemon, and under a rootless one what the user namespace
// of rootlesskit's child maps it to.
func monitorUID(uid uint32, stateDir string) (uint32, error) {
	if stateDir == "" {
		return uid, nil
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "child_pid"))
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("%s holds no process ID: %q", filepath.Join(stateDir, "child_pid"), data)
	}
	f, err := os.Open(filepath.Join("/proc", strconv.Itoa(pid), "uid_map"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return mappedUID(f, uid, uint32(os.Geteuid()))
}

// mappedUID returns what uidMap, a /proc/<pid>/uid_map, maps uid to.
// rootlesskit maps root to the user who runs it, self. A map that does not
// is another process's, which took the ID of a rootlesskit that is gone, and
// its answer could name any user of the host.
func mappedUID(uidMap io.Reader, uid, self uint32) (uint32, error) {
	var host uint32
	found, ours := false, false
	scanner := bufio.NewScanner(uidMap)
	for scanner.Scan() {
		var inside, outside, count uint64
		_, err := fmt.Sscan(scanner.Text(), &inside, &outside, &count)
		if err != nil {
			return 0, fmt.Errorf("read a uid map: %w", err)
		}
		if inside == 0 && count > 0 && outside == uint64(self) {
			ours = true
		}
		if uint64(uid) >= inside && uint64(uid)-inside < count {
			host, found = uint32(outside+uint64(uid)-inside), true
		}
	}
	err := scanner.Err()
	if err != nil {
		return 0, err
	}
	if !ours {
		return 0, errors.New("rootlesskit is not running: the process its state directory names does not map root to this user")
	}
	if !found {
		return 0, fmt.Errorf("the rootless daemon maps no host user to uid %d; /etc/subuid sets how many it has", uid)
	}
	return host, nil
}

// aclXattr holds a file's POSIX access ACL: the version, then an entry of
// tag, permissions and ID for each line getfacl prints, sorted by tag and
// then by ID. x/sys has no names for them; they are linux/posix_acl_xattr.h's.
const (
	aclXattr   = "system.posix_acl_access"
	aclVersion = 2

	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20

	aclNoID  = ^uint32(0)
	aclWrite = 0o2
)

type aclEntry struct {
	Tag, Perm uint16
	ID        uint32
}

// readACL returns path's access ACL, or the three entries its mode stands
// for when it has none. It does not follow a symlink.
func readACL(path string) ([]aclEntry, error) {
	buf := make([]byte, 64<<10) // the largest value an xattr can have
	n, err := unix.Lgetxattr(path, aclXattr, buf)
	if err == nil {
		return parseACL(buf[:n])
	}
	if !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
		return nil, &os.PathError{Op: "read the ACL of", Path: path, Err: err}
	}
	var st syscall.Stat_t
	err = syscall.Lstat(path, &st)
	if err != nil {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return []aclEntry{
		{aclUserObj, uint16(st.Mode >> 6 & 0o7), aclNoID},
		{aclGroupObj, uint16(st.Mode >> 3 & 0o7), aclNoID},
		{aclOther, uint16(st.Mode & 0o7), aclNoID},
	}, nil
}

func parseACL(b []byte) ([]aclEntry, error) {
	if len(b) < 4 || len(b)%8 != 4 || binary.LittleEndian.Uint32(b) != aclVersion {
		return nil, errors.New("an ACL of a form hull does not know")
	}
	var acl []aclEntry
	for b = b[4:]; len(b) > 0; b = b[8:] {
		acl = append(acl, aclEntry{
			Tag:  binary.LittleEndian.Uint16(b),
			Perm: binary.LittleEndian.Uint16(b[2:]),
			ID:   binary.LittleEndian.Uint32(b[4:]),
		})
	}
	return acl, nil
}

func formatACL(acl []aclEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclVersion)
	for _, e := range acl {
		b = binary.LittleEndian.AppendUint16(b, e.Tag)
		b = binary.LittleEndian.AppendUint16(b, e.Perm)
		b = binary.LittleEndian.AppendUint32(b, e.ID)
	}
	return b
}

// withWriter returns acl with an entry that lets uid write, and everyone
// else as they were. The mask bounds every entry but the owner's and the
// others', so a mask widened for uid would hand the rest what it kept from
// them: each gets what it had under the old mask first.
func withWriter(acl []aclEntry, uid uint32) []aclEntry {
	mask := uint16(0o7)
	for _, e := range acl {
		if e.Tag == aclMask {
			mask = e.Perm
		}
	}
	out := []aclEntry{{aclUser, aclWrite, uid}}
	union := uint16(aclWrite)
	for _, e := range acl {
		switch e.Tag {
		case aclMask:
			continue
		case aclUser, aclGroupObj, aclGroup:
			e.Perm &= mask
			union |= e.Perm
		}
		if e.Tag == aclUser && e.ID == uid {
			out[0].Perm |= e.Perm
			continue
		}
		out = append(out, e)
	}
	out = append(out, aclEntry{aclMask, union, aclNoID})
	slices.SortFunc(out, func(a, b aclEntry) int {
		if a.Tag != b.Tag {
			return int(a.Tag) - int(b.Tag)
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out
}

// writable reports whether acl, of a file owner owns, lets uid write. It
// leaves groups out: a monitor's groups are the image's to name.
func writable(acl []aclEntry, owner, uid uint32) bool {
	mask, named, others := uint16(0o7), -1, false
	for i, e := range acl {
		switch {
		case e.Tag == aclUserObj && owner == uid:
			return e.Perm&aclWrite != 0
		case e.Tag == aclUser && e.ID == uid:
			named = i
		case e.Tag == aclMask:
			mask = e.Perm
		case e.Tag == aclOther:
			others = e.Perm&aclWrite != 0
		}
	}
	if named >= 0 {
		return acl[named].Perm&mask&aclWrite != 0
	}
	return others
}

// mayWrite reports whether the host user uid may write to path.
func mayWrite(path string, uid uint32) (bool, error) {
	var st syscall.Stat_t
	err := syscall.Lstat(path, &st)
	if err != nil {
		return false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	acl, err := readACL(path)
	if err != nil {
		return false, err
	}
	return uid == 0 || writable(acl, st.Uid, uid), nil
}

// allowWrite lets the host user uid write to the socket at path, if it may
// not already.
//
// Runs of one shared gateway can do this at once, each for its own user, and
// an ACL is read and written back whole, so one could drop the other's
// entry. They take turns by a lock on the socket's directory: a socket
// cannot be opened to be locked.
//
// checkGatewaySock looked at path before the pull, which can take minutes,
// so what is there now is checked again: hull run as root must not open
// another kind of file to a user of the image's choosing.
func allowWrite(path string, uid uint32) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	err = unix.Flock(int(dir.Fd()), unix.LOCK_EX)
	if err != nil {
		return fmt.Errorf("lock %s: %w", dir.Name(), err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Type() != os.ModeSocket {
		return fmt.Errorf("%s is not a socket", path)
	}
	ok, err := mayWrite(path, uid)
	if err != nil || ok {
		return err
	}
	acl, err := readACL(path)
	if err != nil {
		return err
	}
	err = unix.Lsetxattr(path, aclXattr, formatACL(withWriter(acl, uid)), 0)
	if err != nil {
		return &os.PathError{Op: "set the ACL of", Path: path, Err: err}
	}
	return nil
}
