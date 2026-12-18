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

package containerd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

// Caller is who ran hull, as the daemon that runs a process instance sees
// them: the uid and gid the instance runs as when its image names root or
// no user.
type Caller struct {
	UID, GID uint32
	// Name is the caller's user name, which /etc/subuid and /etc/subgid
	// list ranges under, or "". Without it a range is matched by uid.
	Name string
	// Rootless is a daemon in a user namespace of the caller's, where uid 0
	// is the caller on the host and not root.
	Rootless bool
}

// getenvFn, getgid and lookupUserFn are seams, so a test picks the caller
// CallerOfRun finds without running under sudo.
var (
	getenvFn     = os.Getenv
	getgid       = os.Getgid
	lookupUserFn = lookupUserName
)

// lookupUserName returns the name of the user with the decimal uid, through
// the name service switch (LookupUID), so a user SSSD or LDAP serves has one.
func lookupUserName(uid string) (string, error) {
	id, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		return "", err
	}
	e, ok, err := LookupUID(uint32(id))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", user.UnknownUserIdError(int(id))
	}
	return e.Name, nil
}

// userName returns the name of the user with uid, or "" when the system
// lists none.
func userName(uid uint32) string {
	name, err := lookupUserFn(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return ""
	}
	return name
}

// CallerOfRun returns who ran hull:
//
//   - hull as root under sudo: the user sudo ran it for, from SUDO_UID and
//     SUDO_GID, unless that is root too;
//   - hull as root otherwise: root;
//   - hull as another user, on a rootless daemon: uid 0 of the daemon's
//     user namespace, which is that user on the host;
//   - hull as another user, on a daemon that runs as root: that user's
//     uid and gid.
//
// A SUDO_GID that is not a number gives the uid's own value as the gid, as
// macOS hull gives a uid /etc/passwd does not list.
//
// The name of a user under sudo is SUDO_USER, or the name the system lists
// for SUDO_UID when sudo set none. The name of a user who ran hull directly
// is the one the system lists for their uid.
func CallerOfRun() Caller {
	if geteuid() != 0 {
		if RootlessKitStateDir() != "" {
			return Caller{Rootless: true}
		}
		uid := uint32(getuid())
		return Caller{UID: uid, GID: uint32(getgid()), Name: userName(uid)}
	}
	uid, ok := sudoID("SUDO_UID")
	if !ok || uid == 0 {
		return Caller{}
	}
	gid, ok := sudoID("SUDO_GID")
	if !ok {
		gid = uid
	}
	name := getenvFn("SUDO_USER")
	if name == "" {
		name = userName(uid)
	}
	return Caller{UID: uid, GID: gid, Name: name}
}

// sudoID reads one of the ids sudo sets in the environment.
func sudoID(name string) (uint32, bool) {
	v := getenvFn(name)
	if v == "" {
		return 0, false
	}
	id, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(id), true
}

// processUser returns the user a process instance runs as: the image's
// when its uid is not 0, else the caller's. A process instance has no user
// namespace of its own, so an image that names root or no user would
// otherwise run as root on the host, while the files it makes in a share
// belong to whoever ran hull.
func processUser(image specs.User, caller Caller) specs.User {
	if image.UID != 0 {
		return image
	}
	return specs.User{UID: caller.UID, GID: caller.GID}
}

// HostRunUser returns the uid and gid a process instance without a user
// namespace runs as on the host, for an image with config and caller as the
// invoking user. An image user hull cannot read counts as root, which run
// refuses on its own.
func HostRunUser(config ocispec.ImageConfig, caller Caller) (uid, gid uint32) {
	u, g, _ := ImageUser(config)
	user := processUser(specs.User{UID: u, GID: g}, caller)
	return user.UID, user.GID
}

// ErrShareAsRoot is the error processMounts wraps when a process instance
// that would run as root on the host is given a shared directory.
var ErrShareAsRoot = errors.New("a process instance that runs as root takes no shared directory")

// ErrShareSubmounts is the error processMounts wraps when a read-only share
// holds mounts that this kernel cannot make read-only with it.
var ErrShareSubmounts = errors.New("a read-only share that holds other mounts needs a kernel that makes a bind read-only recursively")

// recursiveReadOnlyFn and submountsFn are seams, so a test takes either
// branch of processMounts on any kernel and host.
var (
	recursiveReadOnlyFn = hostRecursiveReadOnly
	submountsFn         = hostSubmounts
)

// processMounts returns the shares of the process instance name as runc
// binds them.
//
// A process instance has no user namespace, so its uid 0 is root on the
// host; hostRoot says the process would run so, and its shares are then
// refused, since it could write the host's files through them as root.
//
// A share is an rbind, which carries the mounts below its source along. A
// plain ro remounts only the top of the bind read-only, which leaves the
// mounts below it writable, so a read-only share also gets rro: runc makes
// the whole tree read-only with mount_setattr(2) and AT_RECURSIVE, which
// Linux has from 5.12. On a kernel without it, a read-only share whose
// source holds no mount is read-only as it is and keeps plain ro, and one
// that holds mounts is refused.
func processMounts(name string, mounts []specs.Mount, hostRoot bool) ([]specs.Mount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	if hostRoot {
		return nil, fmt.Errorf("instance %s: %w: it has no user namespace, so its root is root on the host and "+
			"could write the host's files through the share. It would run as root because hull runs as root "+
			"outside sudo and the image names no other user; run hull through sudo from the account that "+
			"should own the files, or as that account, or use an image whose USER is not root", name, ErrShareAsRoot)
	}
	recursive := recursiveReadOnlyFn()
	out := make([]specs.Mount, 0, len(mounts))
	for _, m := range mounts {
		m.Options = slices.Clone(m.Options)
		if slices.Contains(m.Options, "ro") && !slices.Contains(m.Options, "rro") {
			if recursive {
				m.Options = append(m.Options, "rro")
			} else {
				below, err := submountsFn(m.Source)
				if err != nil {
					return nil, fmt.Errorf("instance %s: share %s: %w", name, m.Source, err)
				}
				if len(below) > 0 {
					return nil, fmt.Errorf("instance %s: share %s:%s:ro: %w (mount_setattr, Linux 5.12): "+
						"%s would stay writable", name, m.Source, m.Destination, ErrShareSubmounts,
						strings.Join(below, ", "))
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// hostRecursiveReadOnly reports whether the kernel has mount_setattr(2),
// which runc's rro needs. Asked for no change on no descriptor, a kernel
// that has the call fails it with EBADF or EINVAL, and one that does not
// with ENOSYS.
func hostRecursiveReadOnly() bool {
	err := unix.MountSetattr(-1, "", 0, &unix.MountAttr{})
	return !errors.Is(err, unix.ENOSYS)
}

// hostSubmounts returns the mount points in this mount namespace that are
// below dir, which runc's rbind would carry into the share.
func hostSubmounts(dir string) ([]string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return submountsIn(f, real)
}

// submountsIn returns the mount points below dir in a mountinfo table.
func submountsIn(r io.Reader, dir string) ([]string, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var below []string
	s := bufio.NewScanner(r)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 5 {
			continue
		}
		point := unescapeMountinfo(fields[4])
		if strings.HasPrefix(point, prefix) {
			below = append(below, point)
		}
	}
	return below, s.Err()
}

// unescapeMountinfo undoes the octal escapes the kernel writes in a
// mountinfo path for a space, a tab, a newline and a backslash.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
