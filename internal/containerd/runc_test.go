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
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/ociclient"
)

const planDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func planConfig(iso string) RunConfig {
	return RunConfig{
		Name:      "web",
		Backend:   "hvi",
		LogFile:   "/run/hull/web.log",
		Isolation: iso,
		MemoryMB:  512,
		CPUs:      1,
		Annotations: map[string]string{
			"org.example/team": "infra",
		},
	}
}

// planImage is what an image declares for urunc, which only a microVM
// reads.
var planImage = map[string]string{
	ociclient.HypervisorAnnotation:    "hvi",
	ociclient.UnikernelTypeAnnotation: "linux",
}

// The microVM plan is what newContainer built before process isolation
// existed: urunc's shim, every urunc key, the backend label and no
// isolation label.
func TestIsolationPlanMicroVM(t *testing.T) {
	for _, iso := range []string{"", isolation.MicroVM} {
		cfg := planConfig(iso)
		plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err != nil {
			t.Fatalf("isolation %q: %v", iso, err)
		}
		if plan.Runtime != RuntimeName {
			t.Errorf("isolation %q: runtime = %q, want %q", iso, plan.Runtime, RuntimeName)
		}
		want := UruncAnnotations(cfg.Annotations, planImage)
		if !reflect.DeepEqual(plan.Annotations, want) {
			t.Errorf("isolation %q: annotations = %v, want %v", iso, plan.Annotations, want)
		}
		for _, k := range uruncKeys {
			if _, ok := plan.Annotations[k]; !ok {
				t.Errorf("isolation %q: no %s in the annotations", iso, k)
			}
		}
		wantLabels := map[string]string{
			LabelName:        "web",
			LabelBackend:     "hvi",
			LabelImageDigest: planDigest,
			LabelLogFile:     "/run/hull/web.log",
			LabelNetwork:     "none",
		}
		if !reflect.DeepEqual(plan.Labels, wantLabels) {
			t.Errorf("isolation %q: labels = %v, want %v", iso, plan.Labels, wantLabels)
		}
		if _, ok := plan.Labels[LabelIsolation]; ok {
			t.Errorf("isolation %q: a microVM container carries %s", iso, LabelIsolation)
		}
		if !plan.CheckBoot {
			t.Errorf("isolation %q: CheckBoot false, want the urunc boot check", iso)
		}
		if len(plan.Extra) != 1 {
			t.Errorf("isolation %q: %d extra spec options, want the seccomp profile alone", iso, len(plan.Extra))
		}
	}
}

// A process instance runs under runc with the run's annotations alone: no
// urunc key, from the run or the image, and no backend.
func TestIsolationPlanProcess(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	cfg := planConfig(isolation.Process)
	plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Runtime != RuncRuntimeName {
		t.Errorf("runtime = %q, want %q", plan.Runtime, RuncRuntimeName)
	}
	if !reflect.DeepEqual(plan.Annotations, cfg.Annotations) {
		t.Errorf("annotations = %v, want the run's as given, %v", plan.Annotations, cfg.Annotations)
	}
	for k := range plan.Annotations {
		if strings.HasPrefix(k, uruncPrefix) {
			t.Errorf("annotation %s on a process instance", k)
		}
	}
	wantLabels := map[string]string{
		LabelName:        "web",
		LabelImageDigest: planDigest,
		LabelLogFile:     "/run/hull/web.log",
		LabelNetwork:     "none",
		LabelIsolation:   isolation.Process,
		LabelUserns:      "off",
	}
	if !reflect.DeepEqual(plan.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", plan.Labels, wantLabels)
	}
	if plan.CheckBoot {
		t.Error("CheckBoot true for a process instance, which urunc does not boot")
	}
	if len(plan.Extra) == 0 {
		t.Error("no extra spec options, want the process hardening")
	}
}

// A process instance's memory and CPU limits are its cgroup's, the only
// bound on what it takes from the host, so a run without them is refused
// rather than started unlimited.
func TestIsolationPlanProcessNeedsLimits(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	for _, lim := range [][2]int{{0, 1}, {-1, 1}, {512, 0}, {512, -2}} {
		cfg := planConfig(isolation.Process)
		cfg.MemoryMB, cfg.CPUs = lim[0], lim[1]
		_, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err == nil || !strings.Contains(err.Error(), "needs a memory and a CPU limit above 0") {
			t.Errorf("memory %d CPUs %d: err = %v, want a refusal", lim[0], lim[1], err)
		}
	}
	// A microVM takes them as its guest's size, and the run checks them.
	cfg := planConfig(isolation.MicroVM)
	cfg.MemoryMB, cfg.CPUs = 0, 0
	if _, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{}); err != nil {
		t.Errorf("microVM without limits: %v", err)
	}
}

// The memory limit holds swap too: memory plus swap equals memory, so runc
// leaves the container no swap on cgroup v1 or v2.
func TestProcessSpecOptsNoSwap(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubSwapAccounting(t, true)
	spec := generateSpec(t, processSpecOpts(512, false)...)
	const want = int64(512 << 20)
	r := spec.Linux.Resources
	if r == nil || r.Memory == nil || r.Memory.Limit == nil || r.Memory.Swap == nil {
		t.Fatalf("memory resources = %+v, want a limit and a swap limit", r)
	}
	if *r.Memory.Limit != want || *r.Memory.Swap != want {
		t.Errorf("memory limit %d, memory+swap %d; want both %d", *r.Memory.Limit, *r.Memory.Swap, want)
	}
	// The run's own memory option, applied after, keeps the swap limit.
	spec = generateSpec(t, append(processSpecOpts(512, false), oci.WithMemoryLimit(uint64(want)))...)
	if m := spec.Linux.Resources.Memory; *m.Limit != want || m.Swap == nil || *m.Swap != want {
		t.Errorf("after WithMemoryLimit: limit %d, swap %v; want both %d", *m.Limit, m.Swap, want)
	}
}

// A cgroup v1 host without swap accounting has no memsw file, which runc
// would write for a swap limit and fail the run on: the spec carries only the
// memory limit there.
func TestProcessSpecOptsWithoutSwapAccounting(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubSwapAccounting(t, false)
	spec := generateSpec(t, processSpecOpts(512, false)...)
	const want = int64(512 << 20)
	r := spec.Linux.Resources
	if r == nil || r.Memory == nil || r.Memory.Limit == nil {
		t.Fatalf("memory resources = %+v, want a limit", r)
	}
	if *r.Memory.Limit != want {
		t.Errorf("memory limit %d, want %d", *r.Memory.Limit, want)
	}
	if r.Memory.Swap != nil {
		t.Errorf("memory+swap = %d on a host without swap accounting; want none", *r.Memory.Swap)
	}
}

// stubSwapAccounting sets the swap accounting seam for the test's length.
func stubSwapAccounting(t *testing.T, accounted bool) {
	t.Helper()
	old := swapAccountingFn
	t.Cleanup(func() { swapAccountingFn = old })
	swapAccountingFn = func() bool { return accounted }
}

func TestIsolationPlanRefusesUnknown(t *testing.T) {
	_, err := isolationPlan(planConfig("wasm"), planImage, planDigest, runtimespec.User{})
	if !errors.Is(err, isolation.ErrUnknown) {
		t.Fatalf("err = %v, want isolation.ErrUnknown", err)
	}
	if !strings.Contains(err.Error(), `"wasm"`) {
		t.Errorf("err = %v, want it to name the isolation", err)
	}
}

// stubAppArmor sets the seams processSpecOpts reads for the test's length.
// A nil opt stands for an option that leaves the spec alone.
func stubAppArmor(t *testing.T, supported bool, euid int, opt func(string) oci.SpecOpts) {
	t.Helper()
	oldSupported, oldEuid, oldOpt := apparmorSupported, geteuidFn, apparmorProfileOpt
	t.Cleanup(func() {
		apparmorSupported, geteuidFn, apparmorProfileOpt = oldSupported, oldEuid, oldOpt
	})
	apparmorSupported = func() bool { return supported }
	geteuidFn = func() int { return euid }
	if opt == nil {
		opt = func(string) oci.SpecOpts {
			return func(context.Context, oci.Client, *containers.Container, *runtimespec.Spec) error { return nil }
		}
	}
	apparmorProfileOpt = opt
}

func generateSpec(t *testing.T, opts ...oci.SpecOpts) *oci.Spec {
	t.Helper()
	ctx := namespaces.WithNamespace(context.Background(), "test")
	spec, err := oci.GenerateSpecWithPlatform(ctx, nil, "linux/amd64", &containers.Container{ID: "test"}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// The spec a process instance runs with filters syscalls, keeps no new
// privileges, holds containerd's default capabilities only and masks the
// host's /proc paths. Without AppArmor on the host it names no profile.
func TestProcessSpecOptsHardening(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	spec := generateSpec(t, processSpecOpts(512, false)...)
	if spec.Linux == nil || spec.Linux.Seccomp == nil {
		t.Fatal("no seccomp profile in the spec")
	}
	if spec.Linux.Seccomp.DefaultAction != runtimespec.ActErrno {
		t.Errorf("seccomp default action = %s, want %s", spec.Linux.Seccomp.DefaultAction, runtimespec.ActErrno)
	}
	if len(spec.Linux.Seccomp.Syscalls) == 0 {
		t.Error("the seccomp profile allows no syscall")
	}
	if !spec.Process.NoNewPrivileges {
		t.Error("NoNewPrivileges false")
	}
	if spec.Process.Capabilities == nil || len(spec.Process.Capabilities.Bounding) == 0 {
		t.Fatal("no bounding capability set")
	}
	defaults := generateSpec(t)
	if !reflect.DeepEqual(spec.Process.Capabilities.Bounding, defaults.Process.Capabilities.Bounding) {
		t.Errorf("bounding set = %v, want containerd's default %v", spec.Process.Capabilities.Bounding,
			defaults.Process.Capabilities.Bounding)
	}
	for _, c := range spec.Process.Capabilities.Bounding {
		if c == "CAP_SYS_ADMIN" || c == "CAP_NET_ADMIN" || c == "CAP_SYS_PTRACE" {
			t.Errorf("bounding set holds %s", c)
		}
	}
	if len(spec.Linux.MaskedPaths) == 0 || len(spec.Linux.ReadonlyPaths) == 0 {
		t.Errorf("masked paths %v, read-only paths %v, want both", spec.Linux.MaskedPaths, spec.Linux.ReadonlyPaths)
	}
	if spec.Process.ApparmorProfile != "" {
		t.Errorf("AppArmor profile = %q on a host without AppArmor", spec.Process.ApparmorProfile)
	}
	if r := spec.Linux.Resources; r == nil || r.Pids == nil || r.Pids.Limit == nil || *r.Pids.Limit != ProcessPidsLimit {
		t.Errorf("pids limit = %+v, want %d", r, ProcessPidsLimit)
	}
}

func TestProcessSpecOptsAppArmorSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		supported bool
		euid      int
		want      bool
	}{
		{"supported, not root", true, 1000, false},
		{"supported, root", true, 0, true},
		{"unsupported, root", false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called []string
			stubAppArmor(t, tc.supported, tc.euid, func(name string) oci.SpecOpts {
				called = append(called, name)
				return func(_ context.Context, _ oci.Client, _ *containers.Container, s *runtimespec.Spec) error {
					s.Process.ApparmorProfile = name
					return nil
				}
			})
			spec := generateSpec(t, processSpecOpts(512, false)...)
			if !tc.want {
				if len(called) != 0 || spec.Process.ApparmorProfile != "" {
					t.Errorf("AppArmor option called with %v, profile %q; want neither", called, spec.Process.ApparmorProfile)
				}
				return
			}
			if !reflect.DeepEqual(called, []string{"hull-default"}) {
				t.Errorf("AppArmor option called with %v, want [hull-default]", called)
			}
			if spec.Process.ApparmorProfile != "hull-default" {
				t.Errorf("AppArmor profile = %q, want hull-default", spec.Process.ApparmorProfile)
			}
		})
	}
}

// A process container goes to the daemon under runc, with no urunc key and
// the isolation label; a microVM sibling from the same image still goes
// under urunc.
func TestNewProcessContainerThroughDaemon(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	proc, err := newContainer(ctx, c, image, RunConfig{
		Name:        "proc",
		Args:        []string{"sleep", "1"},
		Isolation:   isolation.Process,
		MemoryMB:    256,
		CPUs:        1,
		Annotations: map[string]string{"org.example/team": "infra"},
		LogFile:     filepath.Join(logDir, "proc.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Delete(context.Background(), client.WithSnapshotCleanup) })
	info, err := proc.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Runtime.Name != RuncRuntimeName {
		t.Errorf("runtime = %q, want %q", info.Runtime.Name, RuncRuntimeName)
	}
	if info.Labels[LabelIsolation] != isolation.Process {
		t.Errorf("labels = %v, want %s=%s", info.Labels, LabelIsolation, isolation.Process)
	}
	if _, ok := info.Labels[LabelBackend]; ok {
		t.Errorf("labels = %v, want no backend on a process instance", info.Labels)
	}
	spec, err := proc.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for k := range spec.Annotations {
		if strings.HasPrefix(k, uruncPrefix) {
			t.Errorf("annotation %s on a process instance", k)
		}
	}
	if spec.Annotations["org.example/team"] != "infra" {
		t.Errorf("annotations = %v, want the run's", spec.Annotations)
	}
	if spec.Linux == nil || spec.Linux.Seccomp == nil {
		t.Error("no seccomp profile in a process instance's spec")
	}
	if !spec.Process.NoNewPrivileges {
		t.Error("NoNewPrivileges false in a process instance's spec")
	}

	vm, err := newContainer(ctx, c, image, RunConfig{
		Name: "vm",
		Args: []string{"sleep", "1"},
		Annotations: map[string]string{
			ociclient.BootKernelAnnotation:    "/run/kernel",
			ociclient.BootInitrdAnnotation:    "/run/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
			ociclient.HypervisorAnnotation:    "firecracker",
		},
		Backend: "firecracker",
		LogFile: filepath.Join(logDir, "vm.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vm.Delete(context.Background(), client.WithSnapshotCleanup) })
	vmInfo, err := vm.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if vmInfo.Runtime.Name != RuntimeName {
		t.Errorf("microVM runtime = %q, want %q", vmInfo.Runtime.Name, RuntimeName)
	}
	if _, ok := vmInfo.Labels[LabelIsolation]; ok {
		t.Errorf("microVM labels = %v, want no %s", vmInfo.Labels, LabelIsolation)
	}
	if vmInfo.Labels[LabelBackend] != "firecracker" {
		t.Errorf("microVM labels = %v, want backend firecracker", vmInfo.Labels)
	}
}

// stubUserns is a user namespace for uid 1000, gid 1001, with subordinate
// ranges that differ, so a test tells the uid and gid mappings apart.
var stubUserns = Userns{
	On:      true,
	HostUID: 1000,
	HostGID: 1001,
	SubUID:  IDRange{Start: 100000, Count: 65536},
	SubGID:  IDRange{Start: 200000, Count: 65536},
}

// usernsConfig is a process run in stubUserns, by root's hull outside
// sudo, with a read-write and a read-only share.
func usernsConfig() RunConfig {
	cfg := sharesConfig(&Caller{})
	cfg.Userns = stubUserns
	return cfg
}

func TestIsolationPlanUserns(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	cfg := planConfig(isolation.Process)
	cfg.Userns = stubUserns
	plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Labels[LabelUserns] != "on" {
		t.Errorf("labels = %v, want %s=on", plan.Labels, LabelUserns)
	}
	for _, k := range []string{LabelUsernsReason, LabelHostShares} {
		if _, ok := plan.Labels[k]; ok {
			t.Errorf("labels = %v, want no %s", plan.Labels, k)
		}
	}
	spec := planSpec(t, plan)
	if !slices.ContainsFunc(spec.Linux.Namespaces, func(ns runtimespec.LinuxNamespace) bool {
		return ns.Type == runtimespec.UserNamespace && ns.Path == ""
	}) {
		t.Errorf("namespaces = %+v, want a new user namespace", spec.Linux.Namespaces)
	}
	wantUID := []runtimespec.LinuxIDMapping{{ContainerID: 0, HostID: 100000, Size: UsernsSize}}
	wantGID := []runtimespec.LinuxIDMapping{{ContainerID: 0, HostID: 200000, Size: UsernsSize}}
	if !reflect.DeepEqual(spec.Linux.UIDMappings, wantUID) || !reflect.DeepEqual(spec.Linux.GIDMappings, wantGID) {
		t.Errorf("mappings = %+v, %+v; want %+v, %+v", spec.Linux.UIDMappings, spec.Linux.GIDMappings, wantUID, wantGID)
	}
	if u := spec.Process.User; u.UID != 0 || u.GID != 0 {
		t.Errorf("user = %d:%d, want the image's root", u.UID, u.GID)
	}
	if spec.Linux.Seccomp == nil || !spec.Process.NoNewPrivileges {
		t.Error("the user namespace dropped the seccomp profile or no_new_privs")
	}
	if r := spec.Linux.Resources; r == nil || r.Pids == nil || r.Memory == nil || r.Memory.Limit == nil {
		t.Errorf("resources = %+v, want the pids and memory limits", r)
	}
	// The root file system is remapped to the namespace's ids.
	if len(plan.SnapshotOpts) != 1 {
		t.Fatalf("%d snapshot options, want the remapper labels", len(plan.SnapshotOpts))
	}
	var info snapshots.Info
	err = plan.SnapshotOpts[0](&info)
	if err != nil {
		t.Fatal(err)
	}
	if info.Labels[snapshots.LabelSnapshotUIDMapping] != "0:100000:65536" ||
		info.Labels[snapshots.LabelSnapshotGIDMapping] != "0:200000:65536" {
		t.Errorf("snapshot labels = %v, want the namespace's mappings", info.Labels)
	}

	// An image user the namespace does not map is refused.
	_, err = isolationPlan(cfg, planImage, planDigest, runtimespec.User{UID: UsernsSize})
	if err == nil || !strings.Contains(err.Error(), "maps ids 0 to 65535 only") {
		t.Errorf("uid %d: error = %v, want a refusal", UsernsSize, err)
	}
}

// In a user namespace, root's hull takes shares: each is a plain bind,
// id-mapped so the invoking user's files are the process's own.
func TestIsolationPlanUsernsShareIdmap(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubShareHost(t, false, map[string][]string{roShare.Source: {"/srv/data/mnt"}})
	for _, user := range []runtimespec.User{{}, {UID: 33, GID: 34}} {
		plan, err := isolationPlan(usernsConfig(), planImage, planDigest, user)
		if err != nil {
			t.Fatalf("user %d: %v", user.UID, err)
		}
		spec := planSpec(t, plan)
		wantUID := []runtimespec.LinuxIDMapping{{ContainerID: 1000, HostID: 100000 + user.UID, Size: 1}}
		wantGID := []runtimespec.LinuxIDMapping{{ContainerID: 1001, HostID: 200000 + user.GID, Size: 1}}
		for _, tc := range []struct {
			share runtimespec.Mount
			mode  string
		}{{rwShare, "rw"}, {roShare, "ro"}} {
			m := specMount(t, spec, tc.share.Destination)
			want := runtimespec.Mount{
				Destination: tc.share.Destination,
				Type:        "bind",
				Source:      tc.share.Source,
				Options:     []string{"bind", "rprivate", tc.mode},
				UIDMappings: wantUID,
				GIDMappings: wantGID,
			}
			if !reflect.DeepEqual(m, want) {
				t.Errorf("user %d: share = %+v, want %+v", user.UID, m, want)
			}
		}
	}
	// The run's own mounts are left as they were.
	if !slices.Equal(roShare.Options, []string{"rbind", "rprivate", "ro"}) || roShare.UIDMappings != nil {
		t.Errorf("the run's mount was changed: %+v", roShare)
	}
}

// Root in the user namespace keeps the capabilities a package install
// needs, and a user other than root gets none.
func TestIsolationPlanUsernsRootCaps(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	cfg := planConfig(isolation.Process)
	cfg.Userns = stubUserns
	plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	c := planSpec(t, plan).Process.Capabilities
	for name, set := range map[string][]string{"bounding": c.Bounding, "effective": c.Effective,
		"permitted": c.Permitted} {
		if !slices.Equal(set, usernsRootCaps) {
			t.Errorf("root: %s set = %v, want %v", name, set, usernsRootCaps)
		}
	}
	for _, name := range []string{"CAP_NET_RAW", "CAP_MKNOD", "CAP_SYS_ADMIN"} {
		if slices.Contains(c.Bounding, name) {
			t.Errorf("root: bounding set holds %s", name)
		}
	}

	plan, err = isolationPlan(cfg, planImage, planDigest, runtimespec.User{UID: 1000, GID: 1000})
	if err != nil {
		t.Fatal(err)
	}
	spec := planSpec(t, plan)
	if u := spec.Process.User; u.UID != 1000 || u.GID != 1000 {
		t.Errorf("user = %d:%d, want the image's 1000:1000", u.UID, u.GID)
	}
	c = spec.Process.Capabilities
	for name, set := range map[string][]string{"bounding": c.Bounding, "effective": c.Effective,
		"permitted": c.Permitted, "inheritable": c.Inheritable, "ambient": c.Ambient} {
		if len(set) != 0 {
			t.Errorf("uid 1000: %s set = %v, want none", name, set)
		}
	}
}

// A run without a user namespace builds the plan it built before user
// namespaces existed, plus the labels that say why there is none. Root's
// hull outside sudo still takes no share.
func TestIsolationPlanFallbackUnchanged(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	stubShareHost(t, true, nil)
	caller := &Caller{UID: 1000, GID: 1001}
	for _, u := range []Userns{{}, {Reason: "no 65536 subuid range for ananos in /etc/subuid"},
		{Reason: "off", HostUID: 1000, SubUID: IDRange{Start: 100000, Count: 65536}}} {
		cfg := sharesConfig(caller)
		cfg.Userns = u
		plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err != nil {
			t.Fatal(err)
		}
		user := processUser(runtimespec.User{}, *caller)
		mounts, err := processMounts(cfg.Name, cfg.Mounts, false)
		if err != nil {
			t.Fatal(err)
		}
		want := containerPlan{
			Runtime:     RuncRuntimeName,
			Annotations: cfg.Annotations,
			Labels: map[string]string{
				LabelName:        "web",
				LabelImageDigest: planDigest,
				LabelLogFile:     "/run/hull/web.log",
				LabelNetwork:     "none",
				LabelIsolation:   isolation.Process,
				LabelHostShares:  "true",
				LabelUserns:      "off",
			},
			User:   user,
			Mounts: mounts,
		}
		if u.Reason != "" {
			want.Labels[LabelUsernsReason] = u.Reason
		}
		if plan.Runtime != want.Runtime || !reflect.DeepEqual(plan.Annotations, want.Annotations) ||
			!reflect.DeepEqual(plan.Labels, want.Labels) || !reflect.DeepEqual(plan.User, want.User) ||
			!reflect.DeepEqual(plan.Mounts, want.Mounts) || plan.SnapshotOpts != nil {
			t.Errorf("userns %+v: plan = %+v, want %+v", u, plan, want)
		}
		want.Extra = processSpecOpts(cfg.MemoryMB, true)
		if got, w := planSpec(t, plan), planSpec(t, want); !reflect.DeepEqual(got, w) {
			t.Errorf("userns %+v: spec = %+v, want %+v", u, got, w)
		}
	}

	cfg := sharesConfig(&Caller{})
	cfg.Userns = Userns{Reason: "hull runs as root outside sudo"}
	_, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if !errors.Is(err, ErrShareAsRoot) {
		t.Errorf("host root without a user namespace: error = %v, want ErrShareAsRoot", err)
	}
}

// hull's init is bound in read-only, and the label records the init. A
// microVM ignores it.
func TestIsolationPlanInitMount(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	for _, u := range []Userns{{}, stubUserns} {
		cfg := planConfig(isolation.Process)
		cfg.Userns = u
		cfg.Init = &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"}
		plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Labels[LabelInit] != "hull" {
			t.Errorf("userns %v: labels = %v, want %s=hull", u.On, plan.Labels, LabelInit)
		}
		m := specMount(t, planSpec(t, plan), InitPath)
		if want := initMounts(cfg.Init)[0]; !reflect.DeepEqual(m, want) {
			t.Errorf("userns %v: init mount = %+v, want %+v", u.On, m, want)
		}
	}

	cfg := planConfig(isolation.Process)
	cfg.Init = &InitSpec{Mode: InitNone}
	plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Labels[LabelInit] != "none" || len(plan.Mounts) != 0 {
		t.Errorf("init none: labels %v, mounts %+v; want %s=none and no mount", plan.Labels, plan.Mounts, LabelInit)
	}

	cfg = planConfig(isolation.MicroVM)
	cfg.Init = &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"}
	plan, err = isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plan.Labels[LabelInit]; ok || len(plan.Mounts) != 0 {
		t.Errorf("microVM: labels %v, mounts %+v; want no init", plan.Labels, plan.Mounts)
	}
}

// The command a run's process starts with: hull's init wraps it, and idles
// without one, and an --exec-host binary replaces the image's Entrypoint
// and Cmd. A microVM ignores both.
func TestRunProcess(t *testing.T) {
	image := ocispec.ImageConfig{Entrypoint: []string{"/entry"}, Cmd: []string{"serve"}, WorkingDir: "/app"}
	hull := &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"}
	tool := &ExecHost{Path: "/opt/tools/bin/tool", Digest: planDigest}
	for _, tc := range []struct {
		name   string
		config ocispec.ImageConfig
		cfg    RunConfig
		want   []string
		bad    bool
	}{
		{name: "image", config: image, cfg: RunConfig{Isolation: isolation.Process},
			want: []string{"/entry", "serve"}},
		{name: "init hull", config: image, cfg: RunConfig{Isolation: isolation.Process, Init: hull},
			want: []string{InitPath, "__init", "--", "/entry", "serve"}},
		{name: "init hull, no command", cfg: RunConfig{Isolation: isolation.Process, Init: hull},
			want: []string{InitPath, "__init"}},
		{name: "init none, no command", cfg: RunConfig{Isolation: isolation.Process, Init: &InitSpec{Mode: InitNone}},
			bad: true},
		// An idle init runs no command: neither the image's Entrypoint and
		// Cmd nor the run's arguments reach the process.
		{name: "idle", config: image,
			cfg: RunConfig{Isolation: isolation.Process, Args: []string{"sh", "-c", "echo ran; exit 3"},
				Init: &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Idle: true}},
			want: []string{InitPath, "__init"}},
		{name: "idle with a status", config: image,
			cfg: RunConfig{Isolation: isolation.Process,
				Init: &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Status: "/s", Idle: true}},
			want: []string{InitPath, "__init", "--status", InitStatusPath}},
		{name: "idle over exec-host", config: image,
			cfg: RunConfig{Isolation: isolation.Process, ExecHost: tool,
				Init: &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Idle: true}},
			want: []string{InitPath, "__init"}},
		{name: "idle without hull's init", config: image,
			cfg: RunConfig{Isolation: isolation.Process, Init: &InitSpec{Mode: InitNone, Idle: true}}, bad: true},
		{name: "no init, no command", cfg: RunConfig{Isolation: isolation.Process}, bad: true},
		{name: "exec-host", config: image,
			cfg:  RunConfig{Isolation: isolation.Process, ExecHost: tool, Args: []string{"-v"}},
			want: []string{"/opt/tools/bin/tool", "-v"}},
		{name: "exec-host under init", config: image,
			cfg:  RunConfig{Isolation: isolation.Process, ExecHost: tool, Init: hull},
			want: []string{InitPath, "__init", "--", "/opt/tools/bin/tool"}},
		{name: "microVM", config: image, cfg: RunConfig{ExecHost: tool, Init: hull},
			want: []string{"/entry", "serve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := runProcess(tc.config, tc.cfg)
			if tc.bad {
				if err == nil {
					t.Fatalf("args = %q, want an error", p.Args)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.Args, tc.want) {
				t.Errorf("args = %q, want %q", p.Args, tc.want)
			}
		})
	}
}

// An --exec-host binary is bound alone, read-only at its own path, or its
// --exec-host-dir directory is; either is id-mapped in a user namespace, and
// the binary's path and digest, and the directory, are labels.
func TestIsolationPlanExecHost(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	for _, tc := range []struct {
		name string
		host *ExecHost
		bind string
	}{
		{"binary", &ExecHost{Path: "/opt/tools/bin/tool", Digest: planDigest}, "/opt/tools/bin/tool"},
		{"directory", &ExecHost{Path: "/opt/tools/bin/tool", Digest: planDigest, Dir: "/opt/tools"}, "/opt/tools"},
	} {
		for _, u := range []Userns{{}, stubUserns} {
			cfg := planConfig(isolation.Process)
			cfg.Userns = u
			cfg.ExecHost = tc.host
			plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
			if err != nil {
				t.Fatal(err)
			}
			if plan.Labels[LabelExecHost] != tc.host.Path || plan.Labels[LabelExecHostDigest] != planDigest ||
				plan.Labels[LabelExecHostDir] != tc.host.Dir {
				t.Errorf("%s, userns %v: labels = %v, want the binary's path, digest and directory",
					tc.name, u.On, plan.Labels)
			}
			want := runtimespec.Mount{
				Destination: tc.bind,
				Type:        "bind",
				Source:      tc.bind,
				Options:     []string{"bind", "rprivate", "ro", "nosuid", "nodev"},
			}
			if u.On {
				want.UIDMappings = []runtimespec.LinuxIDMapping{{ContainerID: 1000, HostID: 100000, Size: 1}}
				want.GIDMappings = []runtimespec.LinuxIDMapping{{ContainerID: 1001, HostID: 200000, Size: 1}}
			}
			if m := specMount(t, planSpec(t, plan), tc.bind); !reflect.DeepEqual(m, want) {
				t.Errorf("%s, userns %v: exec-host mount = %+v, want %+v", tc.name, u.On, m, want)
			}
		}
	}
}

// An idle init is recorded in a label beside the init's mode, so hull ps and
// inspect can say the image's command was not run.
func TestIsolationPlanIdleLabel(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	for _, tc := range []struct {
		init *InitSpec
		want string
	}{
		{&InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Idle: true}, "true"},
		{&InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"}, ""},
		{&InitSpec{Mode: InitNone}, ""},
	} {
		cfg := planConfig(isolation.Process)
		cfg.Init = tc.init
		plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := plan.Labels[LabelIdle]; got != tc.want || ok != (tc.want != "") {
			t.Errorf("init %+v: label %s = %q (set %v), want %q", tc.init, LabelIdle, got, ok, tc.want)
		}
		if plan.Labels[LabelInit] != string(tc.init.Mode) {
			t.Errorf("init %+v: label %s = %q", tc.init, LabelInit, plan.Labels[LabelInit])
		}
	}
}

// An idle run with an --exec-host binary binds and pins the binary as a run
// that runs it does, marks the init idle, and starts hull's init with no
// command: the binary runs only through hull exec.
func TestIsolationPlanIdleExecHost(t *testing.T) {
	stubAppArmor(t, false, 0, nil)
	tool := &ExecHost{Path: "/opt/tools/bin/tool", Digest: planDigest}
	for _, u := range []Userns{{}, stubUserns} {
		cfg := planConfig(isolation.Process)
		cfg.Userns = u
		cfg.ExecHost = tool
		cfg.Init = &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Idle: true}
		plan, err := isolationPlan(cfg, planImage, planDigest, runtimespec.User{})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Labels[LabelIdle] != "true" || plan.Labels[LabelExecHost] != tool.Path ||
			plan.Labels[LabelExecHostDigest] != planDigest {
			t.Errorf("userns %v: labels = %v, want idle and the binary's path and digest", u.On, plan.Labels)
		}
		m := specMount(t, planSpec(t, plan), tool.Path)
		if m.Source != tool.Path || !slices.Contains(m.Options, "ro") || (len(m.UIDMappings) > 0) != u.On {
			t.Errorf("userns %v: exec-host mount = %+v, want the binary read-only, id-mapped under userns", u.On, m)
		}
		p, err := runProcess(ocispec.ImageConfig{Entrypoint: []string{"/entry"}}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(p.Args, []string{InitPath, "__init"}) {
			t.Errorf("userns %v: args = %q, want hull's init with no command", u.On, p.Args)
		}
	}
}
