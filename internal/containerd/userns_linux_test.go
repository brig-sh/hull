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
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/client"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestParseSubIDs(t *testing.T) {
	const file = `# subordinate ids
ananos:100000:65536

1000:300000:65536
short:400000:1000
short:500000:131072
broken:x:65536
toolong:1:2:3
`
	for _, tc := range []struct {
		name   string
		user   string
		uid    uint32
		want   IDRange
		wantOK bool
	}{
		{"by name", "ananos", 1001, IDRange{Start: 100000, Count: 65536}, true},
		{"by uid", "", 1000, IDRange{Start: 300000, Count: 65536}, true},
		{"by uid when the name has no range", "nobody", 1000, IDRange{Start: 300000, Count: 65536}, true},
		{"a short range is skipped", "short", 1002, IDRange{Start: 500000, Count: 131072}, true},
		{"a line it cannot read is skipped", "broken", 1003, IDRange{}, false},
		{"a line of four fields is skipped", "toolong", 1004, IDRange{}, false},
		{"no range", "other", 1005, IDRange{}, false},
		{"a comment is no user", "# subordinate ids", 1006, IDRange{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := parseSubIDs(strings.NewReader(file), tc.user, tc.uid)
			if err != nil || ok != tc.wantOK || got != tc.want {
				t.Errorf("parseSubIDs(%q, %d) = %+v, %v, %v; want %+v, %v, nil",
					tc.user, tc.uid, got, ok, err, tc.want, tc.wantOK)
			}
		})
	}
}

// usernsHost is a host and daemon that ProbeUserns and CheckUsernsDaemon
// take, one field at a time.
type usernsHost struct {
	subuid, subgid string
	maxUserNS      int
	maxUserNSErr   error
	mountSetattr   bool
	fs             map[string]string
	release        string
	runc           string
	runcErr        error
	server         string
	serverErr      error
	caps           []string
	capsErr        error
	euid           int
}

// goodUsernsHost returns a host and daemon that run a user namespace for
// ananos, uid 1000.
func goodUsernsHost() usernsHost {
	return usernsHost{
		subuid:       "ananos:100000:65536\n",
		subgid:       "ananos:200000:65536\n",
		maxUserNS:    63000,
		mountSetattr: true,
		fs:           map[string]string{"/home/ananos/work": "ext4", "/tmp/x": "tmpfs"},
		release:      "6.8.0-45-generic",
		runc:         "1.2.5",
		server:       "v2.1.4",
		caps:         []string{"remap-ids"},
		euid:         1000,
	}
}

// stub points the userns seams at h for the length of the test. An empty
// subuid or subgid leaves its file out.
func (h usernsHost) stub(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldUID, oldGID := subUIDFile, subGIDFile
	oldMax, oldFS, oldRelease := maxUserNamespacesFn, idmapFSFn, kernelReleaseFn
	oldRunc, oldServer, oldCaps := runcVersionFn, serverVersionFn, snapshotterCapsFn
	oldRRO, oldEUID := recursiveReadOnlyFn, geteuidFn
	t.Cleanup(func() {
		subUIDFile, subGIDFile = oldUID, oldGID
		maxUserNamespacesFn, idmapFSFn, kernelReleaseFn = oldMax, oldFS, oldRelease
		runcVersionFn, serverVersionFn, snapshotterCapsFn = oldRunc, oldServer, oldCaps
		recursiveReadOnlyFn, geteuidFn = oldRRO, oldEUID
	})
	subUIDFile = filepath.Join(dir, "subuid")
	subGIDFile = filepath.Join(dir, "subgid")
	for path, content := range map[string]string{subUIDFile: h.subuid, subGIDFile: h.subgid} {
		if content == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	maxUserNamespacesFn = func() (int, error) { return h.maxUserNS, h.maxUserNSErr }
	recursiveReadOnlyFn = func() bool { return h.mountSetattr }
	idmapFSFn = func(path string) (string, error) {
		if fs, ok := h.fs[path]; ok {
			return fs, nil
		}
		return "", os.ErrNotExist
	}
	kernelReleaseFn = func() string { return h.release }
	runcVersionFn = func(context.Context, *client.Client) (string, error) { return h.runc, h.runcErr }
	serverVersionFn = func(context.Context, *client.Client) (string, error) { return h.server, h.serverErr }
	snapshotterCapsFn = func(context.Context, *client.Client, string) ([]string, error) { return h.caps, h.capsErr }
	geteuidFn = func() int { return h.euid }
}

var ananosCaller = Caller{UID: 1000, GID: 1000, Name: "ananos"}

func TestProbeUsernsReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller Caller
		binds  []string
		host   func(*usernsHost)
		want   string
	}{
		{"rootless daemon", Caller{Rootless: true}, nil, nil, "rootless"},
		{"root outside sudo", Caller{}, nil, nil,
			"hull runs as root outside sudo, so there is no invoking user whose ids to map; " +
				"run it through sudo from the account that should own the files"},
		{"no subuid file", ananosCaller, nil, func(h *usernsHost) { h.subuid = "" }, "no 65536 subuid range for ananos"},
		{"a short subuid range", ananosCaller, nil, func(h *usernsHost) { h.subuid = "ananos:100000:1000\n" },
			"no 65536 subuid range for ananos"},
		{"no subgid range", ananosCaller, nil, func(h *usernsHost) { h.subgid = "other:1:65536\n" },
			"no 65536 subgid range for ananos"},
		{"no name, no range for the uid", Caller{UID: 1000, GID: 1000}, nil, nil,
			"no 65536 subuid range for uid 1000"},
		{"max_user_namespaces is 0", ananosCaller, nil, func(h *usernsHost) { h.maxUserNS = 0 },
			"max_user_namespaces is 0"},
		{"max_user_namespaces unreadable", ananosCaller, nil, func(h *usernsHost) { h.maxUserNSErr = os.ErrPermission },
			"read max_user_namespaces"},
		{"no mount_setattr", ananosCaller, nil, func(h *usernsHost) { h.mountSetattr = false },
			"idmapped mounts need Linux 5.12"},
		{"a share on nfs", ananosCaller, []string{"/home/ananos/work", "/mnt/nfs"},
			func(h *usernsHost) { h.fs["/mnt/nfs"] = "nfs" },
			"/mnt/nfs is on nfs, which takes no idmapped mount on Linux 6.8.0-45-generic"},
		{"a share on tmpfs before 6.3", ananosCaller, []string{"/tmp/x"}, func(h *usernsHost) { h.release = "6.1.0-28-amd64" },
			"/tmp/x is on tmpfs, which takes no idmapped mount on Linux 6.1.0-28-amd64"},
		{"a share that is gone", ananosCaller, []string{"/gone"}, nil, "read the file system of /gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := goodUsernsHost()
			if tc.host != nil {
				tc.host(&h)
			}
			h.stub(t)
			u := ProbeUserns(tc.caller, tc.binds)
			if u.On || !strings.Contains(u.Reason, tc.want) {
				t.Errorf("ProbeUserns() = %+v; want off, with a reason that holds %q", u, tc.want)
			}
		})
	}
}

func TestProbeUsernsOn(t *testing.T) {
	h := goodUsernsHost()
	// A range by uid serves a caller whose name has none, and the first long
	// enough range is the one.
	h.subgid = "ananos:1:100\n1000:200000:131072\nananos:300000:65536\n"
	h.stub(t)
	got := ProbeUserns(Caller{UID: 1000, GID: 1001, Name: "ananos"}, []string{"/home/ananos/work", "/tmp/x"})
	want := Userns{On: true, HostUID: 1000, HostGID: 1001,
		SubUID: IDRange{Start: 100000, Count: 65536}, SubGID: IDRange{Start: 200000, Count: 131072}}
	if got != want {
		t.Errorf("ProbeUserns() = %+v, want %+v", got, want)
	}
}

func TestCheckUsernsDaemon(t *testing.T) {
	on := Userns{On: true, HostUID: 1000, HostGID: 1000,
		SubUID: IDRange{Start: 100000, Count: 65536}, SubGID: IDRange{Start: 200000, Count: 65536}}
	for _, tc := range []struct {
		name string
		host func(*usernsHost)
		want string
	}{
		{"all there", nil, ""},
		{"containerd 2 without a v", func(h *usernsHost) { h.server = "2.0.0" }, ""},
		{"a snapshotter that cannot remap, as root", func(h *usernsHost) { h.caps, h.euid = nil, 0 }, ""},
		{"containerd 1.7", func(h *usernsHost) { h.server = "1.7.24" }, "containerd 1.7.24 is older than 2.0"},
		{"no containerd version", func(h *usernsHost) { h.serverErr = errors.New("unavailable") },
			"read the containerd version: unavailable"},
		{"runc 1.1", func(h *usernsHost) { h.runc = "1.1.12-0ubuntu3" }, "runc 1.1.12-0ubuntu3 is older than 1.2"},
		{"no runc", func(h *usernsHost) { h.runcErr = errors.New("ask containerd about io.containerd.runc.v2: no") },
			"read the version of the runc containerd runs: ask containerd"},
		{"a snapshotter that cannot remap", func(h *usernsHost) { h.caps = []string{"rebase"} },
			`snapshotter "overlayfs" cannot remap ids`},
		{"a snapshotter that remaps only through idmapped mounts",
			func(h *usernsHost) { h.caps, h.euid = []string{"only-remap-ids"}, 0 }, "remaps ids only through"},
		{"no snapshotter capabilities", func(h *usernsHost) { h.capsErr = errors.New("no such plugin") },
			"no such plugin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := goodUsernsHost()
			if tc.host != nil {
				tc.host(&h)
			}
			h.stub(t)
			got := CheckUsernsDaemon(context.Background(), nil, "overlayfs", on)
			if tc.want == "" {
				if got != on {
					t.Errorf("CheckUsernsDaemon() = %+v, want %+v", got, on)
				}
				return
			}
			if got.On || !strings.Contains(got.Reason, tc.want) {
				t.Errorf("CheckUsernsDaemon() = %+v; want off, with a reason that holds %q", got, tc.want)
			}
		})
	}
	t.Run("off stays off", func(t *testing.T) {
		h := goodUsernsHost()
		h.server = "1.7.24"
		h.stub(t)
		off := Userns{Reason: "max_user_namespaces is 0"}
		if got := CheckUsernsDaemon(context.Background(), nil, "overlayfs", off); got != off {
			t.Errorf("CheckUsernsDaemon() = %+v, want %+v", got, off)
		}
	})
}

func TestRequireUserns(t *testing.T) {
	on := Userns{On: true}
	off := Userns{Reason: "max_user_namespaces is 0"}
	for _, tc := range []struct {
		mode    UsernsMode
		u       Userns
		wantErr bool
	}{
		{UsernsAuto, on, false},
		{UsernsAuto, off, false},
		{UsernsOn, on, false},
		{UsernsOn, off, true},
		{UsernsOff, on, false},
		{UsernsOff, off, false},
	} {
		err := RequireUserns(tc.mode, tc.u)
		if (err != nil) != tc.wantErr {
			t.Errorf("RequireUserns(%s, on=%v) = %v, want an error %v", tc.mode, tc.u.On, err, tc.wantErr)
			continue
		}
		if err != nil && (!errors.Is(err, ErrUsernsUnavailable) || !strings.Contains(err.Error(), off.Reason)) {
			t.Errorf("RequireUserns(%s, off) = %v, want ErrUsernsUnavailable with the reason", tc.mode, err)
		}
	}
}

func TestParseUsernsMode(t *testing.T) {
	for _, s := range []string{"auto", "on", "off"} {
		m, err := ParseUsernsMode(s)
		if err != nil || string(m) != s {
			t.Errorf("ParseUsernsMode(%q) = %q, %v", s, m, err)
		}
	}
	for _, s := range []string{"", "yes", "On"} {
		if _, err := ParseUsernsMode(s); err == nil || !strings.Contains(err.Error(), "invalid --userns") {
			t.Errorf("ParseUsernsMode(%q) error = %v, want invalid --userns", s, err)
		}
	}
}

func TestUsernsMappings(t *testing.T) {
	u := Userns{On: true, HostUID: 1000, HostGID: 1001,
		SubUID: IDRange{Start: 100000, Count: 65536}, SubGID: IDRange{Start: 200000, Count: 65536}}
	if got, want := u.UIDMappings(), []specs.LinuxIDMapping{{ContainerID: 0, HostID: 100000, Size: 65536}}; !reflect.DeepEqual(got, want) {
		t.Errorf("UIDMappings() = %+v, want %+v", got, want)
	}
	if got, want := u.GIDMappings(), []specs.LinuxIDMapping{{ContainerID: 0, HostID: 200000, Size: 65536}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GIDMappings() = %+v, want %+v", got, want)
	}
	for _, tc := range []struct {
		ctrUID, ctrGID       uint32
		wantUIDHost, wantGID uint32
	}{
		{0, 0, 100000, 200000},
		{1000, 1000, 101000, 201000},
	} {
		uids, gids := u.MountMappings(tc.ctrUID, tc.ctrGID)
		wantUIDs := []specs.LinuxIDMapping{{ContainerID: 1000, HostID: tc.wantUIDHost, Size: 1}}
		wantGIDs := []specs.LinuxIDMapping{{ContainerID: 1001, HostID: tc.wantGID, Size: 1}}
		if !reflect.DeepEqual(uids, wantUIDs) || !reflect.DeepEqual(gids, wantGIDs) {
			t.Errorf("MountMappings(%d, %d) = %+v, %+v; want %+v, %+v",
				tc.ctrUID, tc.ctrGID, uids, gids, wantUIDs, wantGIDs)
		}
	}
}
