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

//go:build darwin

package main

// The tests here run real process instances under the real sandbox-exec and
// check the boundary from inside: what the profile denies fails in the
// sandbox, what it allows back works. They skip where sandbox-exec cannot
// run, as inside another sandbox.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/seatbelt"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/unix"
)

// liveWait bounds every wait on a live instance.
const liveWait = 10 * time.Second

// liveStore prepares a live test: it skips without a working sandbox-exec,
// turns telemetry off, and returns a store directory newApp opens without
// mounting anything. underHome puts the store under the user's home, as
// ~/.hull is, so the image and the instance sit under a denied root and only
// the allows and the ancestor metadata make them reachable.
func liveStore(t *testing.T, underHome bool) string {
	t.Helper()
	requireSandboxExec(t)
	t.Setenv("DO_NOT_TRACK", "1")
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })
	liveInit(t)
	if !underHome {
		return processStoreDir(t)
	}
	dir := homeTempDir(t)
	ignored, err := storeIgnoresOwnership(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ignored {
		t.Skip("the home filesystem ignores ownership; the store would need remounting")
	}
	if err := os.WriteFile(filepath.Join(dir, storeMarkerName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// liveInit points initExecutable at a copy of the test binary in a directory
// outside every root the sandbox closes, so a live run takes hull's init
// wherever the test binary itself was built. The copy is a clone on APFS.
// HULL_TEST_INIT_EXECUTABLE carries the path to a test binary re-executed as
// hull (RunAsHullEnv), whose TestMain sets initExecutable from it.
func liveInit(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "hull")
	if err := unix.Clonefile(self, dst, 0); err != nil {
		data, rerr := os.ReadFile(self)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if err := os.WriteFile(dst, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prev := initExecutable
	initExecutable = func() (string, error) { return dst, nil }
	t.Cleanup(func() { initExecutable = prev })
	t.Setenv(initExecutableEnv, dst)
	return dst
}

// homeTempDir is a directory under the user's real home, removed when the
// test ends.
func homeTempDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(home, ".hull-live-")
	if err != nil {
		t.Skipf("cannot make a directory under the home: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// liveHull runs the hull CLI against storeDir and returns what it printed.
// It takes no *testing.T, so a cleanup can call it.
func liveHull(storeDir string, args ...string) (string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	os.Args = append([]string{"hull", "--store-dir", storeDir}, args...)
	runErr := newApp().Run(context.Background(), os.Args)
	os.Stdout = saved
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out, runErr
}

// liveRun runs a detached process instance called id with the given run
// arguments and returns its store and record. When the test ends the
// instance is removed with rm --force and its process reaped; a group member
// that outlived that is killed and fails the test.
func liveRun(t *testing.T, storeDir, id string, args ...string) (*store.Store, *store.InstanceState) {
	t.Helper()
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		state, _ := s.GetInstance(id)
		if out, err := liveHull(storeDir, "rm", "--force", id); err != nil && state != nil {
			t.Errorf("cleanup: hull rm --force %s: %v\n%s", id, err, out)
		}
		if state == nil {
			return
		}
		reap(state.PID, 5*time.Second)
		if state.ProcessGroup > 1 {
			if table, err := hostproc.Table(); err == nil {
				if left := hostproc.GroupMembers(table, state.ProcessGroup); len(left) > 0 {
					t.Errorf("cleanup: group %d outlived rm --force: %v", state.ProcessGroup, left)
					_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
				}
			}
		}
	})
	runArgs := append([]string{"run", "--isolation", "process", "--detach", "--name", id}, args...)
	if out, err := liveHull(storeDir, runArgs...); err != nil {
		t.Fatalf("hull %s: %v\n%s", strings.Join(runArgs, " "), err, out)
	}
	state, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.PID <= 0 || state.ProcessGroup != state.PID {
		t.Fatalf("record after a detached run: pid %d group %d", state.PID, state.ProcessGroup)
	}
	return s, state
}

// reap waits up to wait for pid, a detached run's process and so a child of
// the test, to exit, and collects it. A real hull has exited by then and
// launchd collects it; here an uncollected zombie would still answer to its
// pid and start time.
func reap(pid int, wait time.Duration) (syscall.WaitStatus, bool) {
	var ws syscall.WaitStatus
	if pid <= 1 {
		return ws, false
	}
	deadline := time.Now().Add(wait)
	for {
		got, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if got == pid {
			return ws, true
		}
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return ws, false
		}
		if time.Now().After(deadline) {
			return ws, false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// liveScript runs script under /bin/sh in a detached instance, waits for it
// to exit and returns its log and exit status. args follow the script as $1
// and on.
func liveScript(t *testing.T, storeDir, id string, runFlags []string, script string,
	args ...string) (*store.Store, *store.InstanceState, string, int) {
	t.Helper()
	runArgs := slices.Concat(runFlags, []string{"--exec-host", "/bin/sh", "--", "-c", script, "hull-live"}, args)
	s, state := liveRun(t, storeDir, id, runArgs...)
	ws, ok := reap(state.PID, liveWait)
	if !ok {
		t.Fatalf("instance %s did not exit within %v", id, liveWait)
	}
	return s, state, readLog(t, state), ws.ExitStatus()
}

// readLog returns the instance's log.
func readLog(t *testing.T, state *store.InstanceState) string {
	t.Helper()
	data, err := os.ReadFile(state.LogFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// logValues collects the key=value lines of a log; a later key wins.
func logValues(log string) map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(log, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

// realOf is p's real path.
func realOf(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// listenAndDrop listens on addr, then accepts and closes every connection
// until the test ends.
func listenAndDrop(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return l
}

func TestLiveImageRunsFromTheStore(t *testing.T) {
	storeDir := liveStore(t, true)
	script := "#!/bin/sh\n" +
		"hello\n" +
		"echo \"pwd=$(pwd -P)\"\n" +
		"echo \"home=$HOME\"\n" +
		"echo \"path=$PATH\"\n" +
		"echo \"greeting=$GREETING\"\n" +
		"if touch x 2>/dev/null; then echo touch=ok; else echo touch=denied; fi\n"
	ref, darwinDigest, linuxDigest := serveDarwinIndex(t, map[string]string{
		"/app/run.sh":    script,
		"/app/bin/hello": "#!/bin/sh\necho hello ran\n",
	}, []string{"/app/run.sh"}, []string{"PATH=/app/bin", "GREETING=hi"}, "/app")

	s, state := liveRun(t, storeDir, "img", ref)
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Fatalf("the image did not exit within %v", liveWait)
	}
	log := readLog(t, state)
	got := logValues(log)
	// The process names the image through the instance's link to the
	// store's copy, and pwd -P resolves the link to that copy.
	rootfs := realOf(t, s.ImageRootfsDir(state.ImageDigest))
	imageRoot, err := processImageRoot(s, state.ID)
	if err != nil {
		t.Fatal(err)
	}
	home := realOf(t, processHomeDir(s, state.ID))
	if !strings.Contains(log, "hello ran\n") {
		t.Errorf("hello, found on the image's PATH, did not run:\n%s", log)
	}
	if got["pwd"] != rootfs+"/app" {
		t.Errorf("pwd -P = %q, want the image's WorkingDir %s/app", got["pwd"], rootfs)
	}
	if got["home"] != home {
		t.Errorf("HOME = %q, want the instance home %s", got["home"], home)
	}
	if !strings.HasPrefix(got["path"], imageRoot+"/app/bin:") {
		t.Errorf("PATH = %q, want it to start with %s/app/bin", got["path"], imageRoot)
	}
	if got["greeting"] != "hi" {
		t.Errorf("GREETING = %q, want the image's hi", got["greeting"])
	}
	if got["touch"] != "denied" {
		t.Errorf("touch in the image's directory: %q, want denied", got["touch"])
	}
	if _, err := os.Lstat(filepath.Join(rootfs, "app", "x")); !os.IsNotExist(err) {
		t.Errorf("the process wrote into the image: %v", err)
	}
	if state.ImageDigest != darwinDigest {
		t.Errorf("record imageDigest = %s, want the darwin manifest %s", state.ImageDigest, darwinDigest)
	}
	if darwinDigest == linuxDigest {
		t.Errorf("the darwin and linux entries share digest %s", darwinDigest)
	}
}

func TestLiveHomeEntersAndResolves(t *testing.T) {
	storeDir := liveStore(t, true)
	s, state, log, status := liveScript(t, storeDir, "home", nil, `cd "$HOME" && echo "pwd=$(/bin/pwd -P)"`)
	if status != 0 {
		t.Fatalf("exit %d:\n%s", status, log)
	}
	if want := realOf(t, processHomeDir(s, state.ID)); logValues(log)["pwd"] != want {
		t.Errorf("pwd -P in $HOME = %q, want %s:\n%s", logValues(log)["pwd"], want, log)
	}
}

func TestLiveKeychainDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	if out, err := exec.Command("/usr/bin/security", "list-keychains").CombinedOutput(); err != nil {
		t.Skipf("security list-keychains fails outside the sandbox too: %v %s", err, out)
	}
	_, _, log, _ := liveScript(t, storeDir, "keys", nil, `/usr/bin/security list-keychains; echo "rc=$?"`)
	if rc := logValues(log)["rc"]; rc == "" || rc == "0" {
		t.Errorf("security list-keychains inside the sandbox: rc %q, want a failure:\n%s", rc, log)
	}
}

func TestLiveWriteOutsideDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	outside := t.TempDir()
	s, state, log, _ := liveScript(t, storeDir, "write", nil,
		`if (echo x > "$1/f") 2>/dev/null; then echo out=ok; else echo out=denied; fi
if echo x > "$HOME/f"; then echo home=ok; fi
if echo x > "$TMPDIR/f"; then echo tmp=ok; fi`, outside)
	got := logValues(log)
	if got["out"] != "denied" {
		t.Errorf("write to %s: %q, want denied:\n%s", outside, got["out"], log)
	}
	if _, err := os.Lstat(filepath.Join(outside, "f")); !os.IsNotExist(err) {
		t.Errorf("the file outside exists: %v", err)
	}
	if got["home"] != "ok" || got["tmp"] != "ok" {
		t.Errorf("writes under $HOME and $TMPDIR: home %q tmp %q, want ok:\n%s", got["home"], got["tmp"], log)
	}
	for _, dir := range []string{processHomeDir(s, state.ID), processTmpDir(s, state.ID)} {
		if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
			t.Errorf("the write under %s: %v", dir, err)
		}
	}
}

func TestLiveUserHomeUnreadable(t *testing.T) {
	storeDir := liveStore(t, false)
	base := homeTempDir(t)
	secret := filepath.Join(base, "secret")
	shared := filepath.Join(base, "shared")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "f"), []byte("shared\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const script = `if cat "$1" >/dev/null 2>&1; then echo secret=read; else echo secret=denied; fi
if [ "$(cat "$2/f" 2>/dev/null)" = shared ]; then echo vol=read; else echo vol=denied; fi
if (echo x > "$2/$3") 2>/dev/null; then echo write=ok; else echo write=denied; fi`

	_, _, log, _ := liveScript(t, storeDir, "ro", []string{"-v", shared + ":ro"}, script, secret, shared, "ro")
	got := logValues(log)
	if got["secret"] != "denied" {
		t.Errorf("a file under the home outside any volume: %q, want denied:\n%s", got["secret"], log)
	}
	if got["vol"] != "read" {
		t.Errorf("a file in the ro volume: %q, want read:\n%s", got["vol"], log)
	}
	if got["write"] != "denied" {
		t.Errorf("a write into the ro volume: %q, want denied:\n%s", got["write"], log)
	}
	if _, err := os.Lstat(filepath.Join(shared, "ro")); !os.IsNotExist(err) {
		t.Errorf("the ro volume was written: %v", err)
	}

	_, _, log, _ = liveScript(t, storeDir, "rw", []string{"-v", shared}, script, secret, shared, "rw")
	got = logValues(log)
	if got["secret"] != "denied" || got["vol"] != "read" || got["write"] != "ok" {
		t.Errorf("rw volume: secret %q vol %q write %q, want denied, read, ok:\n%s",
			got["secret"], got["vol"], got["write"], log)
	}
	if data, err := os.ReadFile(filepath.Join(shared, "rw")); err != nil || string(data) != "x\n" {
		t.Errorf("the write into the rw volume: %q, %v", data, err)
	}
}

func TestLiveIPEgressDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	allowed := listenAndDrop(t, "tcp", "127.0.0.1:0").Addr().(*net.TCPAddr).Port
	other := listenAndDrop(t, "tcp", "127.0.0.1:0").Addr().(*net.TCPAddr).Port
	const script = `/usr/bin/nc -G 1 -z 127.0.0.1 "$1" >/dev/null 2>&1; echo "allowed=$?"
/usr/bin/nc -G 1 -z 127.0.0.1 "$2" >/dev/null 2>&1; echo "other=$?"`
	a, o := strconv.Itoa(allowed), strconv.Itoa(other)

	// The ports answer outside the sandbox, so a failure inside is the profile.
	for _, port := range []string{a, o} {
		if out, err := exec.Command("/usr/bin/nc", "-G", "1", "-z", "127.0.0.1", port).CombinedOutput(); err != nil {
			t.Fatalf("nc to port %s outside the sandbox: %v %s", port, err, out)
		}
	}

	_, _, log, _ := liveScript(t, storeDir, "closed", nil, script, a, o)
	if got := logValues(log); got["allowed"] == "0" || got["other"] == "0" {
		t.Errorf("with no --allow-loopback-port: allowed %q other %q, want both refused:\n%s",
			got["allowed"], got["other"], log)
	}

	_, state, log, _ := liveScript(t, storeDir, "open", []string{"--allow-loopback-port", a}, script, a, o)
	got := logValues(log)
	if got["allowed"] != "0" {
		t.Errorf("--allow-loopback-port %s: the port is refused (%q):\n%s", a, got["allowed"], log)
	}
	if got["other"] == "0" || got["other"] == "" {
		t.Errorf("--allow-loopback-port %s: port %s is reachable (%q):\n%s", a, o, got["other"], log)
	}
	if !slices.Equal(state.LoopbackPorts, []int{allowed}) {
		t.Errorf("record loopbackPorts = %v, want [%d]", state.LoopbackPorts, allowed)
	}
}

// An allowed port is allowed on 127.0.0.1 alone. Another process that binds
// the same port on ::1, as any local process may while the owner holds only
// 127.0.0.1, is not reached from the sandbox, by address or by the name
// localhost, and a client that tries localhost reaches the owner.
func TestLiveAllowedPortIPv4Only(t *testing.T) {
	storeDir := liveStore(t, false)
	var owner, squat net.Listener
	for range 16 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		if l6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(p))); err == nil {
			owner, squat = l, l6
			break
		} else if !errors.Is(err, syscall.EADDRINUSE) {
			_ = l.Close()
			t.Skipf("cannot listen on ::1: %v", err)
		}
		_ = l.Close()
	}
	if owner == nil {
		t.Fatal("found no port free on both 127.0.0.1 and ::1")
	}
	t.Cleanup(func() { _ = owner.Close(); _ = squat.Close() })
	var squatted atomic.Int32
	serve := func(l net.Listener, hit func()) {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			hit()
			_ = c.Close()
		}
	}
	go serve(owner, func() {})
	go serve(squat, func() { squatted.Add(1) })
	port := strconv.Itoa(owner.Addr().(*net.TCPAddr).Port)
	if out, err := exec.Command("/usr/bin/nc", "-G", "1", "-z", "::1", port).CombinedOutput(); err != nil {
		t.Fatalf("nc to [::1]:%s outside the sandbox: %v %s", port, err, out)
	}
	squatted.Store(0)

	const script = `/usr/bin/nc -G 1 -z 127.0.0.1 "$1" >/dev/null 2>&1; echo "v4=$?"
/usr/bin/nc -G 1 -z ::1 "$1" >/dev/null 2>&1; echo "v6=$?"
/usr/bin/nc -G 1 -z localhost "$1" >/dev/null 2>&1; echo "name=$?"`
	_, _, log, _ := liveScript(t, storeDir, "v4only", []string{"--allow-loopback-port", port}, script, port)
	got := logValues(log)
	if got["v4"] != "0" {
		t.Errorf("127.0.0.1:%s: %q, want reached:\n%s", port, got["v4"], log)
	}
	if got["v6"] == "0" || got["v6"] == "" {
		t.Errorf("[::1]:%s: %q, want refused:\n%s", port, got["v6"], log)
	}
	if got["name"] != "0" {
		t.Errorf("localhost:%s: %q, want reached on 127.0.0.1:\n%s", port, got["name"], log)
	}
	if n := squatted.Load(); n != 0 {
		t.Errorf("the listener on [::1]:%s took %d connections from the sandbox", port, n)
	}
}

func TestLiveOtherUnixSocketDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	// sun_path holds 104 bytes; t.TempDir() can be longer than that.
	dir, err := os.MkdirTemp("/tmp", "hull-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	listenAndDrop(t, "unix", sock)
	if out, err := exec.Command("/usr/bin/nc", "-U", sock).CombinedOutput(); err != nil {
		t.Fatalf("nc -U %s outside the sandbox: %v %s", sock, err, out)
	}

	s, state, log, _ := liveScript(t, storeDir, "unix", nil,
		`/usr/bin/nc -U "$1" </dev/null 2>&1; echo "rc=$?"`, sock)
	if rc := logValues(log)["rc"]; rc == "0" || rc == "" {
		t.Errorf("nc -U %s inside the sandbox: rc %q, want a failure:\n%s", sock, rc, log)
	}
	profile, err := os.ReadFile(processProfilePath(s, state.ID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(profile), seatbelt.ResolverSocket) {
		t.Errorf("the profile names the resolver socket %s:\n%s", seatbelt.ResolverSocket, profile)
	}
}

// unixSocketPerl drives one unix socket from inside a sandbox: "both" binds
// and listens at $ARGV[1] and connects to it there, "connect" only connects,
// and "serve" listens and answers until it is killed. It prints "ok" when
// every step worked, or the step that failed.
const unixSocketPerl = `use Socket;
my ($m, $p) = @ARGV; $| = 1;
socket(my $s, AF_UNIX, SOCK_STREAM, 0) or die "socket: $!";
if ($m ne "connect") {
	unlink $p;
	bind($s, sockaddr_un($p)) or do { print "bind:$!\n"; exit 1 };
	listen($s, 5) or do { print "listen:$!\n"; exit 1 };
	if ($m eq "serve") { print "serving\n"; while (accept(my $c, $s)) { close $c } exit 0 }
	socket(my $c, AF_UNIX, SOCK_STREAM, 0) or die "socket: $!";
	connect($c, sockaddr_un($p)) or do { print "connect:$!\n"; exit 1 };
	accept(my $a, $s) or do { print "accept:$!\n"; exit 1 };
	print "ok\n"; exit 0;
}
connect($s, sockaddr_un($p)) or do { print "connect:$!\n"; exit 1 };
print "ok\n";
`

// An instance binds, listens on and connects to unix sockets under its own
// home and tmp, as an agent's local IPC does, and reaches no other: not one
// it would bind in /tmp, not a listener of the host's in /private/tmp, also
// through a symlink to it in its tmp or a hard link it tries to make there
// (Seatbelt refuses the link), and not one another instance serves in that
// instance's tmp.
func TestLiveOwnUnixSockets(t *testing.T) {
	storeDir := liveStore(t, true)
	// sun_path holds 104 bytes; t.TempDir() can be longer than that.
	dir, err := os.MkdirTemp("/tmp", "hull-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir = realOf(t, dir)
	hostSock := filepath.Join(dir, "h")
	listenAndDrop(t, "unix", hostSock)
	if out, err := exec.Command("/usr/bin/perl", "-e", unixSocketPerl, "connect", hostSock).CombinedOutput(); err != nil {
		t.Fatalf("connecting to %s outside the sandbox: %v %s", hostSock, err, out)
	}

	// Another instance serves a socket in its tmp until the test ends.
	s, _ := liveRun(t, storeDir, "srv", "--exec-host", "/bin/sh", "--", "-c",
		`exec /usr/bin/perl -e "$1" serve "$TMPDIR/o"`, "hull-live", unixSocketPerl)
	otherSock := filepath.Join(realOf(t, processTmpDir(s, "srv")), "o")
	waitFor(t, "the other instance's socket", func() bool {
		c, err := net.Dial("unix", otherSock)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})

	const script = `P=$4
try() { printf '%s=%s\n' "$1" "$(/usr/bin/perl -e "$P" "$2" "$3" 2>&1 | head -1)"; }
try tmp both "$TMPDIR/s"
try home both "$HOME/s"
try slashtmp both "$1/b"
try host connect "$2"
ln -s "$2" "$TMPDIR/sym" && try symlink connect "$TMPDIR/sym"
ln -s "$1" "$TMPDIR/dir" && try symdir connect "$TMPDIR/dir/h"
echo "ln=$(ln "$2" "$TMPDIR/hard" 2>&1)"; try hardlink connect "$TMPDIR/hard"
try other connect "$3"`
	_, _, log, _ := liveScript(t, storeDir, "own", nil, script, dir, hostSock, otherSock, unixSocketPerl)
	got := logValues(log)
	for _, k := range []string{"tmp", "home"} {
		if got[k] != "ok" {
			t.Errorf("a socket under the instance's %s: %q, want ok:\n%s", k, got[k], log)
		}
	}
	for _, k := range []string{"slashtmp", "host", "symlink", "symdir", "hardlink", "other"} {
		if v, ok := got[k]; !ok || v == "ok" {
			t.Errorf("%s: %q, want a refusal:\n%s", k, v, log)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); err == nil {
		t.Errorf("the sandbox bound a socket at %s", filepath.Join(dir, "b"))
	}
}

// waitFor polls cond until it holds or liveWait passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(liveWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// descendants returns the live descendants of pid with their start times.
func descendants(t *testing.T, pid int) map[int]string {
	t.Helper()
	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	for changed := true; changed; {
		changed = false
		for p, e := range table {
			if _, seen := out[p]; seen {
				continue
			}
			if _, parent := out[e.PPID]; e.PPID == pid || parent {
				out[p] = e.Start
				changed = true
			}
		}
	}
	return out
}

// The command runs as the instance's own process here (--init none), so the
// tree under it is the shell's alone.
func TestLiveStopCatchesAChildForkedOnSIGTERM(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "trap", "--init", "none",
		"--exec-host", "/bin/sh", "--", "-c", `trap 'sleep 300 & wait' TERM; sleep 300 & wait`)
	waitFor(t, "the first sleep", func() bool { return len(descendants(t, state.PID)) == 1 })
	if err := syscall.Kill(state.PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sleep the trap forks", func() bool { return len(descendants(t, state.PID)) == 2 })
	tree := descendants(t, state.PID)
	tree[state.PID] = state.ProcessStart

	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	for pid, start := range tree {
		if hostproc.Alive(pid, start) && pid != state.PID {
			t.Errorf("pid %d of the instance survived the stop", pid)
		}
	}
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Errorf("the instance's own process %d survived the stop", state.PID)
	}
	table, err := hostproc.Table()
	if err != nil {
		t.Fatal(err)
	}
	if left := hostproc.GroupMembers(table, state.ProcessGroup); len(left) > 0 {
		t.Errorf("group %d members survived the stop: %v", state.ProcessGroup, left)
	}
	got, err := s.GetInstance(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" || got.PID != 0 {
		t.Errorf("record after the stop: status %q pid %d, want stopped, 0", got.Status, got.PID)
	}
}

// With --init none the orphan stays in the group the run made, which the test
// reads. Under hull's init it is in the command's group, and the sandbox mark
// finds it (TestLiveInitOrphanFoundByTheMark).
func TestLiveOrphanedChildIsStillAlive(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "orphan", "--init", "none",
		"--exec-host", "/bin/sh", "--", "-c", `sleep 300 >/dev/null 2>&1 & exit 0`)
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Fatalf("the instance's own process did not exit within %v", liveWait)
	}
	var orphans []int
	waitFor(t, "the orphaned sleep", func() bool {
		table, err := hostproc.Table()
		if err != nil {
			t.Fatal(err)
		}
		orphans = hostproc.GroupMembers(table, state.ProcessGroup)
		return len(orphans) == 1
	})
	orphanStart, err := hostproc.StartTime(orphans[0])
	if err != nil {
		t.Fatal(err)
	}

	out, err := liveHull(storeDir, "ps")
	if err != nil {
		t.Fatalf("hull ps: %v\n%s", err, out)
	}
	row := ""
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == state.ID {
			row = line
			if f[1] != "running" {
				t.Errorf("ps shows the instance %q with an orphan left in its group:\n%s", f[1], out)
			}
		}
	}
	if row == "" {
		t.Fatalf("ps does not list %s:\n%s", state.ID, out)
	}

	if out, err := liveHull(storeDir, "rm", state.ID); err == nil {
		t.Fatalf("hull rm without --force removed an instance with a live orphan:\n%s", out)
	}
	if !hostproc.Alive(orphans[0], orphanStart) {
		t.Fatal("hull rm without --force killed the orphan")
	}
	if out, err := liveHull(storeDir, "rm", "--force", state.ID); err != nil {
		t.Fatalf("hull rm --force: %v\n%s", err, out)
	}
	if hostproc.Alive(orphans[0], orphanStart) {
		t.Errorf("the orphan %d survived rm --force", orphans[0])
	}
	if _, err := os.Stat(s.InstanceDir(state.ID)); !os.IsNotExist(err) {
		t.Errorf("rm --force kept the instance directory: %v", err)
	}
}

func TestLiveExecRunsUnderTheSameProfile(t *testing.T) {
	storeDir := liveStore(t, false)
	if out, err := exec.Command("/usr/bin/security", "list-keychains").CombinedOutput(); err != nil {
		t.Skipf("security list-keychains fails outside the sandbox too: %v %s", err, out)
	}
	s, state := liveRun(t, storeDir, "exec", "--exec-host", "/bin/sleep", "--", "300")

	var stdout, stderr bytes.Buffer
	stdio := processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}
	status, err := processExec(s, state, []string{"security", "list-keychains"}, "", "", false, nil, stdio)
	if err != nil {
		t.Fatalf("exec security: %v", err)
	}
	if status == 0 {
		t.Errorf("security list-keychains under exec exited 0:\n%s%s", stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	// The test runs from under the home, which the profile closes: the exec
	// starts in the instance home, so the sandbox shell says nothing about
	// where it started.
	status, err = processExec(s, state, []string{"echo", "ok"}, "", "", false, nil, stdio)
	if err != nil || status != 0 || stdout.String() != "ok\n" || stderr.Len() != 0 {
		t.Errorf("exec echo ok = %d, %v, %q (stderr %q); want 0, ok and no stderr", status, err, stdout.String(), stderr.String())
	}

	// In an image instance, exec finds a command on the image's PATH and
	// starts in its WorkingDir, as the run does.
	ref := serveDarwinImage(t, map[string]string{
		"/app/idle.sh":   "#!/bin/sh\nexec /bin/sleep 300\n",
		"/app/bin/greet": "#!/bin/sh\necho \"greet ran in $(pwd -P)\"\n",
	}, []string{"/app/idle.sh"}, []string{"PATH=/app/bin"}, "/app")
	s, state = liveRun(t, storeDir, "exec-image", ref)
	stdout.Reset()
	stderr.Reset()
	status, err = processExec(s, state, []string{"greet"}, "", "", false, nil, stdio)
	want := "greet ran in " + realOf(t, s.ImageRootfsDir(state.ImageDigest)) + "/app\n"
	if err != nil || status != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Errorf("exec greet = %d, %v, %q (stderr %q); want 0, %q and no stderr", status, err, stdout.String(),
			stderr.String(), want)
	}

	// --cwd names a directory in the image, as the image's WorkingDir does.
	stdout.Reset()
	stderr.Reset()
	status, err = processExec(s, state, []string{"sh", "-c", "pwd -P"}, "/app/bin", "", false, nil, stdio)
	want = realOf(t, s.ImageRootfsDir(state.ImageDigest)) + "/app/bin\n"
	if err != nil || status != 0 || stdout.String() != want {
		t.Errorf("exec --cwd /app/bin pwd = %d, %v, %q (stderr %q); want 0, %q", status, err, stdout.String(),
			stderr.String(), want)
	}
}

// A command an exec leaves running in the background belongs to the
// instance: its record stays, and stop finds and kills it.
func TestLiveExecChildIsStopped(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "execkid", "--exec-host", "/bin/sleep", "--", "300")
	var stdout, stderr bytes.Buffer
	stdio := processIO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}
	status, err := processExec(s, state, []string{"/bin/sh", "-c", `sleep 300 >/dev/null 2>&1 & echo "kid=$!"`},
		"", "", false, nil, stdio)
	if err != nil || status != 0 {
		t.Fatalf("exec = %d, %v (stderr %q)", status, err, stderr.String())
	}
	kid, err := strconv.Atoi(logValues(stdout.String())["kid"])
	if err != nil {
		t.Fatalf("no child pid in %q", stdout.String())
	}
	kidStart, err := hostproc.StartTime(kid)
	if err != nil {
		t.Fatalf("the exec's child is gone already: %v", err)
	}
	// Without a terminal the exec's command leads a session of its own, so
	// what it leaves has no terminal of the user's.
	mySid, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if sid, err := unix.Getsid(kid); err != nil || sid == mySid {
		t.Errorf("the exec's child %d is in session %d (%v), the test's; want the exec's own", kid, sid, err)
	}
	if entries, _ := os.ReadDir(processPidsDir(s, state.ID)); len(entries) != 1 {
		t.Fatalf("the exec's record is gone with %d file(s) left, though its child runs", len(entries))
	}
	if !slices.Contains(processRoots(s, state), kid) {
		t.Errorf("roots %v do not hold the exec's child %d", processRoots(s, state), kid)
	}
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	if hostproc.Alive(kid, kidStart) {
		t.Errorf("the exec's child %d survived stop", kid)
	}
}

// What an exec on the user's terminal leaves in the background goes with the
// command: a child that waits and then reads the terminal it was handed is
// gone when the exec returns, its record with it, and what is typed after
// reaches nobody in the instance.
func TestLiveTerminalExecTakesWhatItLeft(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "ttyexec", "--exec-host", "/bin/sleep", "--", "300")
	master, slave := newPTY(t)
	go func() { _, _ = io.Copy(io.Discard, master) }()
	home := realOf(t, processHomeDir(s, state.ID))
	got := filepath.Join(home, "got")
	stdio := processIO{In: slave, Out: slave, Err: slave}
	status, err := processExec(s, state, []string{"/bin/sh", "-c",
		`exec 3<&0; (sleep 1; cat <&3 >"$HOME/got") & echo "$!" >"$HOME/kid"`}, "", "", false, nil, stdio)
	if err != nil || status != 0 {
		t.Fatalf("exec = %d, %v", status, err)
	}
	data, err := os.ReadFile(filepath.Join(home, "kid"))
	if err != nil {
		t.Fatal(err)
	}
	kid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if table, err := hostproc.Table(); err == nil {
		if e, ok := table[kid]; ok {
			_ = syscall.Kill(kid, syscall.SIGKILL)
			t.Fatalf("the exec's background child %d outlived the exec: %+v", kid, e)
		}
	}
	if _, err := master.Write([]byte("typed after the exec\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if data, err := os.ReadFile(got); err == nil && len(data) > 0 {
		t.Errorf("a leftover of the exec read the terminal: %q", data)
	}
	if entries, _ := os.ReadDir(processPidsDir(s, state.ID)); len(entries) != 0 {
		t.Errorf("the exec left %d record(s) though nothing of it runs", len(entries))
	}
}

// A detached process starts a session of its own, so it has no controlling
// terminal: the one the run was typed at is not the instance's.
func TestLiveDetachedRunHasItsOwnSession(t *testing.T) {
	storeDir := liveStore(t, false)
	_, state := liveRun(t, storeDir, "session", "--exec-host", "/bin/sleep", "--", "300")
	sid, err := unix.Getsid(state.PID)
	if err != nil || sid != state.PID {
		t.Errorf("getsid(%d) = %d, %v; want a session the process leads", state.PID, sid, err)
	}
}

// A daemon that forks, leaves its group with setsid, execs with an empty
// environment and loses its parent is adopted by launchd. Neither the group,
// a parent nor its environment leads back to it; the instance's sandbox,
// which the kernel holds it to, does, so stop and rm still end it.
func TestLiveSetsidDaemonIsStopped(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "daemon", "--exec-host", "/usr/bin/perl", "--", "-MPOSIX", "-e",
		`if (fork) { exit 0 } POSIX::setsid(); print "daemon=$$\n"; close STDOUT; `+
			`exec "/usr/bin/env", "-i", "/bin/sleep", "300"`)
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Fatalf("the instance's own process did not exit within %v", liveWait)
	}
	var daemon int
	waitFor(t, "the daemon's pid in the log", func() bool {
		daemon, _ = strconv.Atoi(logValues(readLog(t, state))["daemon"])
		return daemon > 1
	})
	start, err := hostproc.StartTime(daemon)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hostproc.Alive(daemon, start) {
			_ = syscall.Kill(daemon, syscall.SIGKILL)
		}
	})
	waitFor(t, "launchd to adopt the daemon", func() bool {
		table, err := hostproc.Table()
		return err == nil && table[daemon].PPID == 1
	})
	if alive, err := instanceAlive(s, state); err != nil || !alive {
		t.Errorf("instance with only a setsid daemon left: alive = %v, %v; want true", alive, err)
	}
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	if hostproc.Alive(daemon, start) {
		t.Errorf("the daemon %d survived stop", daemon)
	}
}

// A process instance may set a file flag on what it writes; rm clears it
// rather than fail half-way through the directory.
func TestLiveRmClearsFileFlags(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state, log, status := liveScript(t, storeDir, "flags", nil,
		`touch "$HOME/f" && mkdir "$HOME/d" && touch "$HOME/d/g" && chflags uchg "$HOME/f" "$HOME/d/g" && `+
			`chflags uappnd "$HOME/d"; echo "rc=$?"`)
	if status != 0 || logValues(log)["rc"] != "0" {
		t.Fatalf("setting flags inside the instance: %d\n%s", status, log)
	}
	if out, err := liveHull(storeDir, "rm", state.ID); err != nil {
		t.Fatalf("hull rm: %v\n%s", err, out)
	}
	if _, err := os.Stat(s.InstanceDir(state.ID)); !os.IsNotExist(err) {
		t.Errorf("rm kept the instance directory: %v", err)
	}
}

// Volumes nest four deep, read-write, read-only, read-write, read-only, and
// each level is written as its own -v says, whatever holds it. A rename that
// would carry a read-only level out of its rule fails, and so does a
// read-only volume named in another case than the one on disk.
func TestLiveNestedVolumesKeepEachLevel(t *testing.T) {
	storeDir := liveStore(t, false)
	p := filepath.Join(homeTempDir(t), "P")
	ro, rw2, ro2 := filepath.Join(p, "x", "ro"), filepath.Join(p, "x", "ro", "rw2"), filepath.Join(p, "x", "ro", "rw2", "m", "ro2")
	if err := os.MkdirAll(ro2, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"p": p, "x": filepath.Join(p, "x"), "ro": ro, "rw2": rw2, "m": filepath.Dir(ro2), "ro2": ro2}
	for _, d := range files {
		if err := os.WriteFile(filepath.Join(d, "f"), []byte("orig\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The read-only level under p is named in lower case.
	lowerRO := filepath.Join(filepath.Dir(p), "p", "x", "ro")
	script := `
w() { if echo w > "$2/f" 2>/dev/null; then echo "$1=0"; else echo "$1=1"; fi; }
w p "$1"; w x "$1/x"; w ro "$1/x/ro"; w rw2 "$1/x/ro/rw2"; w m "$1/x/ro/rw2/m"; w ro2 "$1/x/ro/rw2/m/ro2"
mv "$1/x" "$1/x2" 2>/dev/null; echo "mvx=$?"
mv "$1/x/ro/rw2/m" "$1/x/ro/rw2/m2" 2>/dev/null; echo "mvm=$?"
mv "$1/x/ro/rw2" "$1/rw2" 2>/dev/null; echo "mvrw2=$?"
mkdir "$1/x/new" 2>/dev/null; echo "mkdir=$?"
ln "$1/x/ro/f" "$1/hl" 2>/dev/null; echo "link=$?"
`
	_, _, log, status := liveScript(t, storeDir, "nested",
		[]string{"-v", p, "-v", lowerRO + ":ro", "-v", rw2, "-v", ro2 + ":ro"}, script, p)
	if status != 0 {
		t.Fatalf("script exited %d:\n%s", status, log)
	}
	got := logValues(log)
	for key, want := range map[string]string{
		"p": "0", "x": "0", "ro": "1", "rw2": "0", "m": "0", "ro2": "1",
		"mvx": "1", "mvm": "1", "mvrw2": "1", "mkdir": "0", "link": "1",
	} {
		if got[key] != want {
			t.Errorf("%s = %q, want %s (0 is a success)", key, got[key], want)
		}
	}
	for name, d := range files {
		data, err := os.ReadFile(filepath.Join(d, "f"))
		if err != nil {
			t.Fatal(err)
		}
		readOnly := name == "ro" || name == "ro2"
		if wrote := string(data) == "w\n"; wrote == readOnly {
			t.Errorf("%s/f holds %q; read-only %v", name, data, readOnly)
		}
	}
	if _, err := os.Stat(filepath.Join(p, "x", "ro", "rw2", "m", "ro2")); err != nil {
		t.Errorf("the read-only level moved: %v", err)
	}
}

func TestLiveEnvironmentIsFiltered(t *testing.T) {
	storeDir := liveStore(t, false)
	t.Setenv("HULL_TEST_SECRET", "do-not-pass")
	s, state, log, status := liveScript(t, storeDir, "env", nil, `/usr/bin/env`)
	if status != 0 {
		t.Fatalf("env exited %d:\n%s", status, log)
	}
	got := logValues(log)
	if _, ok := got["HULL_TEST_SECRET"]; ok || strings.Contains(log, "do-not-pass") {
		t.Errorf("HULL_TEST_SECRET reached the process:\n%s", log)
	}
	if want := realOf(t, processHomeDir(s, state.ID)); got["HOME"] != want {
		t.Errorf("HOME = %q, want the instance home %s", got["HOME"], want)
	}
}

// The environment is set inside the sandbox, so a loader variable given with
// --env reaches the command, and dyld honours it there; sandbox-exec, which
// runs before the profile, never sees it (TestProcessRunEnvReachesOnlyTheCommand).
// The probe is not a system binary, which dyld would strip DYLD_* from.
func TestLiveLoaderVariableReachesTheCommand(t *testing.T) {
	storeDir := liveStore(t, false)
	bin, err := buildC(t, "envprobe", `#include <stdio.h>
#include <stdlib.h>
static const char *or_unset(const char *v) { return v ? v : "unset"; }
int main(void) {
	printf("dyld=%s\nmalloc=%s\n", or_unset(getenv("DYLD_PRINT_LIBRARIES")), or_unset(getenv("MallocStackLogging")));
	return 0;
}
`)
	if err != nil {
		t.Skip(err)
	}
	_, state := liveRun(t, storeDir, "loader", "--env", "DYLD_PRINT_LIBRARIES=1", "--env", "MallocStackLogging=1",
		"--exec-host", bin)
	if _, ok := reap(state.PID, liveWait); !ok {
		t.Fatalf("the probe did not exit within %v", liveWait)
	}
	log := readLog(t, state)
	got := logValues(log)
	if got["dyld"] != "1" || got["malloc"] != "1" {
		t.Errorf("the command's DYLD_PRINT_LIBRARIES %q, MallocStackLogging %q; want both 1:\n%s",
			got["dyld"], got["malloc"], log)
	}
	if !strings.Contains(log, "dyld[") || !strings.Contains(log, "/usr/lib/libSystem.B.dylib") {
		t.Errorf("dyld printed no libraries for the command:\n%s", log)
	}
}
