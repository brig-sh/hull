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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/internal/isolation"
)

// usernsLive is a daemon and a host that run a process instance in a user
// namespace, for the invoking user.
type usernsLive struct {
	c      *client.Client
	image  RunImage
	caller Caller
	userns Userns
	dir    string
}

// newUsernsLive connects to the test daemon, and skips with the probe's
// reason when the host or the daemon cannot map a user namespace with a
// share in dir, a new directory the invoking user owns.
func newUsernsLive(t *testing.T) *usernsLive {
	t.Helper()
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	caller := CallerOfRun()
	dir := t.TempDir()
	u := CheckUsernsDaemon(ctx, c, "", ProbeUserns(caller, []string{dir}))
	if !u.On {
		t.Skip("no user namespace: " + u.Reason)
	}
	img, err := ImageForRun(ctx, c, containerdtest.TaskImage, "missing", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	return &usernsLive{c: c, image: image, caller: caller, userns: u, dir: dir}
}

// The runc version comes from the daemon's runc shim, which runs runc
// features; a runc that answers features is 1.1 or later.
func TestDaemonRuncVersionLive(t *testing.T) {
	c := instancesClient(t)
	v, err := daemonRuncVersion(context.Background(), c)
	if err != nil {
		t.Fatalf("daemonRuncVersion: %v", err)
	}
	pv, ok := parseVersion(v)
	if !ok || versionLess(pv, [3]int{1, 1, 0}) {
		t.Fatalf("the daemon's runc is %q, want 1.1 or later", v)
	}
	t.Logf("the daemon runs runc %s", v)
}

// share returns a new directory under l.dir, owned by uid and gid with mode
// perm, bound at dest with mode, ro or rw.
func (l *usernsLive) share(t *testing.T, name, dest, mode string, uid, gid uint32, perm os.FileMode) (string, specs.Mount) {
	t.Helper()
	dir := filepath.Join(l.dir, name)
	err := os.Mkdir(dir, perm)
	if err == nil {
		err = os.Chmod(dir, perm)
	}
	if err == nil {
		err = os.Chown(dir, int(uid), int(gid))
	}
	if err != nil {
		t.Fatal(err)
	}
	return dir, specs.Mount{Type: "bind", Source: dir, Destination: dest,
		Options: []string{"rbind", "rprivate", mode}}
}

// start creates and starts the process instance name in the user
// namespace, running args with mounts, and removes it when the test ends.
func (l *usernsLive) start(t *testing.T, name string, mounts []specs.Mount, args ...string) (client.Task, string) {
	t.Helper()
	ctx := context.Background()
	logFile := filepath.Join(t.TempDir(), name+".log")
	err := CreateInstance(ctx, l.c, l.image, RunConfig{
		Name:      name,
		Args:      args,
		Isolation: isolation.Process,
		MemoryMB:  128,
		CPUs:      1,
		LogFile:   logFile,
		Mounts:    mounts,
		Caller:    &l.caller,
		Userns:    l.userns,
		Init:      &InitSpec{Mode: InitNone},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveInstance(context.Background(), l.c, name, true, time.Second, nil) })
	ctr, err := LoadNamed(ctx, l.c, name)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if labels[LabelUserns] != "on" {
		t.Fatalf("labels = %v, want %s=on", labels, LabelUserns)
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return task, logFile
}

// run is start, then waits for the process to exit, and returns its console
// and its exit status.
func (l *usernsLive) run(t *testing.T, name string, mounts []specs.Mount, script string) (string, uint32) {
	t.Helper()
	task, logFile := l.start(t, name, mounts, "sh", "-c", script)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exited, err := task.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var code uint32
	select {
	case st := <-exited:
		code = st.ExitCode()
	case <-ctx.Done():
		t.Fatalf("%s did not exit", name)
	}
	out, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// The process is root in its namespace, whose uid 0 is the start of the
// invoking user's subordinate range.
func TestUsernsIdentityLive(t *testing.T) {
	l := newUsernsLive(t)
	out, code := l.run(t, "ident", nil, "id -u; head -n 1 /proc/self/uid_map")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 {
		t.Fatalf("exit %d, output %q; want two lines", code, out)
	}
	if lines[0] != "0" {
		t.Errorf("id -u = %q, want 0", lines[0])
	}
	want := fmt.Sprintf("0 %d %d", l.userns.SubUID.Start, UsernsSize)
	if got := strings.Join(strings.Fields(lines[1]), " "); got != want {
		t.Errorf("uid_map = %q, want %q", got, want)
	}
}

// A file root writes to a read-write share is the invoking user's on the
// host, and the invoking user's file reads as root's inside.
//
// This holds with Userns.MountMappings as it is: ContainerID is the
// invoking user's id on disk, and HostID is the host id the process runs
// as.
func TestUsernsShareOwnershipLive(t *testing.T) {
	l := newUsernsLive(t)
	dir, m := l.share(t, "work", "/work", "rw", l.caller.UID, l.caller.GID, 0o755)
	host := filepath.Join(dir, "host.txt")
	err := os.WriteFile(host, []byte("from the host\n"), 0o644)
	if err == nil {
		err = os.Chown(host, int(l.caller.UID), int(l.caller.GID))
	}
	if err != nil {
		t.Fatal(err)
	}
	out, code := l.run(t, "owner", []specs.Mount{m},
		"echo from the instance > /work/new.txt && stat -c %u:%g /work/host.txt /work/new.txt")
	if code != 0 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	if got := strings.Fields(out); len(got) != 2 || got[0] != "0:0" || got[1] != "0:0" {
		t.Errorf("owners inside = %q, want 0:0 for both files", got)
	}
	st, err := os.Stat(filepath.Join(dir, "new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat of %s has no owner", st.Name())
	}
	if sys.Uid != l.caller.UID || sys.Gid != l.caller.GID {
		t.Errorf("the file root wrote is %d:%d on the host, want the invoking user's %d:%d",
			sys.Uid, sys.Gid, l.caller.UID, l.caller.GID)
	}
}

// Root in the namespace cannot write to a read-only share.
func TestUsernsROShareLive(t *testing.T) {
	l := newUsernsLive(t)
	dir, m := l.share(t, "data", "/data", "ro", l.caller.UID, l.caller.GID, 0o755)
	out, code := l.run(t, "ro", []specs.Mount{m}, "echo x > /data/f")
	if code == 0 {
		t.Errorf("a write to a :ro share succeeded, output %q", out)
	}
	_, err := os.Stat(filepath.Join(dir, "f"))
	if !os.IsNotExist(err) {
		t.Errorf("the :ro share holds the file: %v", err)
	}
}

// Root in the namespace cannot write to a read-write share of a directory
// that host root owns with mode 0755: host root is not mapped, and the
// namespace's capabilities do not reach its files.
func TestUsernsRootOwnedDirLive(t *testing.T) {
	l := newUsernsLive(t)
	dir, m := l.share(t, "rootdir", "/rootdir", "rw", 0, 0, 0o755)
	out, code := l.run(t, "rootdir", []specs.Mount{m}, "echo x > /rootdir/f")
	if code == 0 {
		t.Errorf("a write to host root's directory succeeded, output %q", out)
	}
	_, err := os.Stat(filepath.Join(dir, "f"))
	if !os.IsNotExist(err) {
		t.Errorf("host root's directory holds the file: %v", err)
	}
}

// The process runs on the host as the start of the subordinate range, not
// as root.
func TestUsernsHostUIDLive(t *testing.T) {
	l := newUsernsLive(t)
	task, _ := l.start(t, "hostuid", nil, "sleep", "300")
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", task.Pid()))
	if err != nil {
		t.Fatal(err)
	}
	want := strconv.FormatUint(uint64(l.userns.SubUID.Start), 10)
	for line := range strings.SplitSeq(string(b), "\n") {
		ids, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		for _, id := range strings.Fields(ids) {
			if id != want {
				t.Errorf("host %s, want every uid %s", line, want)
				break
			}
		}
		return
	}
	t.Fatalf("no Uid line in /proc/%d/status", task.Pid())
}
