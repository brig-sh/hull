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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/bootassets"
	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

// The refusals come before hull dials containerd, so the address names no
// daemon.
func TestRunRefusesBeforeDialling(t *testing.T) {
	// A network configuration directory with no network in it.
	fakeBundles(t, filepath.Join(t.TempDir(), "none"))
	t.Setenv("NETCONFPATH", t.TempDir())
	control := listenGateway(t)
	gateway := []string{"--net", "shared", "--gateway-sock", control, "--gateway-cidr", "10.87.0.10/24", "busybox"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"busybox"}, "needs --detach"},
		{[]string{"-d", "--net", "shred", "busybox"}, `invalid --net "shred"`},
		{[]string{"-d", "--net", "shared", "busybox"}, "load CNI network bridge"},
		{[]string{"-d", "--pull", "sometimes", "busybox"}, `invalid --pull "sometimes"`},
		{[]string{"-d", "--hypervisor", "vz", "busybox"}, "--hypervisor vz: macOS only"},
		{[]string{"-d", "--hypervisor", "kvm", "busybox"}, "urunc has no such monitor"},
		{[]string{"-d", "--annotation", "novalue", "busybox"}, `invalid --annotation "novalue"`},
		{[]string{"-d", "--name", "../x", "busybox"}, "--name: invalid instance name"},
		// The log, <name>.log, would not fit in a file name.
		{[]string{"-d", "--name", strings.Repeat("a", 252), "busybox"}, "--name: invalid instance name"},
		{[]string{"-d", "--env-file", "/nonexistent/env", "busybox"}, "--env-file: open /nonexistent/env"},
		{[]string{"-d", "--shared-dir", "/nonexistent:/mnt", "busybox"}, "shared directory not found: /nonexistent"},
		{[]string{"-d", "--annotation", containerd.NetSocketAnnotation + "=/run/gw.sock.qemu", "busybox"},
			"--annotation " + containerd.NetSocketAnnotation + " is refused"},
		// urunc joins only hvi to a gateway, and a run that names its
		// monitor is refused before the pull.
		{append([]string{"-d", "--hypervisor", "cloud-hypervisor"}, gateway...),
			`--gateway-sock needs the hvi monitor on Linux, and the run's is "cloud-hypervisor"`},
		{append([]string{"-d", "--annotation", ociclient.HypervisorAnnotation + "=qemu"}, gateway...),
			`--gateway-sock needs the hvi monitor on Linux, and the run's is "qemu"`},
		{append([]string{"-d", "--net", "shared", "--gateway-sock", control, "--gateway-cidr", "10.87.0.0/24"}, "busybox"),
			"is the network or broadcast address"},
		{[]string{"-d", "--net", "shared", "--gateway-sock", "/nonexistent/gw.sock", "--gateway-cidr", "10.87.0.10/24", "busybox"},
			"no gateway listens for hvi at /nonexistent/gw.sock.qemu"},
		{[]string{"-d"}, "image reference required"},
		// Only hvi gives nested virtualization, on x86_64.
		{[]string{"-d", "--nested-virt", "--hypervisor", "cloud-hypervisor", "busybox"},
			"nested virtualization (--nested-virt or HULL_NESTED_VIRT=1) needs"},
		{[]string{"-d", "--nested-virt", "--annotation", ociclient.HypervisorAnnotation + "=firecracker", "busybox"},
			"nested virtualization (--nested-virt or HULL_NESTED_VIRT=1) needs"},
	} {
		app := newApp()
		app.Writer = &bytes.Buffer{}
		argv := append([]string{"hull", "--containerd-address", "/nonexistent.sock", "run"}, tc.args...)
		err := app.Run(context.Background(), argv)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run %v: error = %v, want %q", tc.args, err, tc.want)
		}
	}
	// HULL_NESTED_VIRT asks as the flag does, and a value that is not 1 or
	// 0 is refused.
	for env, want := range map[string]string{
		"1":   "nested virtualization (--nested-virt or HULL_NESTED_VIRT=1) needs",
		"yes": "HULL_NESTED_VIRT must be 1, 0 or unset",
	} {
		t.Setenv("HULL_NESTED_VIRT", env)
		app := newApp()
		app.Writer = &bytes.Buffer{}
		err := app.Run(context.Background(), []string{"hull", "--containerd-address", "/nonexistent.sock",
			"run", "-d", "--hypervisor", "cloud-hypervisor", "busybox"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("HULL_NESTED_VIRT=%s: error = %v, want %q", env, err, want)
		}
	}
	t.Setenv("HULL_NESTED_VIRT", "")
	// A namespace too long for urunc's sockets, before anything is pulled.
	app := newApp()
	app.Writer = &bytes.Buffer{}
	err := app.Run(context.Background(), []string{"hull", "--containerd-address", "/nonexistent.sock",
		"--namespace", strings.Repeat("n", 58), "run", "-d", "busybox"})
	if err == nil || !strings.Contains(err.Error(), "an instance can start only in one of at most 57") {
		t.Errorf("run in a 58-character namespace: error = %v", err)
	}
}

// privateLogDirs points the instance logs of the user running the test, root
// or not, at a directory of the test's own.
func privateLogDirs(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := rootLogDir
	rootLogDir = t.TempDir()
	t.Cleanup(func() { rootLogDir = old })
}

// A namespace or an id that is not a single path element gives no path,
// whatever the caller checked before.
func TestInstanceLogPathRefusesPathElements(t *testing.T) {
	for _, tc := range []struct{ namespace, id string }{
		{"../x", "vm"},
		{"a/b", "vm"},
		{"..", "vm"},
		{"", "vm"},
		{"ns", "../vm"},
		{"ns", "a/b"},
		{"ns", ""},
	} {
		got, err := instanceLogPath(tc.namespace, tc.id)
		if err == nil {
			t.Errorf("instanceLogPath(%q, %q) = %q, want an error", tc.namespace, tc.id, got)
		}
	}
}

func TestInstanceLogPath(t *testing.T) {
	if os.Geteuid() == 0 {
		old := rootLogDir
		rootLogDir = "/srv/log/hull"
		t.Cleanup(func() { rootLogDir = old })
		t.Setenv("XDG_STATE_HOME", "/srv/state")
		got, err := instanceLogPath("ns", "vm")
		if err != nil || got != "/srv/log/hull/ns/vm.log" {
			t.Errorf("as root: instanceLogPath = %q, %v; want it under rootLogDir, whatever XDG_STATE_HOME says", got, err)
		}
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		xdg  string
		want string
	}{
		{"", filepath.Join(home, ".local", "state", "hull", "ns", "vm.log")},
		{"relative/state", filepath.Join(home, ".local", "state", "hull", "ns", "vm.log")},
		{"/srv/state", "/srv/state/hull/ns/vm.log"},
	} {
		t.Setenv("XDG_STATE_HOME", tc.xdg)
		got, err := instanceLogPath("ns", "vm")
		if err != nil || got != tc.want {
			t.Errorf("XDG_STATE_HOME=%q: instanceLogPath = %q, %v; want %q", tc.xdg, got, err, tc.want)
		}
	}
}

func TestInstanceRecordReadsHullLabels(t *testing.T) {
	rec := instanceRecord(containerd.Instance{ID: "vm", Labels: map[string]string{
		containerd.LabelBackend:       "cloud-hypervisor",
		containerd.LabelImageDigest:   "sha256:abc",
		containerd.LabelLogFile:       "/logs/vm.log",
		containerd.LabelNetwork:       "gateway",
		containerd.LabelGatewaySocket: "/run/gw.sock",
	}})
	if rec.Backend != "cloud-hypervisor" || rec.ImageDigest != "sha256:abc" || rec.LogFile != "/logs/vm.log" ||
		rec.Network != "gateway" || rec.GatewaySocket != "/run/gw.sock" {
		t.Errorf("record = %+v, want the backend, digest, log file, network and gateway socket from the labels", rec)
	}
}

// noBundle stands in for a host with no runtime bundle installed.
func noBundle(t *testing.T) {
	t.Helper()
	old := bundleGuest
	bundleGuest = func() (string, string, bool, error) { return "", "", false, nil }
	t.Cleanup(func() { bundleGuest = old })
}

func TestGenericBootAssetsFetchNothing(t *testing.T) {
	noBundle(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("BRIG_BOOT_ASSETS", "")

	local := t.TempDir()
	t.Setenv("HULL_BOOT_ASSETS", local)
	_, _, err := genericBootAssets()
	if !errors.Is(err, bootassets.ErrNotPresent) {
		t.Errorf("empty HULL_BOOT_ASSETS: error = %v, want ErrNotPresent", err)
	}
	for _, name := range []string{bootassets.KernelName(), bootassets.InitrdName} {
		err = os.WriteFile(filepath.Join(local, name), []byte(name), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	kernel, initrd, err := genericBootAssets()
	if err != nil || kernel != filepath.Join(local, bootassets.KernelName()) || initrd != filepath.Join(local, bootassets.InitrdName) {
		t.Errorf("HULL_BOOT_ASSETS: %q, %q, %v; want the files in %s", kernel, initrd, err, local)
	}

	t.Setenv("HULL_BOOT_ASSETS", "")
	_, _, err = genericBootAssets()
	if err == nil || !strings.Contains(err.Error(), "does not fetch them") {
		t.Errorf("no bundle: error = %v, want a refusal that says the files are not fetched", err)
	}
	// A fallback to the published boot assets would fetch them here.
	_, err = os.Stat(filepath.Join(os.Getenv("HOME"), ".local", "share", "brig", "assets"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the boot asset directory: %v, want nothing fetched into it", err)
	}
}

// Nested virtualization is hvi's, on x86_64; a monitor not known yet passes
// until it is, and every other monitor is refused by name.
func TestCheckNestedVirt(t *testing.T) {
	for _, tc := range []struct {
		monitor, goarch, want string
	}{
		{monitor: "hvi", goarch: "amd64"},
		{monitor: "", goarch: "amd64"},
		{monitor: "cloud-hypervisor", goarch: "amd64", want: `needs the hvi monitor on Linux (got "cloud-hypervisor")`},
		{monitor: "qemu", goarch: "amd64", want: `needs the hvi monitor on Linux (got "qemu")`},
		{monitor: "firecracker", goarch: "amd64", want: `needs the hvi monitor on Linux (got "firecracker")`},
		{monitor: "hvi", goarch: "arm64", want: "needs an x86_64 host on Linux"},
		{monitor: "", goarch: "arm64", want: "needs an x86_64 host on Linux"},
	} {
		err := checkNestedVirt(tc.monitor, tc.goarch)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("checkNestedVirt(%q, %q) = %v, want %q", tc.monitor, tc.goarch, err, tc.want)
		}
	}
}

// A nested run that names no monitor boots on hvi, not on the default
// cloud-hypervisor; one the run or the image names is kept, for
// checkNestedVirt to judge.
func TestDefaultNestedVirtMonitor(t *testing.T) {
	annotations := map[string]string{}
	defaultNestedVirtMonitor(annotations, nil)
	if got := annotations[ociclient.HypervisorAnnotation]; got != "hvi" {
		t.Errorf("nothing named: monitor %q, want hvi", got)
	}
	annotations = map[string]string{ociclient.HypervisorAnnotation: "qemu"}
	defaultNestedVirtMonitor(annotations, nil)
	if got := annotations[ociclient.HypervisorAnnotation]; got != "qemu" {
		t.Errorf("run names qemu: monitor %q, want it kept", got)
	}
	annotations = map[string]string{}
	defaultNestedVirtMonitor(annotations, map[string]string{ociclient.HypervisorAnnotation: "firecracker"})
	if _, ok := annotations[ociclient.HypervisorAnnotation]; ok {
		t.Errorf("image names firecracker: annotations %v, want the image's monitor left to it", annotations)
	}
}

// A nested run boots the bundle's share/guest-nested pair, or the local build
// HULL_BOOT_ASSETS names, and never the regular bundle kernel, which has no
// KVM.
func TestNestedBootAssets(t *testing.T) {
	noBundle(t)
	old := bundleNestedGuest
	t.Cleanup(func() { bundleNestedGuest = old })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HULL_BOOT_ASSETS", "")

	bundleNestedGuest = func() (string, string, bool, error) { return "/n/bzImage", "/n/container-initrd", true, nil }
	kernel, initrd, err := nestedBootAssets()
	if err != nil || kernel != "/n/bzImage" || initrd != "/n/container-initrd" {
		t.Errorf("bundle with a nested guest: %q, %q, %v; want its files", kernel, initrd, err)
	}

	bundleNestedGuest = func() (string, string, bool, error) { return "", "", false, nil }
	bundleGuest = func() (string, string, bool, error) { return "/g/bzImage", "/g/container-initrd", true, nil }
	kernel, _, err = nestedBootAssets()
	if err == nil || !strings.Contains(err.Error(), "guest-nested") {
		t.Errorf("bundle with no nested guest: %q, %v; want a refusal that names guest-nested, not the regular kernel", kernel, err)
	}

	local := t.TempDir()
	t.Setenv("HULL_BOOT_ASSETS", local)
	for _, name := range []string{bootassets.KernelName(), bootassets.InitrdName} {
		err = os.WriteFile(filepath.Join(local, name), []byte(name), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	kernel, _, err = nestedBootAssets()
	if err != nil || kernel != filepath.Join(local, bootassets.KernelName()) {
		t.Errorf("HULL_BOOT_ASSETS: %q, %v; want the kernel in %s", kernel, err, local)
	}
}

func TestPlanBoot(t *testing.T) {
	generic := func() (string, string, error) { return "/guest/kernel", "/guest/initrd", nil }
	unikernel := map[string]string{
		ociclient.UnikernelTypeAnnotation:   "unikraft",
		ociclient.UnikernelBinaryAnnotation: "/unikernel/app",
		ociclient.HypervisorAnnotation:      "firecracker",
	}
	for _, tc := range []struct {
		name          string
		run, image    map[string]string
		noBootAssets  bool
		kernel        string
		backend       string
		hypervisorSet bool
		// unikernelType is the type planBoot sets on the run, if any.
		unikernelType string
	}{
		{name: "plain image", kernel: "/guest/kernel", backend: defaultHypervisor, hypervisorSet: true, unikernelType: "linux"},
		{name: "plain image on firecracker", run: map[string]string{ociclient.HypervisorAnnotation: "firecracker"},
			kernel: "/guest/kernel", backend: "firecracker", hypervisorSet: true, unikernelType: "linux"},
		{name: "image names its monitor", image: map[string]string{ociclient.HypervisorAnnotation: "firecracker"},
			kernel: "/guest/kernel", backend: "firecracker", unikernelType: "linux"},
		{name: "image names its type", image: map[string]string{ociclient.UnikernelTypeAnnotation: "freebsd"},
			kernel: "/guest/kernel", backend: defaultHypervisor, hypervisorSet: true},
		{name: "unikernel image", image: unikernel, backend: "firecracker"},
		{name: "unikernel named by the run", run: map[string]string{ociclient.UnikernelBinaryAnnotation: "/bin/app"}},
		{name: "run's own boot files", run: map[string]string{ociclient.BootKernelAnnotation: "/mine/kernel"},
			kernel: "/mine/kernel", backend: defaultHypervisor, hypervisorSet: true, unikernelType: "linux"},
		{name: "no boot assets", noBootAssets: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := make(map[string]string)
			for k, v := range tc.run {
				run[k] = v
			}
			backend, err := planBoot(run, tc.image, tc.noBootAssets, generic)
			if err != nil {
				t.Fatal(err)
			}
			if run[ociclient.BootKernelAnnotation] != tc.kernel {
				t.Errorf("boot kernel = %q, want %q", run[ociclient.BootKernelAnnotation], tc.kernel)
			}
			if backend != tc.backend {
				t.Errorf("backend = %q, want %q", backend, tc.backend)
			}
			_, set := run[ociclient.HypervisorAnnotation]
			if set != (tc.hypervisorSet || tc.run[ociclient.HypervisorAnnotation] != "") {
				t.Errorf("hypervisor annotation set = %v: %v", set, run)
			}
			if run[ociclient.UnikernelTypeAnnotation] != tc.unikernelType {
				t.Errorf("unikernel type = %q, want %q", run[ociclient.UnikernelTypeAnnotation], tc.unikernelType)
			}
		})
	}
	_, err := planBoot(map[string]string{}, nil, false, func() (string, string, error) {
		return "", "", errors.New("no files")
	})
	if err == nil || !strings.Contains(err.Error(), "no files") {
		t.Errorf("generic fails: error = %v, want it passed on", err)
	}
}

func TestCheckMonitor(t *testing.T) {
	for _, m := range containerd.Monitors {
		err := checkMonitor(m)
		if err != nil {
			t.Errorf("%s: %v", m, err)
		}
	}
}

// urunc refuses a relative boot path, so the run's are made absolute,
// whether --annotation or HULL_BOOT_ASSETS named them.
func TestAbsBootFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	annotations := map[string]string{
		ociclient.BootKernelAnnotation: "guest/kernel",
		ociclient.BootInitrdAnnotation: "/guest/initrd",
		ociclient.HypervisorAnnotation: "cloud-hypervisor",
	}
	err := absBootFiles(annotations)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		ociclient.BootKernelAnnotation: filepath.Join(dir, "guest", "kernel"),
		ociclient.BootInitrdAnnotation: "/guest/initrd",
		ociclient.HypervisorAnnotation: "cloud-hypervisor",
	}
	if !reflect.DeepEqual(annotations, want) {
		t.Errorf("annotations = %v, want %v", annotations, want)
	}
	none := map[string]string{}
	err = absBootFiles(none)
	if err != nil || len(none) != 0 {
		t.Errorf("no boot files: %v, %v; want none added", none, err)
	}
}

// A second holder of a namespace's log directory waits for the first.
func TestLockLogDir(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockLogDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	locked := make(chan func())
	go func() {
		second, err := lockLogDir(dir)
		if err != nil {
			t.Error(err)
			second = func() {}
		}
		locked <- second
	}()
	select {
	case second := <-locked:
		second()
		t.Fatal("a second lock was taken while the first was held")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case second := <-locked:
		second()
	case <-time.After(5 * time.Second):
		t.Fatal("the second lock was not taken once the first was released")
	}
	_, err = lockLogDir(filepath.Join(dir, "missing"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing directory: error = %v, want ErrNotExist", err)
	}
}

func TestVerifyBootFiles(t *testing.T) {
	err := verifyBootFiles("", "")
	if err != nil {
		t.Errorf("no boot files: %v", err)
	}
	err = verifyBootFiles("/boot/kernel", "")
	if err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Errorf("a kernel alone: error = %v, want the macOS refusal", err)
	}

	bundle := t.TempDir()
	kernel, initrd := filepath.Join(bundle, bootassets.KernelName()), filepath.Join(bundle, bootassets.InitrdName)
	var sums strings.Builder
	for _, path := range []string{kernel, initrd} {
		err = os.WriteFile(path, []byte(path), 0o644)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256([]byte(path)), filepath.Base(path))
	}
	err = os.WriteFile(filepath.Join(bundle, "SHA256SUMS"), []byte(sums.String()), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = verifyBootFiles(kernel, initrd)
	if err != nil {
		t.Errorf("a bundle's files: %v", err)
	}
	err = os.WriteFile(initrd, []byte("changed"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = verifyBootFiles(kernel, initrd)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("a bundle's changed initrd: error = %v, want a refusal", err)
	}
	// An initrd from elsewhere does not spare the bundle's kernel its check.
	elsewhere := filepath.Join(t.TempDir(), "initrd")
	err = os.WriteFile(elsewhere, []byte("initrd"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(kernel, []byte("changed"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = verifyBootFiles(kernel, elsewhere)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("a bundle's changed kernel beside an initrd from elsewhere: error = %v, want a refusal", err)
	}

	// Files with neither a bundle's SHA256SUMS nor a provenance record boot,
	// as on macOS, with a warning.
	local := t.TempDir()
	for _, name := range []string{"kernel", "initrd"} {
		err = os.WriteFile(filepath.Join(local, name), []byte(name), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	err = verifyBootFiles(filepath.Join(local, "kernel"), filepath.Join(local, "initrd"))
	if err != nil {
		t.Errorf("files with no record: %v, want them booted", err)
	}
}

// The refusals that need the image, and what run makes of CreateInstance's
// errors. None of these runs gets as far as a task, so the daemon needs no
// urunc.
func TestRunRefusalsAgainstDaemon(t *testing.T) {
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	ctx := containerdtest.Lease(context.Background(), t, f.c)
	boot := t.TempDir()
	for _, name := range []string{"kernel", "initrd"} {
		err := os.WriteFile(filepath.Join(boot, name), []byte(name), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	bootFiles := []string{
		"--annotation", ociclient.BootKernelAnnotation + "=" + filepath.Join(boot, "kernel"),
		"--annotation", ociclient.BootInitrdAnnotation + "=" + filepath.Join(boot, "initrd"),
	}
	run := func(args ...string) error {
		t.Helper()
		argv := append([]string{"run", "-d"}, args...)
		_, err := f.run(f.ns, append(argv, containerdtest.TaskImage)...)
		return err
	}

	err := run("--no-boot-assets")
	if !errors.Is(err, containerd.ErrNotVM) || !strings.Contains(err.Error(), "with --annotation") {
		t.Errorf("--no-boot-assets of a plain image: error = %v, want ErrNotVM and how to name a unikernel", err)
	}
	err = run(append([]string{"--pull", "never", "--annotation", ociclient.HypervisorAnnotation + "=vz"}, bootFiles...)...)
	if err == nil || !strings.Contains(err.Error(), ociclient.HypervisorAnnotation+"=vz: macOS only") {
		t.Errorf("vz named by an annotation: error = %v, want it refused", err)
	}
	// A share urunc would leave out of the guest is refused: on a monitor
	// that cannot share a directory, and for an image that boots its own
	// kernel from a snapshot that may be a disk.
	share := t.TempDir()
	err = run(append([]string{"--pull", "never", "--shared-dir", share + ":/mnt", "--hypervisor", "firecracker"}, bootFiles...)...)
	if err == nil || !strings.Contains(err.Error(), "and the run's is firecracker") {
		t.Errorf("a share on firecracker: error = %v, want it refused", err)
	}
	err = run("--pull", "never", "--no-boot-assets", "--shared-dir", share+":/mnt", "--snapshotter", "native",
		"--annotation", ociclient.UnikernelTypeAnnotation+"=linux",
		"--annotation", ociclient.HypervisorAnnotation+"=cloud-hypervisor",
		"--annotation", ociclient.UnikernelBinaryAnnotation+"=/unikernel",
		"--annotation", "com.urunc.unikernel.mountRootfs=true")
	if err == nil || !strings.Contains(err.Error(), "needs the overlayfs snapshotter, and the run's is native") {
		t.Errorf("a share for an image's own kernel on native: error = %v, want it refused", err)
	}
	err = run(append([]string{"--pull", "never", "--annotation", "io.kubernetes.cri.container-name=queue-proxy"}, bootFiles...)...)
	if err == nil || !strings.Contains(err.Error(), "io.kubernetes.cri.container-name is refused") {
		t.Errorf("a CRI container name: error = %v, want it refused", err)
	}

	// A container holds the name, as an instance's does, with its snapshot.
	snapshots := f.c.SnapshotService("")
	_, err = snapshots.Prepare(ctx, "held", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snapshots.Remove(ctx, "held") })
	held, err := f.c.NewContainer(ctx, "held", client.WithSpec(&oci.Spec{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Delete(context.Background()) })
	err = run(append([]string{"--pull", "never", "--name", "held"}, bootFiles...)...)
	if err == nil || err.Error() != "instance already exists: held" {
		t.Errorf("a name in use: error = %v, want instance already exists: held", err)
	}

	// A snapshot alone is no instance, and does not hold its key as a name:
	// the run's container and snapshot take an ID of their own. The run
	// gets past the name, and fails later or not, on the fake boot files.
	_, err = snapshots.Prepare(ctx, "leftover", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snapshots.Remove(ctx, "leftover") })
	err = run(append([]string{"--pull", "never", "--name", "leftover"}, bootFiles...)...)
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "leftover") })
	if errors.Is(err, store.ErrInstanceExists) {
		t.Errorf("a leftover snapshot: error = %v, want the name free", err)
	}
	_, err = snapshots.Stat(ctx, "leftover")
	if err != nil {
		t.Errorf("the leftover snapshot: %v, want it left alone", err)
	}
}

// runConfigOf runs `hull run -d` with args against f's daemon, and returns
// the configuration the run would create its instance with, creating none.
func runConfigOf(t *testing.T, f *instanceFixture, args ...string) containerd.RunConfig {
	t.Helper()
	var got containerd.RunConfig
	old := createInstance
	createInstance = func(_ context.Context, _ *client.Client, _ containerd.RunImage, cfg containerd.RunConfig) error {
		got = cfg
		return nil
	}
	t.Cleanup(func() { createInstance = old })
	argv := append([]string{"run", "-d", "--name", "vm"}, args...)
	_, err := f.run(f.ns, append(argv, containerdtest.TaskImage)...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// bootFileArgs returns the --annotation flags that boot a run on a kernel
// and initrd of the test's own, so it needs no bundle.
func bootFileArgs(t *testing.T) []string {
	t.Helper()
	boot := t.TempDir()
	for _, name := range []string{"kernel", "initrd"} {
		err := os.WriteFile(filepath.Join(boot, name), []byte(name), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	return []string{
		"--annotation", ociclient.BootKernelAnnotation + "=" + filepath.Join(boot, "kernel"),
		"--annotation", ociclient.BootInitrdAnnotation + "=" + filepath.Join(boot, "initrd"),
	}
}

func TestRunPassesTheSnapshotter(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	cfg := runConfigOf(t, f, append([]string{"--snapshotter", "native"}, bootFileArgs(t)...)...)
	if cfg.Snapshotter != "native" {
		t.Errorf("snapshotter = %q, want native", cfg.Snapshotter)
	}
	// The run pulled the image, into the snapshotter it named.
	img, err := f.c.GetImage(context.Background(), containerdtest.TaskImage)
	if err != nil {
		t.Fatal(err)
	}
	unpacked, err := img.IsUnpacked(context.Background(), "native")
	if err != nil || !unpacked {
		t.Errorf("unpacked into native = %v, %v; want true", unpacked, err)
	}
}

func TestRunPassesTheShares(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	dir := t.TempDir()
	cfg := runConfigOf(t, f, append([]string{"--shared-dir", dir + ":/workspace:ro"}, bootFileArgs(t)...)...)
	want := []specs.Mount{{Type: "bind", Source: dir, Destination: "/workspace", Options: []string{"rbind", "rprivate", "ro"}}}
	if !reflect.DeepEqual(cfg.Mounts, want) {
		t.Errorf("mounts = %+v, want %+v", cfg.Mounts, want)
	}
	if cfg.CheckStarted == nil {
		t.Error("a run on no gateway has no CheckStarted, so a shim that runs runc would go unnoticed")
	}
}

// A run on a gateway reaches CreateInstance with the gateway's annotations
// and a network of no hook, and boots a plain image on hvi, which joins a
// gateway, rather than on cloud-hypervisor, the default otherwise.
func TestRunPassesTheGateway(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	control := listenGateway(t)
	cfg := runConfigOf(t, f, append([]string{"--net", "shared", "--gateway-sock", control,
		"--gateway-cidr", "10.87.0.10/24"}, bootFileArgs(t)...)...)
	for k, want := range map[string]string{
		ociclient.HypervisorAnnotation:  "hvi",
		containerd.NetSocketAnnotation:  control + ".qemu",
		containerd.NetAddressAnnotation: "10.87.0.10/24",
		containerd.NetGatewayAnnotation: "10.87.0.1",
	} {
		if cfg.Annotations[k] != want {
			t.Errorf("%s = %q, want %q", k, cfg.Annotations[k], want)
		}
	}
	if cfg.Network == nil || cfg.Network.Mode != "gateway" || cfg.Network.GatewaySocket != control ||
		cfg.Network.Hook.Path != "" || string(cfg.Network.ResolvConf) != "nameserver 10.87.0.1\n" {
		t.Errorf("network = %+v, want mode gateway, its control socket, the gateway's resolver and no hook", cfg.Network)
	}
	if cfg.CheckStarted == nil {
		t.Error("no CheckStarted, so a urunc that ignores the gateway would go unnoticed")
	}
}

// hvi names a macOS backend and a urunc monitor both. On Linux it is the
// monitor, and reaches urunc as given, where vz is refused.
func TestRunPassesTheMonitor(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	cfg := runConfigOf(t, f, append([]string{"--hypervisor", "hvi"}, bootFileArgs(t)...)...)
	got := cfg.Annotations[ociclient.HypervisorAnnotation]
	if got != "hvi" {
		t.Errorf("monitor = %q, want hvi", got)
	}
}

// A run hands containerd.CreateInstance the lock on its log directory,
// held, so CreateInstance can release it while it checks the boot. Released,
// the directory is free for another run to lock.
func TestRunPassesItsLock(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	logFile, err := instanceLogPath(f.ns, "vm")
	if err != nil {
		t.Fatal(err)
	}
	old := createInstance
	t.Cleanup(func() { createInstance = old })
	ran := false
	createInstance = func(_ context.Context, _ *client.Client, _ containerd.RunImage, cfg containerd.RunConfig) error {
		ran = true
		lock, ok := cfg.Lock.(*logDirLock)
		if !ok || lock.unlock == nil || lock.dir != filepath.Dir(logFile) {
			t.Fatalf("lock = %#v, want the held lock of %s", cfg.Lock, filepath.Dir(logFile))
		}
		cfg.Lock.Unlock()
		unlock, err := lockLogDir(lock.dir)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		return cfg.Lock.Lock()
	}
	_, err = f.run(f.ns, append(append([]string{"run", "-d", "--name", "vm"}, bootFileArgs(t)...), containerdtest.TaskImage)...)
	if err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("hull run did not create the instance")
	}
}

// A variable set in an --env-file and again with --env reaches the instance
// once, with --env's value, and a comma is part of a path and of a value.
func TestRunPassesTheEnvironment(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	envFile := filepath.Join(t.TempDir(), "a,b.env")
	err := os.WriteFile(envFile, []byte("A=file\nB=file\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--env-file", envFile, "-e", "A=flag", "-e", "C=x,y"}
	cfg := runConfigOf(t, f, append(args, bootFileArgs(t)...)...)
	want := []string{"A=flag", "B=file", "C=x,y"}
	if !reflect.DeepEqual(cfg.Env, want) {
		t.Errorf("env = %q, want %q", cfg.Env, want)
	}
}

// startedStub is a started task as checkBooted asks of one. The rest of
// client.Task is left nil, since the check calls nothing else.
type startedStub struct {
	client.Task
	f *fakeTask
}

func (s startedStub) Pid() uint32 { return s.f.Pid() }

func (s startedStub) Status(ctx context.Context) (client.Status, error) { return s.f.Status(ctx) }

// A run records the monitor's arguments its check saw, for hull inspect,
// once its instance is created. It hands CreateInstance the record's path
// among its files, so the record an earlier instance of the name left goes
// once the name is this run's, and a task that ended before urunc started
// the monitor leaves none.
func TestRunRecordsTheMonitorsCmdLine(t *testing.T) {
	privateLogDirs(t)
	f := newInstanceFixture(t)
	logFile, err := instanceLogPath(f.ns, "vm")
	if err != nil {
		t.Fatal(err)
	}
	record, tmp := cmdLineFilesOf(logFile)
	oldCmdline, oldCreate := procCmdline, createInstance
	t.Cleanup(func() { procCmdline, createInstance = oldCmdline, oldCreate })
	var status client.ProcessStatus
	createInstance = func(ctx context.Context, _ *client.Client, _ containerd.RunImage, cfg containerd.RunConfig) error {
		if !slices.Contains(cfg.Files, record) || !slices.Contains(cfg.Files, tmp) {
			t.Errorf("files = %q, want %s and %s among them", cfg.Files, record, tmp)
		}
		// CreateInstance removes the files an earlier instance left.
		for _, f := range cfg.Files {
			_ = os.Remove(f)
		}
		return cfg.CheckStarted(ctx, startedStub{f: &fakeTask{statuses: []client.ProcessStatus{status}}})
	}
	run := func() {
		t.Helper()
		_, err := f.run(f.ns, append(append([]string{"run", "-d", "--name", "vm", "--hypervisor", "hvi"},
			bootFileArgs(t)...), containerdtest.TaskImage)...)
		if err != nil {
			t.Fatal(err)
		}
	}

	hvi := []string{"/opt/brig/bin/hvi", "boot", "--mem-mib", "768", "--cpus", "2"}
	procCmdline = func(uint32) ([]string, error) { return hvi, nil }
	status = client.Running
	run()
	got, err := readCmdLine(record)
	if err != nil || !slices.Equal(got, hvi) {
		t.Errorf("recorded %q, %v; want %q", got, err, hvi)
	}

	procCmdline = func(uint32) ([]string, error) { return nil, fs.ErrNotExist }
	status = client.Stopped
	run()
	_, err = os.Stat(record)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a task that ended before the monitor started: record %s: %v, want none", record, err)
	}
}
