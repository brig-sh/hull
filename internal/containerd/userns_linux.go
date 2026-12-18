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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-spec/specs-go/features"
	"golang.org/x/sys/unix"
)

// UsernsMode is the --userns of a process instance.
type UsernsMode string

const (
	// UsernsAuto uses a user namespace when the host can map one, and
	// runs without one otherwise.
	UsernsAuto UsernsMode = "auto"
	// UsernsOn refuses a run the host cannot map.
	UsernsOn UsernsMode = "on"
	// UsernsOff runs without a user namespace.
	UsernsOff UsernsMode = "off"
)

// ParseUsernsMode reads a --userns value.
func ParseUsernsMode(s string) (UsernsMode, error) {
	switch m := UsernsMode(s); m {
	case UsernsAuto, UsernsOn, UsernsOff:
		return m, nil
	}
	return "", fmt.Errorf("invalid --userns %q, expected auto, on or off", s)
}

// UsernsSize is how many ids a process instance's user namespace maps:
// container ids 0 to 65535, from the start of the caller's subordinate
// range.
const UsernsSize = 65536

// IDRange is a subordinate id range from /etc/subuid or /etc/subgid.
type IDRange struct {
	Start, Count uint32
}

// Userns is whether a process instance runs in a user namespace, and the
// ids it maps.
type Userns struct {
	// On is a user namespace. The zero value is none.
	On bool
	// Reason is why there is none, in one line, when On is false.
	Reason string
	// HostUID and HostGID are the invoking user's ids on the host. The
	// shares are mapped so that their files stay that user's.
	HostUID, HostGID uint32
	// SubUID and SubGID are the invoking user's subordinate ranges, which
	// the container's ids map into.
	SubUID, SubGID IDRange
}

// UIDMappings returns the uid mapping of the user namespace: container
// uids 0 to UsernsSize-1 to the start of SubUID.
func (u Userns) UIDMappings() []specs.LinuxIDMapping {
	return []specs.LinuxIDMapping{{ContainerID: 0, HostID: u.SubUID.Start, Size: UsernsSize}}
}

// GIDMappings returns the gid mapping of the user namespace: container
// gids 0 to UsernsSize-1 to the start of SubGID.
func (u Userns) GIDMappings() []specs.LinuxIDMapping {
	return []specs.LinuxIDMapping{{ContainerID: 0, HostID: u.SubGID.Start, Size: UsernsSize}}
}

// MountMappings returns the id mappings of an id-mapped share for a process
// that runs as ctrUID and ctrGID in the container. A file the invoking user
// owns on the host reads as the process's own, and a file the process
// writes lands as the invoking user's.
//
// The runtime spec does not say which way a mount's mapping reads. runc
// writes it as the uid_map of the user namespace it id-maps the mount
// with, and the kernel reads an id on disk as an id inside that namespace.
// So ContainerID is the id on disk, the invoking user's, and HostID is the
// host id the process runs as. The live ownership test of a Linux process
// run settles the direction.
func (u Userns) MountMappings(ctrUID, ctrGID uint32) (uids, gids []specs.LinuxIDMapping) {
	uids = []specs.LinuxIDMapping{{ContainerID: u.HostUID, HostID: u.SubUID.Start + ctrUID, Size: 1}}
	gids = []specs.LinuxIDMapping{{ContainerID: u.HostGID, HostID: u.SubGID.Start + ctrGID, Size: 1}}
	return uids, gids
}

// LabelUserns is the label that records whether a process instance runs
// in a user namespace, on or off.
const LabelUserns = "sh.brig.hull/userns"

// LabelUsernsReason is the label that records why a process instance runs
// without a user namespace.
const LabelUsernsReason = "sh.brig.hull/userns-reason"

// ErrUsernsUnavailable is the error RequireUserns wraps when --userns on
// meets a host that cannot map a user namespace.
var ErrUsernsUnavailable = errors.New("no user namespace is available")

// Seams, so a test takes every branch of ProbeUserns and CheckUsernsDaemon
// on any host and daemon.
var (
	subUIDFile          = "/etc/subuid"
	subGIDFile          = "/etc/subgid"
	maxUserNamespacesFn = hostMaxUserNamespaces
	idmapFSFn           = hostFSType
	kernelReleaseFn     = hostKernelRelease
	runcVersionFn       = daemonRuncVersion
	serverVersionFn     = daemonVersion
	snapshotterCapsFn   = daemonSnapshotterCaps
)

// ProbeUserns returns the user namespace a process instance of caller would
// get, as far as the host alone says. binds are the host paths the instance
// binds in, whose file systems must take id-mapped mounts.
//
// The checks run in order, and the first that fails gives the Reason.
func ProbeUserns(caller Caller, binds []string) Userns {
	u := Userns{HostUID: caller.UID, HostGID: caller.GID}
	if caller.Rootless {
		u.Reason = "containerd runs rootless, in a user namespace whose root is the invoking user"
		return u
	}
	if caller.UID == 0 {
		u.Reason = "hull runs as root outside sudo, so there is no invoking user whose ids to map; " +
			"run it through sudo from the account that should own the files"
		return u
	}
	who := caller.Name
	if who == "" {
		who = "uid " + strconv.FormatUint(uint64(caller.UID), 10)
	}
	var ok bool
	u.SubUID, ok, u.Reason = subIDRange(subUIDFile, caller)
	if u.Reason != "" {
		return u
	}
	if !ok {
		u.Reason = fmt.Sprintf("no %d subuid range for %s in %s", UsernsSize, who, subUIDFile)
		return u
	}
	u.SubGID, ok, u.Reason = subIDRange(subGIDFile, caller)
	if u.Reason != "" {
		return u
	}
	if !ok {
		u.Reason = fmt.Sprintf("no %d subgid range for %s in %s", UsernsSize, who, subGIDFile)
		return u
	}
	n, err := maxUserNamespacesFn()
	if err != nil {
		u.Reason = fmt.Sprintf("read max_user_namespaces: %v", err)
		return u
	}
	if n == 0 {
		u.Reason = "max_user_namespaces is 0"
		return u
	}
	if !recursiveReadOnlyFn() {
		u.Reason = "the kernel has no mount_setattr, and idmapped mounts need Linux 5.12"
		return u
	}
	release := kernelReleaseFn()
	for _, b := range binds {
		fsName, err := idmapFSFn(b)
		if err != nil {
			u.Reason = fmt.Sprintf("read the file system of %s: %v", b, err)
			return u
		}
		if !idmapFSSupported(fsName, release) {
			u.Reason = fmt.Sprintf("%s is on %s, which takes no idmapped mount on Linux %s", b, fsName, release)
			return u
		}
	}
	u.On = true
	return u
}

// subIDRange returns the caller's range in the subordinate id file path,
// and whether there is one. A missing file has no range. Any other failure
// to read it is the returned reason.
func subIDRange(path string, caller Caller) (r IDRange, ok bool, reason string) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return IDRange{}, false, ""
	}
	if err != nil {
		return IDRange{}, false, fmt.Sprintf("read %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	r, ok, err = parseSubIDs(f, caller.Name, caller.UID)
	if err != nil {
		return IDRange{}, false, fmt.Sprintf("read %s: %v", path, err)
	}
	return r, ok, ""
}

// parseSubIDs returns the first range of at least UsernsSize ids that a
// subordinate id file lists for the user name or the decimal uid, and
// whether there is one. It skips blank lines, comments and lines it cannot
// read, as shadow-utils does.
func parseSubIDs(r io.Reader, name string, uid uint32) (IDRange, bool, error) {
	id := strconv.FormatUint(uint64(uid), 10)
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 3 {
			continue
		}
		owner := fields[0]
		if owner != id && (name == "" || owner != name) {
			continue
		}
		start, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			continue
		}
		count, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil || count < UsernsSize || start+UsernsSize-1 > math.MaxUint32 {
			continue
		}
		return IDRange{Start: uint32(start), Count: uint32(count)}, true, nil
	}
	return IDRange{}, false, s.Err()
}

// idmapFSSince lists the file systems that take an idmapped mount, and the
// Linux release that added it.
var idmapFSSince = map[string][2]int{
	"ext4":  {5, 12},
	"xfs":   {5, 12},
	"btrfs": {5, 15},
	"f2fs":  {5, 12},
	"vfat":  {5, 12},
	"tmpfs": {6, 3},
}

// idmapFSSupported returns whether the file system fsName takes an idmapped
// mount on the kernel release.
func idmapFSSupported(fsName, release string) bool {
	since, ok := idmapFSSince[fsName]
	if !ok {
		return false
	}
	v, ok := parseVersion(release)
	return ok && !versionLess(v, [3]int{since[0], since[1], 0})
}

// fsMagic names the file systems by their statfs magic. The kernel's ext4
// driver mounts ext2 and ext3 too, under the same magic. ZFS is 0x2fc12fc1,
// which x/sys/unix does not define.
var fsMagic = map[uint32]string{
	unix.EXT4_SUPER_MAGIC:      "ext4",
	unix.XFS_SUPER_MAGIC:       "xfs",
	unix.BTRFS_SUPER_MAGIC:     "btrfs",
	unix.F2FS_SUPER_MAGIC:      "f2fs",
	unix.MSDOS_SUPER_MAGIC:     "vfat",
	unix.TMPFS_MAGIC:           "tmpfs",
	unix.OVERLAYFS_SUPER_MAGIC: "overlay",
	unix.NFS_SUPER_MAGIC:       "nfs",
	unix.FUSE_SUPER_MAGIC:      "fuse",
	0x2fc12fc1:                 "zfs",
	unix.V9FS_MAGIC:            "9p",
	unix.SMB2_SUPER_MAGIC:      "cifs",
	unix.CIFS_SUPER_MAGIC:      "cifs",
}

// hostFSType returns the name of the file system path is on, or its magic
// in hex when fsMagic does not name it.
func hostFSType(path string) (string, error) {
	var st unix.Statfs_t
	err := unix.Statfs(path, &st)
	if err != nil {
		return "", err
	}
	// The magic is 32 bits, and Statfs_t.Type is signed on every arch, of
	// 32 bits on some. uint32 reads it the same on all of them.
	magic := uint32(st.Type) //nolint:gosec // The kernel's magic numbers are 32 bits.
	if name, ok := fsMagic[magic]; ok {
		return name, nil
	}
	return fmt.Sprintf("0x%x", magic), nil
}

// hostMaxUserNamespaces returns the kernel's limit on user namespaces.
func hostMaxUserNamespaces() (int, error) {
	b, err := os.ReadFile("/proc/sys/user/max_user_namespaces")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// hostKernelRelease returns the running kernel's release, such as
// 6.8.0-45-generic.
func hostKernelRelease() string {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

// parseVersion reads the first three numbers of a version such as v2.1.4,
// 1.2.5-rc.1 or 6.8.0-45-generic. A missing minor or patch reads as 0.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	for i := range v {
		end := 0
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
		}
		if end == 0 {
			return v, i > 0
		}
		n, err := strconv.Atoi(s[:end])
		if err != nil {
			return v, false
		}
		v[i] = n
		s = s[end:]
		if !strings.HasPrefix(s, ".") {
			return v, true
		}
		s = s[1:]
	}
	return v, true
}

// versionLess returns whether a is older than b.
func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// runcVersionAnnotation is the annotation of runc features(8) that holds
// runc's version.
const runcVersionAnnotation = "org.opencontainers.runc.version"

// daemonRuncVersion returns the version of the runc that the daemon behind
// c runs a process instance with: containerd asks the shim of
// RuncRuntimeName, with no options, as a process instance is created, and
// the shim runs `runc features` from its own PATH, which is the daemon's.
// The runc on hull's PATH may be another one.
func daemonRuncVersion(ctx context.Context, c *client.Client) (string, error) {
	resp, err := c.IntrospectionService().PluginInfo(ctx, string(plugins.RuntimePluginV2), "task",
		&apitypes.RuntimeRequest{RuntimePath: RuncRuntimeName})
	if err != nil {
		return "", fmt.Errorf("ask containerd about %s: %w", RuncRuntimeName, err)
	}
	var info apitypes.RuntimeInfo
	if err := typeurl.UnmarshalTo(resp.GetExtra(), &info); err != nil {
		return "", fmt.Errorf("read the runtime info of %s: %w", RuncRuntimeName, err)
	}
	var raw []byte
	if info.GetFeatures() != nil {
		raw = info.GetFeatures().GetValue()
	}
	return runcVersionOf(raw)
}

// runcVersionOf reads runc's version out of the features a runtime's shim
// reports, which are runc's own, as JSON; nil is none.
func runcVersionOf(raw []byte) (string, error) {
	if raw == nil {
		return "", fmt.Errorf("%s reports no features, so its runc is older than 1.1", RuncRuntimeName)
	}
	var f features.Features
	if err := json.Unmarshal(raw, &f); err != nil {
		return "", fmt.Errorf("read the features of %s: %w", RuncRuntimeName, err)
	}
	v := f.Annotations[runcVersionAnnotation]
	if v == "" {
		return "", fmt.Errorf("%s reports no %s, so its runtime is not runc", RuncRuntimeName, runcVersionAnnotation)
	}
	return v, nil
}

// daemonVersion returns the version of the containerd behind c.
func daemonVersion(ctx context.Context, c *client.Client) (string, error) {
	v, err := c.Version(ctx)
	if err != nil {
		return "", err
	}
	return v.Version, nil
}

// daemonSnapshotterCaps returns the capabilities containerd reports for
// snapshotter, "" for the namespace's default.
func daemonSnapshotterCaps(ctx context.Context, c *client.Client, snapshotter string) ([]string, error) {
	name, err := ResolveSnapshotter(ctx, c, snapshotter)
	if err != nil {
		return nil, err
	}
	return c.GetSnapshotterCapabilities(ctx, name)
}

// The snapshotter capabilities containerd's client reads when it remaps a
// root file system. A snapshotter with remap-ids mounts it id-mapped. One
// with neither has the client copy and chown it, which needs root. One with
// only-remap-ids has the client refuse.
const (
	capRemapIDs     = "remap-ids"
	capOnlyRemapIDs = "only-remap-ids"
)

// CheckUsernsDaemon returns u, or u turned off with a Reason when the
// daemon behind c cannot run it with snapshotter, "" for the namespace's
// default.
//
// It needs containerd 2, runc 1.2 and a snapshotter that remaps ids. hull
// as root can do with a snapshotter that does not, since the client then
// copies and chowns the root file system.
func CheckUsernsDaemon(ctx context.Context, c *client.Client, snapshotter string, u Userns) Userns {
	if !u.On {
		return u
	}
	off := func(format string, args ...any) Userns {
		u.On = false
		u.Reason = fmt.Sprintf(format, args...)
		return u
	}
	sv, err := serverVersionFn(ctx, c)
	if err != nil {
		return off("read the containerd version: %v", err)
	}
	if v, ok := parseVersion(sv); !ok || v[0] < 2 {
		return off("containerd %s is older than 2.0, which user namespaces need", sv)
	}
	rv, err := runcVersionFn(ctx, c)
	if err != nil {
		return off("read the version of the runc containerd runs: %v", err)
	}
	if v, ok := parseVersion(rv); !ok || versionLess(v, [3]int{1, 2, 0}) {
		return off("runc %s is older than 1.2, which idmapped mounts need", rv)
	}
	caps, err := snapshotterCapsFn(ctx, c, snapshotter)
	if err != nil {
		return off("read the capabilities of snapshotter %q: %v", snapshotter, err)
	}
	switch {
	case slices.Contains(caps, capRemapIDs):
	case slices.Contains(caps, capOnlyRemapIDs):
		return off("snapshotter %q remaps ids only through idmapped mounts, which this host does not take", snapshotter)
	case geteuidFn() != 0:
		return off("snapshotter %q cannot remap ids, and hull is not root to chown a copy", snapshotter)
	}
	return u
}

// RequireUserns returns an error that wraps ErrUsernsUnavailable when mode
// is UsernsOn and u has no user namespace.
func RequireUserns(mode UsernsMode, u Userns) error {
	if mode == UsernsOn && !u.On {
		return fmt.Errorf("--userns on: %w: %s", ErrUsernsUnavailable, u.Reason)
	}
	return nil
}
