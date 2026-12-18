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
	"errors"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/pkg/oci"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/isolation"
)

// fakeCaller makes CallerOfRun see euid and uid/gid, the environment env,
// a system that lists no user names, and a rootless daemon's state
// directory when rootless is set.
func fakeCaller(t *testing.T, euid, uid, gid int, env map[string]string, rootless bool) {
	t.Helper()
	fakeIDs(t, euid, uid)
	oldGid, oldEnv, oldLookup := getgid, getenvFn, lookupUserFn
	t.Cleanup(func() { getgid, getenvFn, lookupUserFn = oldGid, oldEnv, oldLookup })
	getgid = func() int { return gid }
	getenvFn = func(k string) string { return env[k] }
	lookupUserFn = func(string) (string, error) { return "", user.UnknownUserIdError(0) }
	state := filepath.Join(t.TempDir(), "none")
	if rootless {
		state = t.TempDir()
	}
	t.Setenv("ROOTLESSKIT_STATE_DIR", state)
}

func TestCallerOfRun(t *testing.T) {
	for _, tc := range []struct {
		name           string
		euid, uid, gid int
		env            map[string]string
		rootless       bool
		want           Caller
	}{
		{"root under sudo", 0, 0, 0, map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1001"}, false,
			Caller{UID: 1000, GID: 1001}},
		{"root under sudo, no gid", 0, 0, 0, map[string]string{"SUDO_UID": "1000", "SUDO_GID": "x"}, false,
			Caller{UID: 1000, GID: 1000}},
		{"root under sudo from root", 0, 0, 0, map[string]string{"SUDO_UID": "0", "SUDO_GID": "0"}, false,
			Caller{}},
		{"root, no sudo", 0, 0, 0, nil, false, Caller{}},
		{"root, a SUDO_UID that is no number", 0, 0, 0, map[string]string{"SUDO_UID": "ananos"}, false, Caller{}},
		{"user on a root daemon", 1000, 1000, 1002, nil, false, Caller{UID: 1000, GID: 1002}},
		// sudo's variables in a user's environment mean nothing: only root
		// was run by sudo.
		{"user with stale sudo variables", 1000, 1000, 1002, map[string]string{"SUDO_UID": "0"}, false,
			Caller{UID: 1000, GID: 1002}},
		{"user on a rootless daemon", 1000, 1000, 1002, nil, true, Caller{Rootless: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeCaller(t, tc.euid, tc.uid, tc.gid, tc.env, tc.rootless)
			if got := CallerOfRun(); got != tc.want {
				t.Errorf("CallerOfRun() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCallerOfRunName(t *testing.T) {
	names := map[string]string{"1000": "ananos", "1001": "builder"}
	for _, tc := range []struct {
		name      string
		euid, uid int
		env       map[string]string
		want      string
	}{
		{"sudo with SUDO_USER", 0, 0, map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000", "SUDO_USER": "alice"},
			"alice"},
		{"sudo without SUDO_USER", 0, 0, map[string]string{"SUDO_UID": "1000", "SUDO_GID": "1000"}, "ananos"},
		{"sudo for a uid with no name", 0, 0, map[string]string{"SUDO_UID": "1002", "SUDO_GID": "1002"}, ""},
		{"user", 1001, 1001, nil, "builder"},
		{"user with no name", 1002, 1002, nil, ""},
		{"root, no sudo", 0, 0, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeCaller(t, tc.euid, tc.uid, tc.uid, tc.env, false)
			lookupUserFn = func(uid string) (string, error) {
				if n, ok := names[uid]; ok {
					return n, nil
				}
				return "", user.UnknownUserIdError(0)
			}
			if got := CallerOfRun().Name; got != tc.want {
				t.Errorf("CallerOfRun().Name = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProcessUser(t *testing.T) {
	caller := Caller{UID: 1000, GID: 1001}
	for _, tc := range []struct {
		name  string
		image runtimespec.User
		want  runtimespec.User
	}{
		{"image names no user", runtimespec.User{}, runtimespec.User{UID: 1000, GID: 1001}},
		{"image names root with a group", runtimespec.User{UID: 0, GID: 50}, runtimespec.User{UID: 1000, GID: 1001}},
		{"image names a user", runtimespec.User{UID: 33, GID: 33}, runtimespec.User{UID: 33, GID: 33}},
		{"image names a uid alone", runtimespec.User{UID: 65534}, runtimespec.User{UID: 65534}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := processUser(tc.image, caller); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("processUser(%+v) = %+v, want %+v", tc.image, got, tc.want)
			}
		})
	}
}

// stubShareHost makes processMounts see a kernel with or without
// mount_setattr, and the mounts below each source in below.
func stubShareHost(t *testing.T, recursive bool, below map[string][]string) {
	t.Helper()
	oldRec, oldSub := recursiveReadOnlyFn, submountsFn
	t.Cleanup(func() { recursiveReadOnlyFn, submountsFn = oldRec, oldSub })
	recursiveReadOnlyFn = func() bool { return recursive }
	submountsFn = func(dir string) ([]string, error) { return below[dir], nil }
}

var (
	rwShare = runtimespec.Mount{Type: "bind", Source: "/home/u/work", Destination: "/work",
		Options: []string{"rbind", "rprivate", "rw"}}
	roShare = runtimespec.Mount{Type: "bind", Source: "/srv/data", Destination: "/data",
		Options: []string{"rbind", "rprivate", "ro"}}
)

// sharesConfig is a process run with a read-write and a read-only share.
func sharesConfig(caller *Caller) RunConfig {
	cfg := planConfig(isolation.Process)
	cfg.Mounts = []runtimespec.Mount{rwShare, roShare}
	cfg.Caller = caller
	return cfg
}

// planSpec generates the spec the plan gives, as newContainer applies it.
func planSpec(t *testing.T, plan containerPlan) *oci.Spec {
	t.Helper()
	opts := []oci.SpecOpts{oci.WithUIDGID(plan.User.UID, plan.User.GID)}
	opts = append(opts, plan.Extra...)
	if len(plan.Mounts) > 0 {
		opts = append(opts, oci.WithMounts(plan.Mounts))
	}
	return generateSpec(t, opts...)
}

// specMount returns the spec's mount at dest.
func specMount(t *testing.T, spec *oci.Spec, dest string) runtimespec.Mount {
	t.Helper()
	for _, m := range spec.Mounts {
		if m.Destination == dest {
			return m
		}
	}
	t.Fatalf("no mount at %s in %+v", dest, spec.Mounts)
	return runtimespec.Mount{}
}

// A process instance run under sudo runs as the caller, with no capability
// in any set, no_new_privs and the syscall filter, its shares bound with the
// read-only one read-only all the way down, and the label that keeps hull
// exec from running as root in it.
func TestProcessPlanSharesAsTheCaller(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubShareHost(t, true, nil)
	plan, err := isolationPlan(sharesConfig(&Caller{UID: 1000, GID: 1001}), planImage, planDigest,
		runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Labels[LabelHostShares] != "true" {
		t.Errorf("labels = %v, want %s=true", plan.Labels, LabelHostShares)
	}
	spec := planSpec(t, plan)
	if u := spec.Process.User; u.UID != 1000 || u.GID != 1001 {
		t.Errorf("user = %d:%d, want 1000:1001", u.UID, u.GID)
	}
	c := spec.Process.Capabilities
	if c == nil {
		t.Fatal("no capabilities in the spec")
	}
	for name, set := range map[string][]string{"bounding": c.Bounding, "effective": c.Effective,
		"permitted": c.Permitted, "inheritable": c.Inheritable, "ambient": c.Ambient} {
		if len(set) != 0 {
			t.Errorf("%s set = %v, want none", name, set)
		}
	}
	if !spec.Process.NoNewPrivileges {
		t.Error("NoNewPrivileges false")
	}
	if spec.Linux == nil || spec.Linux.Seccomp == nil || len(spec.Linux.Seccomp.Syscalls) == 0 {
		t.Error("no seccomp profile in the spec")
	}
	rw := specMount(t, spec, "/work")
	if rw.Source != rwShare.Source || !slices.Contains(rw.Options, "rw") || slices.Contains(rw.Options, "rro") {
		t.Errorf("rw share = %+v, want it bound read-write", rw)
	}
	ro := specMount(t, spec, "/data")
	for _, o := range []string{"rbind", "ro", "rro"} {
		if !slices.Contains(ro.Options, o) {
			t.Errorf("ro share options = %v, want %s", ro.Options, o)
		}
	}
	// The run's own mounts are left as they were.
	if slices.Contains(roShare.Options, "rro") {
		t.Errorf("the run's mount was changed: %v", roShare.Options)
	}
}

// A process that runs as root on the host takes no share: not one an image
// with no user gets from root's hull outside sudo, nor one from a run whose
// caller is unknown. With no share it runs, as root, with containerd's
// default capabilities.
func TestProcessPlanRefusesSharesAsRoot(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubShareHost(t, true, nil)
	for _, caller := range []*Caller{nil, {}} {
		_, err := isolationPlan(sharesConfig(caller), planImage, planDigest, runtimespec.User{})
		if !errors.Is(err, ErrShareAsRoot) || !strings.Contains(err.Error(), "root on the host") {
			t.Errorf("caller %+v: error = %v, want the shares refused for root", caller, err)
		}
	}
	plan, err := isolationPlan(planConfig(isolation.Process), planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	spec := planSpec(t, plan)
	if spec.Process.User.UID != 0 {
		t.Errorf("uid = %d, want 0", spec.Process.User.UID)
	}
	defaults := generateSpec(t)
	if !reflect.DeepEqual(spec.Process.Capabilities.Bounding, defaults.Process.Capabilities.Bounding) {
		t.Errorf("bounding set = %v, want containerd's default", spec.Process.Capabilities.Bounding)
	}
	if _, ok := plan.Labels[LabelHostShares]; ok {
		t.Errorf("labels = %v, want no %s without shares", plan.Labels, LabelHostShares)
	}
}

// An image that names a user other than root runs as it, so root's hull
// gives it shares too; on a rootless daemon uid 0 is the caller, not root.
func TestProcessPlanSharesAsAUserOtherThanRoot(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubShareHost(t, true, nil)
	plan, err := isolationPlan(sharesConfig(&Caller{}), planImage, planDigest, runtimespec.User{UID: 33, GID: 33})
	if err != nil {
		t.Fatalf("image user 33 from root's hull: %v", err)
	}
	if u := planSpec(t, plan).Process.User; u.UID != 33 || u.GID != 33 {
		t.Errorf("user = %d:%d, want the image's 33:33", u.UID, u.GID)
	}
	plan, err = isolationPlan(sharesConfig(&Caller{Rootless: true}), planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatalf("rootless: %v", err)
	}
	if u := planSpec(t, plan).Process.User; u.UID != 0 {
		t.Errorf("rootless user = %d, want 0, the caller in the daemon's namespace", u.UID)
	}
	if _, ok := plan.Labels[LabelHostShares]; ok {
		t.Errorf("rootless labels = %v, want no %s: its root is not the host's", plan.Labels, LabelHostShares)
	}
}

// On a kernel without mount_setattr, a read-only share with no mount below
// it keeps plain ro, which covers all of it, and one with mounts below it is
// refused, naming them; a read-write share is not looked at.
func TestProcessPlanReadOnlyWithoutRecursiveSupport(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	caller := &Caller{UID: 1000, GID: 1000}

	stubShareHost(t, false, map[string][]string{rwShare.Source: {rwShare.Source + "/sub"}})
	plan, err := isolationPlan(sharesConfig(caller), planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	ro := specMount(t, planSpec(t, plan), "/data")
	if !slices.Contains(ro.Options, "ro") || slices.Contains(ro.Options, "rro") {
		t.Errorf("ro share options = %v, want ro without rro", ro.Options)
	}

	stubShareHost(t, false, map[string][]string{roShare.Source: {roShare.Source + "/cache"}})
	_, err = isolationPlan(sharesConfig(caller), planImage, planDigest, runtimespec.User{})
	if !errors.Is(err, ErrShareSubmounts) || !strings.Contains(err.Error(), roShare.Source+"/cache") {
		t.Errorf("error = %v, want the share refused for the mount below it", err)
	}
}

// A microVM keeps the image's user and the run's shares as given, whatever
// the caller: urunc takes them into the guest.
func TestMicroVMPlanKeepsUserAndShares(t *testing.T) {
	cfg := sharesConfig(&Caller{UID: 1000, GID: 1000})
	cfg.Isolation = isolation.MicroVM
	plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.User, runtimespec.User{}) || !reflect.DeepEqual(plan.Mounts, cfg.Mounts) {
		t.Errorf("user %+v, mounts %+v; want root and the run's mounts", plan.User, plan.Mounts)
	}
}

func TestSubmountsIn(t *testing.T) {
	table := strings.Join([]string{
		`22 1 8:1 / / rw - ext4 /dev/sda1 rw`,
		`30 22 0:5 / /srv/data rw - ext4 /dev/sdb1 rw`,
		`31 30 0:6 / /srv/data/cache rw - tmpfs tmpfs rw`,
		`32 30 0:7 / /srv/data/my\040disk rw - tmpfs tmpfs rw`,
		`33 22 0:8 / /srv/database rw - tmpfs tmpfs rw`,
		`bad`,
	}, "\n")
	got, err := submountsIn(strings.NewReader(table), "/srv/data")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/srv/data/cache", "/srv/data/my disk"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("submounts = %q, want %q", got, want)
	}
}

// hull exec refuses root in a process instance whose uid 0 is root on the
// host and that has shares, and lets its own user and others run.
func TestCheckExecUser(t *testing.T) {
	shared := map[string]string{LabelHostShares: "true"}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		uid    uint32
		refuse bool
	}{
		{"root with shares", shared, 0, true},
		{"the instance's user with shares", shared, 1000, false},
		{"root without shares", map[string]string{}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkExecUser("proc", tc.labels, &runtimespec.Process{User: runtimespec.User{UID: tc.uid}})
			if tc.refuse != (err != nil) || (err != nil && !errors.Is(err, ErrExecAsRoot)) {
				t.Errorf("error = %v, want refused %v", err, tc.refuse)
			}
		})
	}
}

// HostRunUser is the user the init is checked for: the image's when it is
// not root, else the caller.
func TestHostRunUser(t *testing.T) {
	caller := Caller{UID: 1000, GID: 1001}
	for _, tc := range []struct {
		user     string
		uid, gid uint32
	}{
		{"", 1000, 1001},
		{"0", 1000, 1001},
		{"65534", 65534, 0},
		{"65534:65533", 65534, 65533},
	} {
		uid, gid := HostRunUser(ocispec.ImageConfig{User: tc.user}, caller)
		if uid != tc.uid || gid != tc.gid {
			t.Errorf("HostRunUser(%q) = %d:%d, want %d:%d", tc.user, uid, gid, tc.uid, tc.gid)
		}
	}
}
