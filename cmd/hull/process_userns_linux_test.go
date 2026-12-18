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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// requireUserns returns the user namespace a process run of the caller gets
// on this host and f's daemon, with binds as its shares, or skips the test
// with the reason there is none.
func requireUserns(t *testing.T, f *instanceFixture, binds ...string) containerd.Userns {
	t.Helper()
	u := containerd.ProbeUserns(callerOfRun(), binds)
	u = containerd.CheckUsernsDaemon(context.Background(), f.c, "", u)
	if !u.On {
		skipLive(t, "no user namespace for a process run here: %s", u.Reason)
	}
	return u
}

// wantUIDMap checks that uidMap, a /proc/<pid>/uid_map, maps container ids
// 0 to 65535 to the start of u's subordinate uid range.
func wantUIDMap(t *testing.T, uidMap string, u containerd.Userns) {
	t.Helper()
	fields := strings.Fields(uidMap)
	want := []string{"0", fmt.Sprint(u.SubUID.Start), fmt.Sprint(containerd.UsernsSize)}
	if len(fields) != 3 || fields[0] != want[0] || fields[1] != want[1] || fields[2] != want[2] {
		t.Errorf("uid_map = %q, want %q", uidMap, strings.Join(want, " "))
	}
}

// Inside a user namespace the image's root is uid 0, and the uid map puts
// it at the start of the invoking user's subordinate range.
func TestRunProcessUsernsIdentity(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	u := requireUserns(t, f)

	_, err := f.run(f.ns, "run", "-d", "--name", "ns", "--isolation", "process", "--userns", "on", "--init", "none",
		containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "ns") })
	if err != nil {
		t.Fatalf("run --userns on: %v", err)
	}
	stdout, stderr, err := f.runExec("", "ns", "--", "sh", "-c", "id -u; cat /proc/self/uid_map")
	if err != nil {
		t.Fatalf("exec: %v\n%s%s", err, stdout, stderr)
	}
	lines := strings.SplitN(stdout, "\n", 2)
	if lines[0] != "0" {
		t.Errorf("id -u = %q, want 0", lines[0])
	}
	if len(lines) == 2 {
		wantUIDMap(t, lines[1], u)
	}
	t.Logf("id -u and uid_map in the instance:\n%s", stdout)
}

// A share in a user namespace is id-mapped: a file the image's root writes
// lands as the invoking user's on the host. Root in the namespace cannot
// write a :ro share, nor a share of a directory that root owns on the host.
func TestRunProcessUsernsShares(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	caller := callerOfRun()
	rw, ro := t.TempDir(), t.TempDir()
	var rootOwned string
	if os.Geteuid() == 0 {
		rootOwned = t.TempDir()
		err := os.Chmod(rootOwned, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{rw, ro} {
			err := os.Chown(dir, int(caller.UID), int(caller.GID))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	err := os.WriteFile(filepath.Join(ro, "kept"), []byte("kept"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chown(filepath.Join(ro, "kept"), int(caller.UID), int(caller.GID))
	if err != nil && os.Geteuid() == 0 {
		t.Fatal(err)
	}
	binds := []string{rw, ro}
	args := []string{"--shared-dir", rw + ":/work", "--shared-dir", ro + ":/ro:ro"}
	if rootOwned != "" {
		binds = append(binds, rootOwned)
		args = append(args, "--shared-dir", rootOwned+":/rootowned")
	}
	requireUserns(t, f, binds...)

	argv := append([]string{"run", "-d", "--name", "nsshares", "--isolation", "process", "--userns", "on",
		"--init", "none"}, args...)
	_, err = f.run(f.ns, append(argv, containerdtest.TaskImage, "sleep", "60")...)
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "nsshares") })
	if err != nil {
		t.Fatalf("run with shares: %v", err)
	}

	stdout, stderr, err := f.runExec("", "nsshares", "--", "sh", "-c", "id -u; echo made > /work/made")
	if err != nil || stdout != "0\n" {
		t.Fatalf("exec as the image's root: %q, %v\n%s", stdout, err, stderr)
	}
	var st unix.Stat_t
	err = unix.Stat(filepath.Join(rw, "made"), &st)
	if err != nil {
		t.Fatalf("the file the instance wrote in the share: %v", err)
	}
	if st.Uid != caller.UID || st.Gid != caller.GID {
		t.Errorf("the file the instance's root wrote is %d:%d on the host, want the invoking user's %d:%d",
			st.Uid, st.Gid, caller.UID, caller.GID)
	}
	t.Logf("a file root wrote in the share is %d:%d on the host", st.Uid, st.Gid)

	for _, path := range []string{"/ro/new", "/ro/kept"} {
		stdout, stderr, err = f.runExec("", "nsshares", "--", "sh", "-c", "echo x > "+path)
		if err == nil || !strings.Contains(stderr, "Read-only file system") {
			t.Errorf("write %s as root: %v, %q%q; want it refused as read-only", path, err, stdout, stderr)
		} else {
			t.Logf("write %s as root: refused: %s", path, strings.TrimSpace(stderr))
		}
	}
	stdout, _, err = f.runExec("", "nsshares", "--", "cat", "/ro/kept")
	if err != nil || stdout != "kept" {
		t.Errorf("read the read-only share: %q, %v", stdout, err)
	}
	if rootOwned == "" {
		t.Log("not root: no share of a directory root owns")
		return
	}
	stdout, stderr, err = f.runExec("", "nsshares", "--", "sh", "-c", "echo x > /rootowned/new")
	if err == nil {
		t.Errorf("write a share root owns as the namespace's root: %q, want it refused", stdout)
	} else {
		t.Logf("write a share root owns as the namespace's root: refused: %s", strings.TrimSpace(stderr))
	}
	if _, err := os.Stat(filepath.Join(rootOwned, "new")); err == nil {
		t.Error("the namespace's root wrote in a directory root owns on the host")
	}
}

// hull exec --user root runs in a user namespace, where root is a
// subordinate id. Without one, an instance with a share runs no command as
// root.
func TestRunProcessUsernsExecRoot(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	share := t.TempDir()

	t.Run("userns off", func(t *testing.T) {
		if callerOfRun().UID == 0 {
			stubCaller(t, containerd.Caller{UID: 4321, GID: 4321})
		}
		_, err := f.run(f.ns, "run", "-d", "--name", "offroot", "--isolation", "process", "--userns", "off",
			"--init", "none", "--shared-dir", share+":/work", containerdtest.TaskImage, "sleep", "60")
		t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "offroot") })
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		_, _, err = f.runExec("", "--user", "root", "offroot", "--", "true")
		if !errors.Is(err, containerd.ErrExecAsRoot) {
			t.Errorf("exec --user root with --userns off and a share: %v, want ErrExecAsRoot", err)
		} else {
			t.Logf("exec --user root with --userns off and a share: refused: %v", err)
		}
	})

	t.Run("userns on", func(t *testing.T) {
		requireUserns(t, f, share)
		_, err := f.run(f.ns, "run", "-d", "--name", "onroot", "--isolation", "process", "--userns", "on",
			"--init", "none", "--shared-dir", share+":/work", containerdtest.TaskImage, "sleep", "60")
		t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "onroot") })
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		stdout, stderr, err := f.runExec("", "--user", "root", "onroot", "--", "id", "-u")
		if err != nil || stdout != "0\n" {
			t.Errorf("exec --user root under userns: %q, %v %s; want 0", stdout, err, stderr)
		} else {
			t.Log("exec --user root under userns: id -u = 0")
		}
	})
}

// --userns on refuses a caller with no subordinate range, before anything
// is dialled or created.
func TestRunProcessUsernsOnRefused(t *testing.T) {
	stubCaller(t, containerd.Caller{UID: 4321, GID: 4321})
	app := newApp()
	app.Writer = &bytes.Buffer{}
	err := app.Run(context.Background(), []string{"hull", "--containerd-address", "/nonexistent.sock", "run", "-d",
		"--isolation", "process", "--userns", "on", containerdtest.TaskImage, "sleep", "60"})
	if !errors.Is(err, containerd.ErrUsernsUnavailable) || !strings.Contains(err.Error(), "--userns on") {
		t.Fatalf("run --userns on as uid 4321: %v, want ErrUsernsUnavailable", err)
	}
	t.Logf("run --userns on as uid 4321: refused: %v", err)
}

// inspect says whether a process instance runs in a user namespace, and why
// not when it does not. --userns auto says so on stderr too.
func TestRunProcessUsernsInspect(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	u := containerd.CheckUsernsDaemon(context.Background(), f.c, "", containerd.ProbeUserns(callerOfRun(), nil))

	_, stderr, err := f.runStderr(f.ns, "run", "-d", "--name", "auto", "--isolation", "process", "--init", "none",
		containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "auto") })
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	rec := inspectProc(t, f, "auto")
	notice := "notice: instance auto runs without a user namespace: " + u.Reason
	switch {
	case u.On && (rec.Userns != "on" || rec.UsernsFallback != ""):
		t.Errorf("inspect: userns %q, fallback %q; want on", rec.Userns, rec.UsernsFallback)
	case !u.On && (rec.Userns != "off" || rec.UsernsFallback != u.Reason):
		t.Errorf("inspect: userns %q, fallback %q; want off for %q", rec.Userns, rec.UsernsFallback, u.Reason)
	case !u.On && !strings.Contains(stderr, notice):
		t.Errorf("stderr = %q, want %q", stderr, notice)
	case u.On && strings.Contains(stderr, "notice"):
		t.Errorf("stderr = %q, want no notice", stderr)
	}
	t.Logf("--userns auto: userns %q, fallback %q", rec.Userns, rec.UsernsFallback)

	_, stderr, err = f.runStderr(f.ns, "run", "-d", "--name", "off", "--isolation", "process", "--userns", "off",
		"--init", "none", containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "off") })
	if err != nil {
		t.Fatalf("run --userns off: %v", err)
	}
	rec = inspectProc(t, f, "off")
	if rec.Userns != "off" || rec.UsernsFallback != "--userns off" || strings.Contains(stderr, "notice") {
		t.Errorf("--userns off: userns %q, fallback %q, stderr %q", rec.Userns, rec.UsernsFallback, stderr)
	}
}

// The tap path joins a process instance in a user namespace to the
// gateway: the OCI hook runs in the runtime's namespaces, and the tap it
// makes lands in the instance's network namespace, which the user
// namespace owns. The gateway's DNS answers from inside.
func TestRunProcessUsernsOnGateway(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating a tap in the container's network namespace needs root")
	}
	privateFIFODir(t)
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	u := requireUserns(t, f)
	const zoneName, zoneAddr = "db.hull-test.internal", "10.99.0.7"
	sock, awaitMembers := startTestGateway(t, "--host", zoneName+"="+zoneAddr)
	awaitMembers(0, 5*time.Second)

	_, err := f.run(f.ns, "run", "-d", "--name", "nsgw", "--isolation", "process", "--userns", "on", "--init", "none",
		"--net", "shared", "--gateway-sock", sock, "--gateway-cidr", "10.87.0.10/24",
		containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "nsgw") })
	if err != nil {
		t.Fatalf("run --userns on on the gateway: %v", err)
	}
	members := awaitMembers(1, 10*time.Second)
	if members[0].Transport != "tap" {
		t.Errorf("member = %+v, want a tap", members[0])
	}
	stdout, stderr, err := f.runExec("", "nsgw", "--", "cat", "/proc/self/uid_map")
	if err != nil {
		t.Fatalf("exec: %v %s", err, stderr)
	}
	wantUIDMap(t, stdout, u)
	stdout, stderr, err = f.runExec("", "nsgw", "--", "nslookup", zoneName, "10.87.0.1")
	if err != nil || !strings.Contains(stdout, zoneAddr) {
		t.Errorf("nslookup %s through the gateway: %v\n%s%s; want %s", zoneName, err, stdout, stderr, zoneAddr)
	}
	t.Logf("nslookup %s 10.87.0.1 in the instance:\n%s", zoneName, stdout)

	_, err = f.run(f.ns, "rm", "--force", "nsgw")
	if err != nil {
		t.Fatalf("rm --force: %v", err)
	}
	awaitMembers(0, 5*time.Second)
}

// requireBridge skips the test when the CNI network bridge cannot attach an
// instance here.
func requireBridge(t *testing.T, f *instanceFixture) {
	t.Helper()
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
	_, err = runNetwork(context.Background(), "shared", f.ns, "vm")
	if err != nil {
		t.Skip(err)
	}
}

// A process instance in a user namespace takes the CNI network too.
func TestRunProcessUsernsCNI(t *testing.T) {
	privateFIFODir(t)
	privateLogDirs(t)
	f := newInstanceFixture(t)
	requireBridge(t, f)
	u := requireUserns(t, f)

	_, err := f.run(f.ns, "run", "-d", "--name", "nscni", "--isolation", "process", "--userns", "on", "--init", "none",
		"--net", "shared", containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "nscni") })
	if err != nil {
		t.Fatalf("run --userns on --net shared: %v", err)
	}
	stdout, stderr, err := f.runExec("", "nscni", "--", "sh", "-c",
		`cat /proc/self/uid_map; for i in /sys/class/net/*; do n=${i##*/}; [ "$n" = lo ] || echo "if=$n"; done`)
	if err != nil {
		t.Fatalf("exec: %v %s", err, stderr)
	}
	first, _, _ := strings.Cut(stdout, "\n")
	wantUIDMap(t, first, u)
	if !strings.Contains(stdout, "if=") {
		t.Errorf("the instance has only lo on --net shared:\n%s", stdout)
	}
}
