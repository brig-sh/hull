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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/ociclient"
)

// A process instance's run passes once containerd reports its task running
// or already stopped, and fails when containerd cannot say or the task never
// leaves created.
func TestCheckProcessStarted(t *testing.T) {
	old := bootTimeout
	t.Cleanup(func() { bootTimeout = old })
	bootTimeout = 200 * time.Millisecond
	for _, tc := range []struct {
		name string
		task *fakeTask
		want string
	}{
		{"running", &fakeTask{statuses: []client.ProcessStatus{client.Created, client.Running}}, ""},
		{"stopped", &fakeTask{statuses: []client.ProcessStatus{client.Stopped}}, ""},
		{"status error", &fakeTask{err: errors.New("shim does not answer")}, "shim does not answer"},
		{"never running", &fakeTask{statuses: []client.ProcessStatus{client.Created}},
			"containerd did not report the task running within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := checkProcessStarted(context.Background(), tc.task)
			if args != nil {
				t.Errorf("args = %q, want none: a process instance has no monitor command line", args)
			}
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("error = %v, want none", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// A process run reaches CreateInstance with its isolation and no backend,
// and without the boot a microVM plans: no bundle is installed here, which
// would fail a microVM run of a plain image.
func TestRunProcessConfig(t *testing.T) {
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	cfg := runConfigOf(t, f, "--isolation", "process", "--annotation", "org.example/team=infra")
	if cfg.Isolation != isolation.Process || cfg.Backend != "" {
		t.Errorf("isolation %q, backend %q; want process and none", cfg.Isolation, cfg.Backend)
	}
	for k := range cfg.Annotations {
		if strings.HasPrefix(k, uruncAnnotationPrefix) {
			t.Errorf("annotation %s on a process run", k)
		}
	}
	if cfg.Annotations["org.example/team"] != "infra" {
		t.Errorf("annotations = %v, want the run's", cfg.Annotations)
	}
	if cfg.CheckStarted == nil || cfg.Network != nil {
		t.Errorf("CheckStarted set %v, network %+v; want a check and no network", cfg.CheckStarted != nil, cfg.Network)
	}
	if want := containerd.CallerOfRun(); cfg.Caller == nil || *cfg.Caller != want {
		t.Errorf("caller = %+v, want %+v", cfg.Caller, want)
	}
	if cfg.Init == nil || cfg.ExecHost != nil {
		t.Errorf("init %+v, exec host %+v; want an init and no exec host", cfg.Init, cfg.ExecHost)
	}
	if !cfg.Userns.On && cfg.Userns.Reason == "" {
		t.Errorf("userns = %+v, want a reason when it is off", cfg.Userns)
	}

	off := runConfigOf(t, f, "--isolation", "process", "--userns", "off", "--init", "none")
	if off.Init == nil || off.Init.Mode != containerd.InitNone || off.Init.Binary != "" ||
		off.Userns != (containerd.Userns{Reason: "--userns off"}) {
		t.Errorf("--userns off --init none: init %+v, userns %+v", off.Init, off.Userns)
	}

	// --init hull binds the hull initExecutable names.
	machine, ok := elfMachines[runtime.GOARCH]
	if ok {
		static := writeELF(t, t.TempDir(), machine, "", 0o755)
		oldExe := initExecutable
		initExecutable = func() (string, error) { return static, nil }
		t.Cleanup(func() { initExecutable = oldExe })
		hull := runConfigOf(t, f, "--isolation", "process", "--init", "hull")
		// The init reports through a FIFO the run makes in the log's
		// directory.
		if hull.Init == nil || hull.Init.Mode != containerd.InitHull || hull.Init.Binary != static ||
			hull.Init.StatusDir == "" || hull.Init.Status != "" {
			t.Errorf("--init hull: init %+v, want hull from %s with a status directory", hull.Init, static)
		}
	}
	// A microVM run of the same image still plans its boot, and fails on
	// the missing bundle, so the process run's pass is not a missed check.
	_, err := f.run(f.ns, "run", "-d", "--name", "vm2", containerdtest.TaskImage)
	if err == nil || !strings.Contains(err.Error(), "needs a generic kernel and initrd") {
		t.Errorf("microVM run with no bundle: error = %v, want the boot assets refused", err)
	}
}

// inspectOutput is what the tests read back from hull inspect.
type inspectOutput struct {
	ID          string             `json:"id"`
	ContainerID string             `json:"containerId"`
	Status      string             `json:"status"`
	CmdLine     []string           `json:"cmdLine"`
	Isolation   string             `json:"isolation"`
	Boundary    isolation.Boundary `json:"boundary"`
	Source      struct {
		Type   string `json:"type"`
		Digest string `json:"digest"`
	} `json:"source"`
}

// A process instance goes through every command against a daemon that runs
// runc: run, inspect, exec, logs, stop and rm.
func TestRunProcessThroughDaemon(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	ctx := context.Background()

	out, err := f.run(f.ns, "run", "-d", "--name", "proc", "--isolation", "process", "--userns", "off",
		"--init", "none", containerdtest.TaskImage, "--", "sh", "-c", "echo hello-process; exec sleep 30")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "proc") })
	if err != nil || out != "proc\n" {
		t.Fatalf("run = %q, %v; want the name", out, err)
	}

	out, err = f.run(f.ns, "inspect", "--json", "proc")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	var rec inspectOutput
	err = json.Unmarshal([]byte(out), &rec)
	if err != nil {
		t.Fatalf("inspect printed %q: %v", out, err)
	}
	if rec.ID != "proc" || rec.Isolation != isolation.Process || rec.Boundary.Type != "process" ||
		!rec.Boundary.SharedKernel || rec.Boundary.Note == "" {
		t.Errorf("inspect = %+v, want isolation process on a shared kernel", rec)
	}
	if len(rec.CmdLine) != 0 {
		t.Errorf("cmdLine = %q, want none for a process instance", rec.CmdLine)
	}
	if rec.Source.Type != "image" || rec.Source.Digest == "" {
		t.Errorf("source = %+v, want the image's digest", rec.Source)
	}
	ctr, err := f.c.LoadContainer(ctx, rec.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Runtime.Name != containerd.RuncRuntimeName {
		t.Errorf("runtime = %q, want %q", info.Runtime.Name, containerd.RuncRuntimeName)
	}

	_, _, err = f.runExec("", "proc", "--", "true")
	if err != nil {
		t.Errorf("exec true: %v, want status 0", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err = f.run(f.ns, "logs", "proc")
		if err == nil && strings.Contains(out, "hello-process") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("logs = %q, %v; want the process's output", out, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Without an init, sleep is the container's first process and ignores
	// SIGTERM, so it ends with the SIGKILL that follows a timeout of 0.
	out, err = f.run(f.ns, "stop", "-t", "0", "proc")
	if err != nil || out != "Instance proc stopped\n" {
		t.Errorf("stop = %q, %v", out, err)
	}
	out, err = f.run(f.ns, "rm", "proc")
	if err != nil || out != "Instance proc removed\n" {
		t.Errorf("rm = %q, %v", out, err)
	}

	t.Run("net shared", func(t *testing.T) {
		cfg, err := cniConfig()
		if err != nil {
			t.Skip(err)
		}
		found := false
		for _, dir := range cfg.PluginDirs {
			_, err = os.Stat(filepath.Join(dir, "bridge"))
			if err == nil {
				found = true
			}
		}
		if !found {
			t.Skipf("no CNI bridge plugin in %v", cfg.PluginDirs)
		}
		_, err = runNetwork(ctx, "shared", f.ns, "vm")
		if err != nil {
			t.Skip(err)
		}
		// A subtest, so the stub of createInstance runConfigOf leaves is
		// gone before the run below.
		t.Run("config", func(t *testing.T) {
			run := runConfigOf(t, f, "--isolation", "process", "--net", "shared")
			if run.Isolation != isolation.Process || run.Network == nil || run.Network.Mode != "shared" ||
				run.Network.Hook.Path == "" {
				t.Errorf("isolation %q, network %+v; want process on the shared network through its hook",
					run.Isolation, run.Network)
			}
		})

		// Started for real, the container's netns went through the CNI
		// hook: it has an interface besides lo, with an address.
		const name = "procnet"
		_, err = f.run(f.ns, "run", "-d", "--name", name, "--isolation", "process", "--userns", "off",
			"--init", "none", "--net", "shared", containerdtest.TaskImage, "sleep", "30")
		t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", name) })
		if err != nil {
			t.Fatalf("run --net shared: %v", err)
		}
		stdout, stderr, err := f.runExec("", name, "--", "sh", "-c",
			`for i in /sys/class/net/*; do n=${i##*/}; [ "$n" = lo ] || echo "if=$n"; done`)
		if err != nil {
			t.Fatalf("exec in the shared network: %v %s", err, stderr)
		}
		if !strings.Contains(stdout, "if=") {
			t.Errorf("the container has only lo on --net shared:\n%s", stdout)
		}
	})
}

// A container whose isolation label this hull does not know, as a newer
// hull could write, is refused by every command that acts on it, naming the
// instance and the value, and still listed by ps.
func TestRunProcessUnknownLabelRefused(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	ctx := context.Background()
	ctr, err := f.c.NewContainer(ctx, "ctr-odd", client.WithSpec(&oci.Spec{}),
		client.WithContainerLabels(map[string]string{
			containerd.LabelName:      "odd",
			containerd.LabelIsolation: "appcontainer",
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctr.Delete(ctx) })

	want := `instance odd: unknown isolation "appcontainer"`
	for _, argv := range [][]string{
		{"inspect", "odd"},
		{"stop", "odd"},
		{"rm", "odd"},
		{"rm", "--force", "odd"},
		{"logs", "odd"},
	} {
		_, err := f.run(f.ns, argv...)
		if err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, isolation.ErrUnknown) {
			t.Errorf("%v: error = %v, want %q", argv, err, want)
		}
	}
	_, _, err = f.runExec("", "odd", "--", "true")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("exec: error = %v, want %q", err, want)
	}

	table, err := f.run(f.ns, "ps")
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	row := psRow(table, "odd")
	if len(row) == 0 || row[len(row)-1] != "appcontainer" {
		t.Errorf("ps row for odd = %q, want it listed with ISOLATION appcontainer", row)
	}
	// The refusals left it in place.
	_, err = f.c.LoadContainer(ctx, "ctr-odd")
	if err != nil {
		t.Errorf("the container after the refusals: %v, want it kept", err)
	}
}

// stubCaller makes a process run see caller as the one who ran hull.
func stubCaller(t *testing.T, caller containerd.Caller) {
	t.Helper()
	old := callerOfRun
	t.Cleanup(func() { callerOfRun = old })
	callerOfRun = func() containerd.Caller { return caller }
}

// A process instance with shares, against a daemon that runs runc. It runs
// as the caller, the user sudo ran the test for or a stand-in for one, with
// no capabilities: a file it writes in the read-write share is the caller's
// on the host; it cannot write the read-only share, nor a mount below it;
// and hull exec will not run a command in it as root. Root's run of the same
// image with a share is refused before anything is created.
func TestRunProcessSharesThroughDaemon(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("binding a share and making a file another user's needs root")
	}
	privateFIFODir(t)
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)

	caller := containerd.CallerOfRun()
	if caller.UID == 0 {
		caller = containerd.Caller{UID: 4321, GID: 4321}
		stubCaller(t, caller)
	}
	t.Logf("the instance runs as %d:%d", caller.UID, caller.GID)
	rw := t.TempDir()
	ro := t.TempDir()
	below := filepath.Join(ro, "below")
	for _, dir := range []string{rw, ro} {
		err := os.Chown(dir, int(caller.UID), int(caller.GID))
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.Mkdir(below, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	// A mount below the read-only share, which a plain ro bind would leave
	// writable. The caller owns all of it, so only the mount stops a write.
	err = unix.Mount("tmpfs", below, "tmpfs", 0, fmt.Sprintf("uid=%d,gid=%d,mode=0755", caller.UID, caller.GID))
	if err != nil {
		t.Skipf("mount a tmpfs below the read-only share: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(below, unix.MNT_DETACH) })
	err = os.WriteFile(filepath.Join(ro, "kept"), []byte("kept"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chown(filepath.Join(ro, "kept"), int(caller.UID), int(caller.GID))
	if err != nil {
		t.Fatal(err)
	}

	_, err = f.run(f.ns, "run", "-d", "--name", "shares", "--isolation", "process", "--userns", "off", "--init", "none",
		"--shared-dir", rw+":/work", "--shared-dir", ro+":/ro:ro", containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "shares") })
	if err != nil {
		t.Fatalf("run with shares: %v", err)
	}

	stdout, stderr, err := f.runExec("", "shares", "--", "sh", "-c",
		`id -u; id -g; grep -E '^Cap(Inh|Prm|Eff|Bnd|Amb):' /proc/self/status; echo made > /work/made`)
	if err != nil {
		t.Fatalf("exec in the instance: %v\n%s%s", err, stdout, stderr)
	}
	want := fmt.Sprintf("%d\n%d\n", caller.UID, caller.GID)
	if !strings.HasPrefix(stdout, want) {
		t.Errorf("id printed %q, want %q first", stdout, want)
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n")[2:] {
		if !strings.HasSuffix(line, "0000000000000000") {
			t.Errorf("capability set %q, want none", line)
		}
	}
	var st unix.Stat_t
	err = unix.Stat(filepath.Join(rw, "made"), &st)
	if err != nil {
		t.Fatalf("the file the instance wrote in the share: %v", err)
	}
	if st.Uid != caller.UID || st.Gid != caller.GID {
		t.Errorf("the file the instance wrote is %d:%d on the host, want %d:%d", st.Uid, st.Gid, caller.UID, caller.GID)
	}

	for _, path := range []string{"/ro/new", "/ro/kept", "/ro/below/new"} {
		stdout, stderr, err = f.runExec("", "shares", "--", "sh", "-c", "echo x > "+path)
		if err == nil || !strings.Contains(stderr, "Read-only file system") {
			t.Errorf("write %s: %v, %q%q; want it refused as read-only", path, err, stdout, stderr)
		}
	}
	stdout, _, err = f.runExec("", "shares", "--", "cat", "/ro/kept")
	if err != nil || stdout != "kept" {
		t.Errorf("read the read-only share: %q, %v", stdout, err)
	}

	_, _, err = f.runExec("", "--user", "0", "shares", "--", "true")
	if err == nil || !errors.Is(err, containerd.ErrExecAsRoot) {
		t.Errorf("exec --user 0: %v, want it refused", err)
	}
	_, _, err = f.runExec("", "--user", "root", "shares", "--", "touch", "/work/root")
	if err == nil {
		t.Error("exec --user root ran")
	}
	if _, err := os.Stat(filepath.Join(rw, "root")); err == nil {
		t.Error("exec --user root wrote in the share")
	}

	// Root's run, as hull outside sudo makes it, gets no share.
	stubCaller(t, containerd.Caller{})
	_, err = f.run(f.ns, "run", "-d", "--name", "rootshares", "--isolation", "process", "--userns", "off",
		"--init", "none", "--shared-dir", rw+":/work", containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "rootshares") })
	if err == nil || !errors.Is(err, containerd.ErrShareAsRoot) {
		t.Errorf("root's run with a share: %v, want it refused", err)
	}
	_, err = f.run(f.ns, "inspect", "rootshares")
	if err == nil {
		t.Error("root's refused run left an instance")
	}
}

// The prefix the run refuses is the one every urunc key the run knows
// starts with, so none slips past it.
func TestUruncAnnotationPrefixCoversTheKeys(t *testing.T) {
	for _, k := range []string{
		ociclient.UnikernelTypeAnnotation, ociclient.HypervisorAnnotation, ociclient.CmdlineAnnotation,
		ociclient.UnikernelBinaryAnnotation, ociclient.InitrdAnnotation, ociclient.BootKernelAnnotation,
		ociclient.BootInitrdAnnotation, containerd.NetSocketAnnotation, containerd.NetAddressAnnotation,
		containerd.NetGatewayAnnotation,
	} {
		if !strings.HasPrefix(k, uruncAnnotationPrefix) {
			t.Errorf("%s does not start with %s", k, uruncAnnotationPrefix)
		}
	}
}
