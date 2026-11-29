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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/internal/imageplatform"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

func TestUruncAnnotations(t *testing.T) {
	image := imageUrunc(
		map[string]string{
			ociclient.UnikernelBinaryAnnotation:   "/unikernel/app",
			ociclient.BootKernelAnnotation:        "/etc/shadow",
			"com.urunc.unikernel.vAccel":          "exec",
			"com.urunc.unikernel.rootfsMode":      "overlay-block",
			"com.urunc.unikernel.hyperlightPorts": "8080",
			NetSocketAnnotation:                   "/run/containerd/containerd.sock",
			"org.opencontainers.image.title":      "app",
		},
		map[string]string{
			ociclient.UnikernelBinaryAnnotation: "/from/labels",
			ociclient.HypervisorAnnotation:      "firecracker",
			ociclient.BootInitrdAnnotation:      "/etc/passwd",
			NetAddressAnnotation:                "10.87.0.10/24",
			NetGatewayAnnotation:                "10.87.0.1",
		},
	)
	// The ports a hyperlight guest serves on are the image's to declare,
	// as urunc reads them from its urunc.json. The root mode and the
	// gateway are the host's.
	want := map[string]string{
		ociclient.UnikernelBinaryAnnotation:   "/unikernel/app",
		ociclient.HypervisorAnnotation:        "firecracker",
		"com.urunc.unikernel.hyperlightPorts": "8080",
	}
	if !reflect.DeepEqual(image, want) {
		t.Errorf("imageUrunc = %v, want %v: the manifest over the labels, and no host keys", image, want)
	}

	got := UruncAnnotations(map[string]string{
		ociclient.HypervisorAnnotation: "cloud-hypervisor",
		ociclient.BootKernelAnnotation: "/host/kernel",
		"example.com/other":            "kept",
	}, image)
	for _, k := range uruncKeys {
		_, ok := got[k]
		if !ok {
			t.Errorf("no %s in the spec annotations, so the shim would take the image's", k)
		}
	}
	for k, v := range map[string]string{
		ociclient.UnikernelBinaryAnnotation: "/unikernel/app",
		ociclient.HypervisorAnnotation:      "cloud-hypervisor",
		ociclient.BootKernelAnnotation:      "/host/kernel",
		ociclient.BootInitrdAnnotation:      "",
		"com.urunc.unikernel.rootfsMode":    "",
		NetSocketAnnotation:                 "",
		NetAddressAnnotation:                "",
		NetGatewayAnnotation:                "",
		"example.com/other":                 "kept",
	} {
		value, ok := got[k]
		if !ok || value != v {
			t.Errorf("%s = %q (set: %t), want %q", k, value, ok, v)
		}
	}
}

func TestProcessFromImage(t *testing.T) {
	config := ocispec.ImageConfig{Entrypoint: []string{"/init"}, Cmd: []string{"serve"}, User: "1000:100"}
	p, err := processFromImage(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Args, []string{"/init", "serve"}) || p.Cwd != "/" || p.User.UID != 1000 || p.User.GID != 100 {
		t.Errorf("process = %+v, want /init serve in / as 1000:100", p)
	}
	p, err = processFromImage(config, []string{"sleep", "1"})
	if err != nil || !reflect.DeepEqual(p.Args, []string{"/init", "sleep", "1"}) {
		t.Errorf("with args: %v, %v; want the entrypoint kept and the cmd replaced", p.Args, err)
	}
	_, err = processFromImage(ocispec.ImageConfig{}, nil)
	if err == nil {
		t.Error("an image with no command and no args was accepted")
	}
}

func TestNumericUser(t *testing.T) {
	for _, tc := range []struct {
		user     string
		uid, gid uint32
	}{
		{"", 0, 0},
		{"root", 0, 0},
		{"0", 0, 0},
		{"1000", 1000, 0},
		{"1000:1000", 1000, 1000},
		{"root:5", 0, 5},
	} {
		uid, gid, err := numericUser(tc.user)
		if err != nil || uid != tc.uid || gid != tc.gid {
			t.Errorf("numericUser(%q) = %d, %d, %v; want %d, %d", tc.user, uid, gid, err, tc.uid, tc.gid)
		}
	}
	for _, user := range []string{"nobody", "1000:staff", "-1"} {
		_, _, err := numericUser(user)
		if err == nil || !strings.Contains(err.Error(), "numeric") {
			t.Errorf("numericUser(%q): error = %v, want a refusal", user, err)
		}
	}
}

// annotatedImage records the image name, whose manifest is TaskImage's for
// the host with annotations added, so it unpacks to TaskImage's layers.
func annotatedImage(ctx context.Context, t *testing.T, c *client.Client, name string, annotations map[string]string) {
	t.Helper()
	base, err := c.Pull(ctx, containerdtest.TaskImage, client.WithPullUnpack)
	if err != nil {
		t.Fatal(err)
	}
	cs := c.ContentStore()
	manifest, err := images.Manifest(ctx, cs, base.Target(), platforms.Default())
	if err != nil {
		t.Fatal(err)
	}
	manifest.Annotations = annotations
	p := platforms.DefaultSpec()
	desc := containerdtest.WriteBlob(ctx, t, cs, ocispec.MediaTypeImageManifest, manifest)
	desc.Platform = &p
	containerdtest.CreateImage(ctx, t, c, name, desc)
}

func runPlatform(t *testing.T) ocispec.Platform {
	t.Helper()
	p, err := imageplatform.Parse("linux/" + runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// An image cannot name the host kernel or initrd a VM boots: the run's are
// in the spec, and every other urunc key is too, so urunc's shim has none
// left to copy from the manifest.
func TestNewContainerThroughDaemon(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	const name = "example.com/hull-test/annotated:1"
	annotatedImage(ctx, t, c, name, map[string]string{
		ociclient.BootKernelAnnotation: "/etc/shadow",
		ociclient.BootInitrdAnnotation: "/etc/shadow",
		ociclient.HypervisorAnnotation: "firecracker",
	})
	img, err := ImageForRun(ctx, c, name, "never", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "vm.log")
	ctr, err := newContainer(ctx, c, image, RunConfig{
		Name:     "vm",
		Args:     []string{"sleep", "1"},
		Env:      []string{"PATH=/custom", "FOO=bar"},
		MemoryMB: 256,
		CPUs:     2,
		Annotations: map[string]string{
			ociclient.BootKernelAnnotation:    "/run/kernel",
			ociclient.BootInitrdAnnotation:    "/run/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
		},
		Backend: "firecracker",
		LogFile: logFile,
		Mounts:  []runtimespec.Mount{{Type: "bind", Source: "/srv/work", Destination: "/workspace", Options: []string{"rbind", "ro"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctr.Delete(context.Background(), client.WithSnapshotCleanup) })

	info, err := ctr.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Runtime.Name != RuntimeName {
		t.Errorf("runtime = %q, want %q", info.Runtime.Name, RuntimeName)
	}
	// The name is a label, and the ID one of the container's own, new for
	// each run of the name.
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(ctr.ID()) {
		t.Errorf("container ID = %q, want 16 hex digits", ctr.ID())
	}
	// Another run of vm, on a network, and one on a gateway.
	networked := func(n *Network) client.Container {
		t.Helper()
		ctr, err := newContainer(ctx, c, image, RunConfig{Name: "vm", Hostname: "box", Args: []string{"true"}, Annotations: map[string]string{
			ociclient.BootKernelAnnotation:    "/run/kernel",
			ociclient.BootInitrdAnnotation:    "/run/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
		}, Network: n})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ctr.Delete(context.Background(), client.WithSnapshotCleanup) })
		return ctr
	}
	again := networked(testNetwork(filepath.Join(t.TempDir(), "vm.net")))
	if again.ID() == ctr.ID() {
		t.Errorf("a second container of vm has the first's ID, %s", ctr.ID())
	}
	gateway := testNetwork(filepath.Join(t.TempDir(), "vm.net"))
	gateway.Mode = "gateway"
	gateway.GatewaySocket = "/run/user/1000/gw.sock"
	onGateway := networked(gateway)
	wantLabels := map[string]string{
		LabelName:        "vm",
		LabelBackend:     "firecracker",
		LabelImageDigest: img.Target().Digest.String(),
		LabelLogFile:     logFile,
		LabelNetwork:     "none",
	}
	if !reflect.DeepEqual(info.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", info.Labels, wantLabels)
	}
	againInfo, err := again.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, hasSocket := againInfo.Labels[LabelGatewaySocket]
	if againInfo.Labels[LabelNetwork] != "shared" || hasSocket {
		t.Errorf("labels of a run with a network = %v, want its mode, shared, and no gateway socket", againInfo.Labels)
	}
	gatewayInfo, err := onGateway.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gatewayInfo.Labels[LabelNetwork] != "gateway" || gatewayInfo.Labels[LabelGatewaySocket] != "/run/user/1000/gw.sock" {
		t.Errorf("labels of a gateway run = %v, want its mode, gateway, and its control socket", gatewayInfo.Labels)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(spec.Mounts, func(m runtimespec.Mount) bool {
		return m.Destination == "/workspace" && m.Source == "/srv/work" && slices.Equal(m.Options, []string{"rbind", "ro"})
	}) {
		t.Errorf("spec mounts = %+v, want the run's bind mount of /srv/work at /workspace", spec.Mounts)
	}
	for _, k := range uruncKeys {
		_, ok := spec.Annotations[k]
		if !ok {
			t.Errorf("no %s in the spec", k)
		}
	}
	if spec.Annotations[ociclient.BootKernelAnnotation] != "/run/kernel" || spec.Annotations[ociclient.BootInitrdAnnotation] != "/run/initrd" {
		t.Errorf("boot kernel %q, initrd %q, want the run's, not the image's", spec.Annotations[ociclient.BootKernelAnnotation],
			spec.Annotations[ociclient.BootInitrdAnnotation])
	}
	if spec.Annotations[ociclient.HypervisorAnnotation] != "firecracker" {
		t.Errorf("hypervisor = %q, want the image's", spec.Annotations[ociclient.HypervisorAnnotation])
	}
	if !reflect.DeepEqual(spec.Process.Args, []string{"sleep", "1"}) || spec.Process.Cwd != "/" || spec.Hostname != ctr.ID()[:12] {
		t.Errorf("process %v in %q on host %q, want sleep 1 in / on %s, the start of the container ID",
			spec.Process.Args, spec.Process.Cwd, spec.Hostname, ctr.ID()[:12])
	}
	// A run that names the host keeps the name.
	againSpec, err := again.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if againSpec.Hostname != "box" {
		t.Errorf("host of a run with --hostname box = %q, want box", againSpec.Hostname)
	}
	var paths []string
	foo := false
	for _, e := range spec.Process.Env {
		if strings.HasPrefix(e, "PATH=") {
			paths = append(paths, e)
		}
		foo = foo || e == "FOO=bar"
	}
	if !reflect.DeepEqual(paths, []string{"PATH=/custom"}) || !foo {
		t.Errorf("env = %v, want the run's PATH alone, and FOO", spec.Process.Env)
	}
	res := spec.Linux.Resources
	if res.Memory == nil || *res.Memory.Limit != 256<<20 || res.CPU == nil || *res.CPU.Quota != 2*cpuPeriod || *res.CPU.Period != cpuPeriod {
		t.Errorf("resources = %+v, want 256 MiB and 2 CPUs", res)
	}
}

// urunc starts the monitor without its own syscall filter, hvi with
// --no-sandbox, when the spec has no seccomp profile. The container must
// carry one, containerd's default, as nerdctl's does.
func TestNewContainerKeepsTheMonitorSandboxed(t *testing.T) {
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
	cfg := snapshotterRunConfig(t, "vm", "")
	cfg.Annotations[ociclient.HypervisorAnnotation] = "hvi"
	ctr, err := newSnapshotterContainer(ctx, t, c, image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sc := spec.Linux.Seccomp
	if sc == nil {
		t.Fatal("the spec has no linux.seccomp, so urunc would start hvi with --no-sandbox")
	}
	if sc.DefaultAction != runtimespec.ActErrno || len(sc.Syscalls) == 0 {
		t.Errorf("seccomp default action %q with %d syscall rules, want containerd's default profile: %s and its allow list",
			sc.DefaultAction, len(sc.Syscalls), runtimespec.ActErrno)
	}
}

// A task that cannot be created leaves no container, snapshot or log behind,
// so the name is free for the next run.
func TestCreateInstanceRemovesAContainerWhoseTaskFails(t *testing.T) {
	c := instancesClient(t)
	ctx := context.Background()
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	// urunc refuses a boot initrd without a boot kernel, and a daemon
	// without urunc's shim, such as CI's, cannot create the task at all, so
	// the task fails on either. A log and a file of the caller's left by an
	// earlier instance of the name are there too, and go.
	dir := t.TempDir()
	logFile := filepath.Join(dir, "vm.log")
	err = os.WriteFile(logFile, []byte("an earlier instance's console\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "vm.cmdline")
	err = os.WriteFile(record, []byte(`["/earlier/hvi"]`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = CreateInstance(ctx, c, image, RunConfig{
		Name: "vm",
		Args: []string{"true"},
		Annotations: map[string]string{
			ociclient.BootInitrdAnnotation:    "/nonexistent/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
			ociclient.HypervisorAnnotation:    "cloud-hypervisor",
		},
		LogFile: logFile,
		Files:   []string{record},
	})
	if err == nil {
		t.Fatal("CreateInstance started a task with a boot initrd and no kernel")
	}
	assertNoContainer(ctx, t, c, "vm")
	for _, f := range []string{logFile, record} {
		_, err = os.Stat(f)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: error = %v, want it removed", f, err)
		}
	}
	assertNoActiveSnapshot(ctx, t, c)
}

// eventLock is a Locker that records, in events, when it is taken and
// released.
type eventLock struct {
	events *[]string
	err    error
}

func (l eventLock) Lock() error {
	*l.events = append(*l.events, "lock")
	return l.err
}

func (l eventLock) Unlock() { *l.events = append(*l.events, "unlock") }

// The check of a started task runs with the caller's lock released, so a
// boot does not hold up every other run and removal in the namespace, and
// returns with it held again. A container gone by then was removed by
// someone else, and the paths of its files may be a new run's.
func TestCheckStartedReleasesTheLock(t *testing.T) {
	checkErr := errors.New("not a VM")
	for _, tc := range []struct {
		name     string
		check    error
		lockErr  error
		gone     bool
		existErr error
		want     kept
		wantErr  []string
	}{
		{name: "booted"},
		{name: "not a VM", check: checkErr, wantErr: []string{"not a VM"}},
		{name: "removed while it booted", gone: true, want: kept{instance: true, files: true},
			wantErr: []string{"removed while hull run checked"}},
		{name: "removed after a failed check", check: checkErr, gone: true, want: kept{instance: true, files: true},
			wantErr: []string{"not a VM", "removed while hull run checked"}},
		{name: "the lock not taken again", lockErr: errors.New("EBADF"), want: kept{files: true},
			wantErr: []string{"take the lock on vm again: EBADF"}},
		{name: "containerd does not answer", existErr: errors.New("ttrpc: closed"), want: kept{files: true},
			wantErr: []string{"ttrpc: closed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			cfg := RunConfig{
				Name: "vm",
				Lock: eventLock{events: &events, err: tc.lockErr},
				CheckStarted: func(context.Context, client.Task) error {
					events = append(events, "check")
					return tc.check
				},
			}
			exists := func(context.Context) (bool, error) {
				events = append(events, "exists")
				return !tc.gone, tc.existErr
			}
			got, err := checkStarted(context.Background(), cfg, nil, exists)
			wantEvents := []string{"unlock", "check", "lock", "exists"}
			if tc.lockErr != nil {
				wantEvents = wantEvents[:3]
			}
			if !slices.Equal(events, wantEvents) {
				t.Errorf("events = %q, want %q", events, wantEvents)
			}
			if got != tc.want {
				t.Errorf("kept = %+v, want %+v", got, tc.want)
			}
			if len(tc.wantErr) == 0 && err != nil {
				t.Errorf("error = %v, want none", err)
			}
			for _, w := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("error = %v, want it to contain %q", err, w)
				}
			}
		})
	}

	// Without a lock there is nothing to release, and nothing to ask.
	cfg := RunConfig{CheckStarted: func(context.Context, client.Task) error { return checkErr }}
	got, err := checkStarted(context.Background(), cfg, nil, func(context.Context) (bool, error) {
		t.Error("asked whether the container exists without a lock")
		return true, nil
	})
	if got != (kept{}) || !errors.Is(err, checkErr) {
		t.Errorf("no lock: kept = %+v, error = %v; want nothing kept and the check's error", got, err)
	}
}

func TestCheckBootsVM(t *testing.T) {
	unikernel := map[string]string{
		ociclient.UnikernelTypeAnnotation:   "unikraft",
		ociclient.HypervisorAnnotation:      "firecracker",
		ociclient.UnikernelBinaryAnnotation: "/unikernel/app",
	}
	err := checkBootsVM(unikernel)
	if err != nil {
		t.Errorf("a unikernel with its type, monitor and binary: %v", err)
	}
	// A boot kernel and initrd stand in for the binary, but not for the type
	// or the monitor, which a urunc that does not fill them in needs. urunc
	// rejects half a boot pair itself, so it never reaches runc.
	for _, boot := range []string{ociclient.BootKernelAnnotation, ociclient.BootInitrdAnnotation} {
		err = checkBootsVM(map[string]string{
			boot:                              "/boot/file",
			ociclient.UnikernelTypeAnnotation: "linux",
			ociclient.HypervisorAnnotation:    "cloud-hypervisor",
		})
		if err != nil {
			t.Errorf("%s with a type and a monitor: %v", boot, err)
		}
		err = checkBootsVM(map[string]string{boot: "/boot/file"})
		if !errors.Is(err, ErrNotVM) || !strings.Contains(err.Error(), ociclient.UnikernelTypeAnnotation) ||
			!strings.Contains(err.Error(), ociclient.HypervisorAnnotation) || strings.Contains(err.Error(), ociclient.UnikernelBinaryAnnotation) {
			t.Errorf("%s alone: error = %v, want ErrNotVM naming the type and the monitor, not the binary", boot, err)
		}
	}
	for _, drop := range []string{ociclient.UnikernelTypeAnnotation, ociclient.HypervisorAnnotation, ociclient.UnikernelBinaryAnnotation} {
		partial := make(map[string]string)
		for k, v := range unikernel {
			if k != drop {
				partial[k] = v
			}
		}
		err = checkBootsVM(partial)
		if !errors.Is(err, ErrNotVM) || !strings.Contains(err.Error(), drop) {
			t.Errorf("no %s: error = %v, want ErrNotVM naming it", drop, err)
		}
	}
	err = checkBootsVM(UruncAnnotations(nil, nil))
	if !errors.Is(err, ErrNotVM) {
		t.Errorf("no urunc annotations: error = %v, want ErrNotVM", err)
	}
}

func TestCheckCRIKeys(t *testing.T) {
	err := checkCRIKeys(UruncAnnotations(map[string]string{"org.example/note": "kept"}, nil))
	if err != nil {
		t.Errorf("no CRI keys: %v", err)
	}
	for _, name := range []string{"queue-proxy", "user-container", ""} {
		err = checkCRIKeys(map[string]string{criContainerName: name})
		if err == nil {
			t.Errorf("%s=%q: no error, want it refused", criContainerName, name)
		}
	}
}

// A run urunc would hand to runc is refused before a container exists.
func TestCreateInstanceRefusesWhatWouldNotBootAVM(t *testing.T) {
	c := instancesClient(t)
	ctx := context.Background()
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	err = CreateInstance(ctx, c, image, RunConfig{
		Name:        "vm",
		Args:        []string{"true"},
		Annotations: map[string]string{ociclient.UnikernelBinaryAnnotation: "/bin/sh"},
		LogFile:     filepath.Join(t.TempDir(), "vm.log"),
	})
	if !errors.Is(err, ErrNotVM) {
		t.Fatalf("CreateInstance of a binary with no type or monitor: error = %v, want ErrNotVM", err)
	}
	assertNoContainer(ctx, t, c, "vm")
}

func TestImageForRunPolicies(t *testing.T) {
	c := instancesClient(t)
	ctx := context.Background()
	_, err := ImageForRun(ctx, c, containerdtest.TaskImage, "never", runPlatform(t), "", nil)
	if err == nil || !strings.Contains(err.Error(), "--pull never") {
		t.Errorf("never, not pulled: error = %v, want a refusal", err)
	}
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatalf("missing: %v", err)
	}
	again, err := ImageForRun(ctx, c, containerdtest.TaskImage, "never", runPlatform(t), "", nil)
	if err != nil || again.Target().Digest != img.Target().Digest {
		t.Errorf("never, pulled: %v, %v; want the pulled image", again, err)
	}
}

// A ref pinned to a digest finds the image pulled by its tag, so --pull never
// runs it and missing does not fetch it again.
func TestImageForRunFindsADigestPulledByTag(t *testing.T) {
	c := instancesClient(t)
	ctx := context.Background()
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	pinned := containerdtest.TaskImage + "@" + img.Target().Digest.String()
	got, err := ImageForRun(ctx, c, pinned, "never", runPlatform(t), "", nil)
	if err != nil || got.Name() != img.Name() {
		t.Fatalf("never, %s: %v, %v; want the image pulled by its tag", pinned, got, err)
	}
	other := "ghcr.io/containerd/other@" + img.Target().Digest.String()
	_, err = ImageForRun(ctx, c, other, "never", runPlatform(t), "", nil)
	if err == nil {
		t.Errorf("never, %s: found an image of another repository", other)
	}
}

// An image pulled for another platform keeps an index that lists the host's
// manifest, without its content. --pull never refuses it, naming the
// platform, and missing pulls the host's.
func TestImageForRunWantsTheHostPlatform(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	host := runPlatform(t)
	other := ocispec.Platform{OS: "linux", Architecture: "s390x"}
	if host.Architecture == other.Architecture {
		other.Architecture = "riscv64"
	}
	cs := c.ContentStore()
	absent := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("the host's manifest, not pulled"),
		Size:      30,
		Platform:  &host,
	}
	index := containerdtest.WriteBlob(ctx, t, cs, ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{containerdtest.WriteImage(ctx, t, cs, other, nil, true), absent},
	})
	containerdtest.CreateImage(ctx, t, c, containerdtest.TaskImage, index)

	_, err := ImageForRun(ctx, c, containerdtest.TaskImage, "never", host, "", nil)
	if err == nil || !strings.Contains(err.Error(), "has not been pulled for "+platforms.Format(host)) {
		t.Errorf("never: error = %v, want a refusal naming %s", err, platforms.Format(host))
	}
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", host, "", nil)
	if err != nil {
		t.Fatalf("missing: %v", err)
	}
	_, err = LoadRunImage(ctx, img)
	if err != nil {
		t.Errorf("missing: the image pulled cannot be read for %s: %v", platforms.Format(host), err)
	}
}

// A name an instance holds is refused before anything is created: one
// labeled with it, or a container of that ID with no label, as ctr, nerdctl
// or an older hull creates.
func TestCreateInstanceRefusesANameInUse(t *testing.T) {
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
	labeledContainer(ctx, t, c, "web")
	plain, err := c.NewContainer(ctx, "db", client.WithSpec(&oci.Spec{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Delete(context.Background()) })
	for _, name := range []string{"web", "db"} {
		err = CreateInstance(ctx, c, image, RunConfig{
			Name: name,
			Args: []string{"true"},
			Annotations: map[string]string{
				ociclient.BootKernelAnnotation:    "/boot/kernel",
				ociclient.BootInitrdAnnotation:    "/boot/initrd",
				ociclient.UnikernelTypeAnnotation: "linux",
				ociclient.HypervisorAnnotation:    "cloud-hypervisor",
			},
			LogFile: filepath.Join(t.TempDir(), name+".log"),
		})
		if !errdefs.IsAlreadyExists(err) {
			t.Errorf("CreateInstance(%s): error = %v, want AlreadyExists", name, err)
		}
	}
	// A name hull's commands do not take is refused too.
	err = CreateInstance(ctx, c, image, RunConfig{Name: "-web", Args: []string{"true"}, LogFile: filepath.Join(t.TempDir(), "web.log")})
	if !errors.Is(err, store.ErrInvalidInstanceID) {
		t.Errorf("CreateInstance(-web): error = %v, want ErrInvalidInstanceID", err)
	}
	containers, err := c.Containers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 2 {
		t.Errorf("%d containers, want only the two that hold the names", len(containers))
	}
	assertNoActiveSnapshot(ctx, t, c)
}

// Two runs of one name that both pass the first check, as two under
// different locks can, do not both get an instance: a run that finds
// another container of its name after creating its own removes its own,
// and leaves the log at its path alone.
func TestCreateInstanceLosesARaceForTheName(t *testing.T) {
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
	var other client.Container
	afterCreate = func() { other = labeledContainer(ctx, t, c, "web") }
	t.Cleanup(func() { afterCreate = func() {} })
	logFile := filepath.Join(t.TempDir(), "web.log")
	err = os.WriteFile(logFile, []byte("an earlier instance's console\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = CreateInstance(ctx, c, image, RunConfig{
		Name: "web",
		Args: []string{"true"},
		Annotations: map[string]string{
			ociclient.BootKernelAnnotation:    "/boot/kernel",
			ociclient.BootInitrdAnnotation:    "/boot/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
			ociclient.HypervisorAnnotation:    "cloud-hypervisor",
		},
		LogFile: logFile,
	})
	if !errdefs.IsAlreadyExists(err) {
		t.Errorf("CreateInstance that loses the race: error = %v, want AlreadyExists", err)
	}
	got, err := LoadNamed(ctx, c, "web")
	if err != nil || got.ID() != other.ID() {
		t.Errorf("instance web = %v, %v; want the other run's container alone", got, err)
	}
	assertNoActiveSnapshot(ctx, t, c)
	log, err := os.ReadFile(logFile)
	if err != nil || string(log) != "an earlier instance's console\n" {
		t.Errorf("log = %q, %v; want it left alone", log, err)
	}

	// A container of the name's ID with no label, as another client
	// creates, holds the name too.
	afterCreate = func() {
		plain, err := c.NewContainer(ctx, "db", client.WithSpec(&oci.Spec{}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = plain.Delete(context.Background()) })
	}
	err = CreateInstance(ctx, c, image, RunConfig{
		Name:        "db",
		Args:        []string{"true"},
		Annotations: map[string]string{ociclient.BootKernelAnnotation: "/boot/kernel", ociclient.BootInitrdAnnotation: "/boot/initrd", ociclient.UnikernelTypeAnnotation: "linux", ociclient.HypervisorAnnotation: "cloud-hypervisor"},
		LogFile:     filepath.Join(t.TempDir(), "db.log"),
	})
	if !errdefs.IsAlreadyExists(err) {
		t.Errorf("CreateInstance that loses the race to an unlabeled container: error = %v, want AlreadyExists", err)
	}
	got, err = LoadNamed(ctx, c, "db")
	if err != nil || got.ID() != "db" {
		t.Errorf("instance db = %v, %v; want the unlabeled container alone", got, err)
	}
	assertNoActiveSnapshot(ctx, t, c)
}

// CreateInstance refuses a namespace too long for urunc's sockets before it
// asks the daemon anything, so the namespace need not exist.
func TestCreateInstanceRefusesALongNamespace(t *testing.T) {
	addr := containerdtest.DaemonAddress(t)
	c, err := Connect(context.Background(), addr, strings.Repeat("n", 58))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	err = CreateInstance(context.Background(), c, RunImage{}, RunConfig{Name: "web"})
	if err == nil || !strings.Contains(err.Error(), "at most 57") {
		t.Errorf("CreateInstance in a 58-character namespace: error = %v", err)
	}
}

func TestValidateRunNamespace(t *testing.T) {
	if maxNamespaceLen != 57 {
		t.Errorf("maxNamespaceLen = %d, want 57", maxNamespaceLen)
	}
	err := ValidateRunNamespace(strings.Repeat("n", 57))
	if err != nil {
		t.Errorf("a 57-character namespace: %v", err)
	}
	err = ValidateRunNamespace(strings.Repeat("n", 58))
	if err == nil {
		t.Error("a 58-character namespace was taken")
	}
}

// An instance's root filesystem is a snapshot in the snapshotter the run
// names, pulled and unpacked there for it, even in a namespace whose own
// default snapshotter does not exist, and hull rm deletes it from there.
func TestRunsSnapshotterHoldsTheInstance(t *testing.T) {
	privateFIFODir(t)
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	err := c.NamespaceService().SetLabel(ctx, c.DefaultNamespace(), defaults.DefaultSnapshotterNSLabel, "hull-test-nosuch")
	if err != nil {
		t.Fatal(err)
	}
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "native", nil)
	if err != nil {
		t.Fatal(err)
	}
	unpacked, err := img.IsUnpacked(ctx, "native")
	if err != nil || !unpacked {
		t.Errorf("unpacked into native by the pull = %v, %v; want true", unpacked, err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	cfg := snapshotterRunConfig(t, "vm", "native")
	ctr, err := newSnapshotterContainer(ctx, t, c, image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Snapshotter != "native" {
		t.Errorf("snapshotter = %q, want native", info.Snapshotter)
	}
	snapshots := c.SnapshotService("native")
	_, err = snapshots.Stat(ctx, ctr.ID())
	if err != nil {
		t.Errorf("snapshot %s in native: %v", ctr.ID(), err)
	}

	// A snapshotter the daemon has not loaded fails the run with its name,
	// before any container exists.
	_, err = newSnapshotterContainer(ctx, t, c, image, snapshotterRunConfig(t, "nosuch", "hull-test-nosuch"))
	if err == nil || !strings.Contains(err.Error(), "hull-test-nosuch") {
		t.Errorf("an unknown snapshotter: error = %v, want it named", err)
	}
	assertNoContainer(ctx, t, c, "nosuch")

	err = RemoveInstance(ctx, c, "vm", false, 5*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = snapshots.Stat(ctx, ctr.ID())
	if !errdefs.IsNotFound(err) {
		t.Errorf("snapshot %s in native after rm: error = %v, want it removed", ctr.ID(), err)
	}
}

// With no snapshotter named, an instance gets the one the namespace's label
// names.
func TestNamespacesSnapshotterHoldsTheInstance(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	err := c.NamespaceService().SetLabel(ctx, c.DefaultNamespace(), defaults.DefaultSnapshotterNSLabel, "native")
	if err != nil {
		t.Fatal(err)
	}
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := newSnapshotterContainer(ctx, t, c, image, snapshotterRunConfig(t, "vm", ""))
	if err != nil {
		t.Fatal(err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Snapshotter != "native" {
		t.Errorf("snapshotter = %q, want native, the namespace's", info.Snapshotter)
	}
	_, err = c.SnapshotService("native").Stat(ctx, ctr.ID())
	if err != nil {
		t.Errorf("snapshot %s in native: %v", ctr.ID(), err)
	}
}

func snapshotterRunConfig(t *testing.T, name, snapshotter string) RunConfig {
	return RunConfig{
		Name: name,
		Args: []string{"true"},
		Annotations: map[string]string{
			ociclient.BootKernelAnnotation:    "/boot/kernel",
			ociclient.BootInitrdAnnotation:    "/boot/initrd",
			ociclient.UnikernelTypeAnnotation: "linux",
			ociclient.HypervisorAnnotation:    "cloud-hypervisor",
		},
		LogFile:     filepath.Join(t.TempDir(), name+".log"),
		Snapshotter: snapshotter,
	}
}

// newSnapshotterContainer calls newContainer, and removes a container it
// should have refused to create when the test ends.
func newSnapshotterContainer(ctx context.Context, t *testing.T, c *client.Client, image RunImage, cfg RunConfig) (client.Container, error) {
	t.Helper()
	ctr, err := newContainer(ctx, c, image, cfg)
	if err == nil {
		t.Cleanup(func() { _ = ctr.Delete(context.Background(), client.WithSnapshotCleanup) })
	}
	return ctr, err
}

func TestCheckShares(t *testing.T) {
	boot := map[string]string{
		ociclient.HypervisorAnnotation: "cloud-hypervisor",
		ociclient.BootKernelAnnotation: "/boot/kernel",
		ociclient.BootInitrdAnnotation: "/boot/initrd",
	}
	own := map[string]string{
		ociclient.HypervisorAnnotation:      "qemu",
		ociclient.UnikernelBinaryAnnotation: "/unikernel",
		"com.urunc.unikernel.mountRootfs":   "true",
	}
	with := func(spec, extra map[string]string) map[string]string {
		spec = maps.Clone(spec)
		maps.Copy(spec, extra)
		return spec
	}
	for _, tc := range []struct {
		name        string
		spec        map[string]string
		snapshotter string
		want        string
	}{
		{"a container boot on overlayfs", boot, "overlayfs", ""},
		{"a container boot on devmapper", boot, "devmapper", ""},
		{"a container boot with only a kernel", with(boot, map[string]string{ociclient.BootInitrdAnnotation: ""}),
			"devmapper", ""},
		{"a container boot with only an initrd", with(boot, map[string]string{ociclient.BootKernelAnnotation: ""}),
			"devmapper", ""},
		{"a container boot on hvi", with(boot, map[string]string{ociclient.HypervisorAnnotation: "hvi"}), "devmapper", ""},
		{"no monitor", map[string]string{}, "overlayfs", ""},
		{"a container boot on firecracker", with(boot, map[string]string{ociclient.HypervisorAnnotation: "firecracker"}),
			"overlayfs", "the run's is firecracker"},
		{"an image's own kernel on hvt", with(own, map[string]string{ociclient.HypervisorAnnotation: "hvt"}), "overlayfs",
			"the run's is hvt"},
		{"an image's own kernel on overlayfs", own, "overlayfs", ""},
		{"an image's own kernel on devmapper", own, "devmapper",
			"needs the overlayfs snapshotter, and the run's is devmapper"},
		{"an image's own kernel without mountRootfs", with(own, map[string]string{"com.urunc.unikernel.mountRootfs": ""}),
			"overlayfs", `mountRootfs is ""`},
		{"an image's own kernel with mountRootfs false", with(own, map[string]string{"com.urunc.unikernel.mountRootfs": "false"}),
			"overlayfs", `mountRootfs is "false"`},
		{"an image's own kernel with mountRootfs unparsable", with(own, map[string]string{"com.urunc.unikernel.mountRootfs": "yes"}),
			"overlayfs", `mountRootfs is "yes"`},
		{"an initrd root", with(own, map[string]string{ociclient.InitrdAnnotation: "/initrd"}), "overlayfs", "initrd"},
		{"a block root", with(own, map[string]string{"com.urunc.unikernel.block": "/dev/vdb", "com.urunc.unikernel.blkMntPoint": "/"}),
			"overlayfs", "block device mounted at /"},
		{"a block elsewhere", with(own, map[string]string{"com.urunc.unikernel.block": "/dev/vdb", "com.urunc.unikernel.blkMntPoint": "/data"}),
			"overlayfs", ""},
	} {
		err := CheckShares(tc.spec, tc.snapshotter)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v, want the shares taken", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestResolveSnapshotterThroughDaemon(t *testing.T) {
	c := instancesClient(t)
	ctx := context.Background()
	got, err := ResolveSnapshotter(ctx, c, "devmapper")
	if err != nil || got != "devmapper" {
		t.Errorf("a named snapshotter: %q, %v; want devmapper", got, err)
	}
	got, err = ResolveSnapshotter(ctx, c, "")
	if err != nil || got != defaults.DefaultSnapshotter {
		t.Errorf("no label: %q, %v; want %s", got, err, defaults.DefaultSnapshotter)
	}
	err = c.NamespaceService().SetLabel(ctx, c.DefaultNamespace(), defaults.DefaultSnapshotterNSLabel, "native")
	if err != nil {
		t.Fatal(err)
	}
	got, err = ResolveSnapshotter(ctx, c, "")
	if err != nil || got != "native" {
		t.Errorf("the namespace's label: %q, %v; want native", got, err)
	}
}
