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

//go:build windows

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/brig-sh/hull/internal/netgw"
	"github.com/brig-sh/hull/pkg/store"
	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"golang.org/x/sys/windows"
)

// The live tests run hull for real: an AppContainer profile per instance, its
// access entries, its job and its relay. hull is this test binary, run again
// with liveAsHullEnv; the command in the test image is this binary too, run
// with liveProbeEnv, and it reports what it could do (liveProbe).
const (
	liveAsHullEnv = "HULL_TEST_AS_HULL"
	liveProbeEnv  = "HULL_LIVE_PROBE"
)

// liveProbe runs each check of args, "kind:target", and prints
// "kind:target ALLOWED" or "kind:target DENIED (<error>)".
func liveProbe(args []string) int {
	for _, a := range args {
		kind, target, _ := strings.Cut(a, ":")
		var err error
		switch kind {
		case "write":
			err = os.WriteFile(target, []byte("probe"), 0o600)
		case "writeenv":
			v, rest, _ := strings.Cut(target, ":")
			err = os.WriteFile(os.Getenv(v)+rest, []byte("probe"), 0o600)
		case "list":
			_, err = os.ReadDir(target)
		case "read":
			_, err = os.ReadFile(target)
		case "tcp", "relay":
			if kind == "relay" {
				target = net.JoinHostPort(os.Getenv("HULL_LOOPBACK_ADDR"), target)
			}
			var c net.Conn
			if c, err = net.DialTimeout("tcp", target, 4*time.Second); err == nil {
				buf := make([]byte, 32)
				_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
				n, _ := c.Read(buf)
				fmt.Printf("%s said %s\n", a, strings.TrimSpace(string(buf[:n])))
				_ = c.Close()
			}
		case "unix":
			var c net.Conn
			if c, err = net.DialTimeout("unix", target, 4*time.Second); err == nil {
				_ = c.Close()
			}
		case "http-get":
			var code int
			if code, err = probeHTTPGet(target); err == nil {
				fmt.Printf("%s status=%d\n", a, code)
			}
		case "direct-proxy":
			err = probeDirectProxy()
		case "appcontainer":
			in, ierr := appcontainer.InAppContainer()
			fmt.Printf("appcontainer=%v\n", in)
			err = ierr
		case "child-sleep":
			self, _ := os.Executable()
			c := exec.Command(self, "sleep:"+target)
			c.Env = append(os.Environ(), liveProbeEnv+"=1")
			c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err = c.Start(); err == nil {
				fmt.Printf("child=%d\n", c.Process.Pid)
			}
		case "sleep":
			n, _ := strconv.Atoi(target)
			time.Sleep(time.Duration(n) * time.Second)
			continue
		case "exit":
			n, _ := strconv.Atoi(target)
			return n
		default:
			err = fmt.Errorf("unknown check %q", kind)
		}
		if err == nil {
			fmt.Printf("%s ALLOWED\n", a)
		} else {
			fmt.Printf("%s DENIED (%v)\n", a, err)
		}
	}
	return 0
}

// liveSkip skips a live test where Windows has no AppContainers.
func liveSkip(t *testing.T) {
	t.Helper()
	if err := appcontainer.Available(); err != nil {
		t.Skip(err)
	}
}

// liveHull runs hull with args against storeDir and returns what it printed.
func liveHull(t *testing.T, storeDir string, args ...string) (string, error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, self, append([]string{"--store-dir", storeDir}, args...)...)
	c.Env = append(os.Environ(), liveAsHullEnv+"=1")
	out, err := c.CombinedOutput()
	return string(out), err
}

// checkLine fails unless out holds the probe's verdict on check.
func checkLine(t *testing.T, out, check string, allowed bool) {
	t.Helper()
	want := check + " DENIED"
	if allowed {
		want = check + " ALLOWED"
	}
	if !strings.Contains(out, want) {
		t.Errorf("want %q in:\n%s", want, out)
	}
}

// windowsLayer is a Windows container layer holding the files under Files/
// and an empty registry hive, as a real one has.
func windowsLayer(t *testing.T, files map[string][]byte) v1.Layer {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	add := func(h *tar.Header, body []byte) {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add(&tar.Header{Name: "Files/", Typeflag: tar.TypeDir, Mode: 0o755}, nil)
	add(&tar.Header{Name: "Hives/", Typeflag: tar.TypeDir, Mode: 0o755}, nil)
	add(&tar.Header{Name: "Hives/Software_Delta", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}, []byte("regf"))
	for p, body := range files {
		add(&tar.Header{Name: "Files/" + p, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}, body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data := b.Bytes()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

// serveProbeIndex serves an index with a windows/amd64 image whose command
// is this test binary, run as the probe, and a linux/amd64 sibling, and
// returns the reference. withWindows false leaves the Windows entry out.
func serveProbeIndex(t *testing.T, withWindows bool) string {
	t.Helper()
	return serveProbeImages(t, withWindows, []string{`C:\probe\probe.exe`})
}

// serveProbeImages is serveProbeIndex with the images' entrypoint. A nil
// one makes images that name no command.
func serveProbeImages(t *testing.T, withWindows bool, entrypoint []string) string {
	t.Helper()
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dockerConfig)
	srv := httptest.NewServer(registry.New(registry.Logger(stdlog.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(u.Host+"/hull/probe:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	build := func(osName string) v1.Image {
		img, err := mutate.AppendLayers(empty.Image, windowsLayer(t, map[string][]byte{"probe/probe.exe": exe}))
		if err != nil {
			t.Fatal(err)
		}
		img, err = mutate.ConfigFile(img, &v1.ConfigFile{
			OS: osName, Architecture: "amd64",
			Config: v1.Config{
				Entrypoint: entrypoint,
				Env:        []string{liveProbeEnv + "=1", `PATH=C:\probe`},
				WorkingDir: `C:\probe`,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	adds := []mutate.IndexAddendum{{Add: build("linux"), Descriptor: v1.Descriptor{
		Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}}}
	if withWindows {
		adds = append(adds, mutate.IndexAddendum{Add: build("windows"), Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "windows", Architecture: "amd64"}}})
	}
	if err := remote.WriteIndex(ref, mutate.AppendManifests(empty.Index, adds...)); err != nil {
		t.Fatalf("push index: %v", err)
	}
	return ref.String()
}

// hostService listens on a host loopback port and answers each connection
// with word.
func hostService(t *testing.T, word string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte(word + "\n"))
			_ = c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// unixService listens on an AF_UNIX socket in a directory the instance is
// not given.
func unixService(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "other.sock")
	ln, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return p
}

func liveRecord(t *testing.T, storeDir, id string) *store.InstanceState {
	t.Helper()
	out, err := liveHull(t, storeDir, "inspect", id)
	if err != nil {
		t.Fatalf("inspect %s: %v\n%s", id, err, out)
	}
	var rec store.InstanceState
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("inspect %s: %v\n%s", id, err, out)
	}
	return &rec
}

// The run's whole boundary, from inside: the image's command runs in an
// AppContainer, writes its home and its read-write volume and nothing else,
// reads neither the user's profile nor another instance's home, reaches
// no network, no host loopback port directly, the allowed port through the
// relay and not another, and no AF_UNIX socket but its relay's.
func TestLiveAppContainerBoundary(t *testing.T) {
	liveSkip(t)
	ref := serveProbeIndex(t, true)
	// The relay's sockets live in the store, and an AF_UNIX path has 108
	// bytes: t.TempDir() carries the test's name and is too long.
	storeDir, err := os.MkdirTemp("", "hl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(storeDir) })
	base := t.TempDir()
	rw, ro, outside := filepath.Join(base, "rw"), filepath.Join(base, "ro"), filepath.Join(base, "outside")
	for _, d := range []string{rw, ro, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ro, "r.txt"), []byte("r"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowed := hostService(t, "allowed")
	other := hostService(t, "other")
	otherSock := unixService(t, outside)
	profile, _ := os.UserHomeDir()

	if out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "neighbour", ref, "sleep:300"); err != nil {
		t.Fatalf("run neighbour: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "neighbour") })
	neighbourHome := filepath.Join(storeDir, "instances", "neighbour", "home")

	out, err := liveHull(t, storeDir, "run", "--isolation", "process", "--name", "box",
		"--allow-loopback-port", strconv.Itoa(allowed), "-v", rw, "-v", ro+":ro", ref,
		"appcontainer:", "writeenv:USERPROFILE:\\home.txt", "writeenv:TEMP:\\tmp.txt",
		"write:"+filepath.Join(rw, "w.txt"), "read:"+filepath.Join(ro, "r.txt"), "write:"+filepath.Join(ro, "x.txt"),
		"write:"+filepath.Join(outside, "o.txt"), "list:"+profile, "list:"+neighbourHome,
		"write:"+filepath.Join(neighbourHome, "n.txt"), "write:"+filepath.Join(storeDir, "s.txt"),
		"tcp:1.1.1.1:443", "tcp:127.0.0.1:"+strconv.Itoa(allowed), "tcp:127.0.0.1:"+strconv.Itoa(other),
		"relay:"+strconv.Itoa(allowed), "relay:"+strconv.Itoa(other), "unix:"+otherSock)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "box") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	t.Logf("what the command could do:\n%s", out)
	if !strings.Contains(out, "appcontainer=true") {
		t.Errorf("the command is not in an AppContainer:\n%s", out)
	}
	checkLine(t, out, "writeenv:USERPROFILE:\\home.txt", true)
	checkLine(t, out, "writeenv:TEMP:\\tmp.txt", true)
	checkLine(t, out, "write:"+filepath.Join(rw, "w.txt"), true)
	checkLine(t, out, "read:"+filepath.Join(ro, "r.txt"), true)
	checkLine(t, out, "write:"+filepath.Join(ro, "x.txt"), false)
	checkLine(t, out, "write:"+filepath.Join(outside, "o.txt"), false)
	checkLine(t, out, "list:"+profile, false)
	checkLine(t, out, "list:"+neighbourHome, false)
	checkLine(t, out, "write:"+filepath.Join(neighbourHome, "n.txt"), false)
	checkLine(t, out, "write:"+filepath.Join(storeDir, "s.txt"), false)
	checkLine(t, out, "tcp:1.1.1.1:443", false)
	checkLine(t, out, "tcp:127.0.0.1:"+strconv.Itoa(allowed), false)
	checkLine(t, out, "tcp:127.0.0.1:"+strconv.Itoa(other), false)
	checkLine(t, out, "relay:"+strconv.Itoa(allowed), true)
	if !strings.Contains(out, "relay:"+strconv.Itoa(allowed)+" said allowed") {
		t.Errorf("the relay did not reach the host's service:\n%s", out)
	}
	checkLine(t, out, "relay:"+strconv.Itoa(other), false)
	checkLine(t, out, "unix:"+otherSock, false)
}

// A detached instance's whole tree goes with a stop, a child of the command
// among it; an exec runs in the same AppContainer; rm takes back every
// access entry and the profile.
func TestLiveAppContainerLifecycle(t *testing.T) {
	liveSkip(t)
	ref := serveProbeIndex(t, true)
	storeDir := filepath.Join(t.TempDir(), "store")
	vol := t.TempDir()
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "life", "-v", vol, ref,
		"child-sleep:300", "sleep:300")
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "life") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	rec := liveRecord(t, storeDir, "life")
	if rec.Isolation != "process" || rec.AppContainer == "" || rec.PID <= 0 {
		t.Fatalf("record: %+v", rec)
	}
	// Every process instance has a loopback address, ports or not, and it is
	// never the host's 127.0.0.1.
	if ip := net.ParseIP(rec.LoopbackAddr); ip == nil || !ip.IsLoopback() || rec.LoopbackAddr == "127.0.0.1" {
		t.Errorf("loopbackAddr = %q, want an address of the instance's own in 127.0.0.0/8", rec.LoopbackAddr)
	}
	var child int
	deadline := time.Now().Add(20 * time.Second)
	for child == 0 && time.Now().Before(deadline) {
		logs, _ := liveHull(t, storeDir, "logs", "life")
		for _, line := range strings.Split(logs, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "child="); ok {
				child, _ = strconv.Atoi(v)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if child == 0 {
		t.Fatal("the command never reported its child")
	}
	out, err = liveHull(t, storeDir, "exec", "life", `C:\probe\probe.exe`, "appcontainer:", "write:"+filepath.Join(vol, "e.txt"))
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, out)
	}
	if !strings.Contains(out, "appcontainer=true") {
		t.Errorf("the exec is not in an AppContainer:\n%s", out)
	}
	checkLine(t, out, "write:"+filepath.Join(vol, "e.txt"), true)

	if out, err := liveHull(t, storeDir, "stop", "life"); err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	for _, pid := range []int{rec.PID, child} {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
		if err != nil {
			continue
		}
		ev, _ := windows.WaitForSingleObject(h, 5000)
		_ = windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Errorf("process %d of the instance outlived the stop", pid)
		}
	}

	sid, err := appcontainer.DeriveSID(rec.AppContainer)
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(storeDir, "images")
	entries, _ := os.ReadDir(image)
	var rootfs string
	for _, e := range entries {
		if p := filepath.Join(image, e.Name(), "rootfs"); isDir(p) {
			rootfs = p
		}
	}
	for _, p := range []string{rootfs, vol} {
		if has, err := appcontainer.HasEntry(p, sid); err != nil || !has {
			t.Fatalf("before rm, %s has no entry for the instance: %v, %v", p, has, err)
		}
	}
	if out, err := liveHull(t, storeDir, "rm", "life"); err != nil {
		t.Fatalf("rm: %v\n%s", err, out)
	}
	for _, p := range []string{rootfs, vol} {
		if has, err := appcontainer.HasEntry(p, sid); err != nil || has {
			t.Errorf("after rm, %s still has an entry for the instance: %v, %v", p, has, err)
		}
	}
	local, _ := os.UserCacheDir()
	if _, err := os.Stat(filepath.Join(local, "Packages", rec.AppContainer)); err == nil {
		t.Errorf("the AppContainer profile %s is still there after rm", rec.AppContainer)
	}
}

// An image whose index has no windows/amd64 entry is refused, by its
// platforms, before anything runs.
func TestLiveAppContainerRefusesALinuxOnlyImage(t *testing.T) {
	liveSkip(t)
	ref := serveProbeIndex(t, false)
	storeDir := filepath.Join(t.TempDir(), "store")
	out, err := liveHull(t, storeDir, "run", "--isolation", "process", "--name", "lin", ref)
	if err == nil || !strings.Contains(out, "linux/amd64") || !strings.Contains(out, "windows/amd64") {
		t.Fatalf("run of a linux-only image: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(storeDir, "instances", "lin")); !os.IsNotExist(err) {
		t.Errorf("a refused run left its instance directory: %v", err)
	}
}

// An --exec-host binary runs in place, in the AppContainer, and an exec is
// refused once the file at its path is no longer the one the run recorded.
func TestLiveAppContainerExecHost(t *testing.T) {
	liveSkip(t)
	storeDir := filepath.Join(t.TempDir(), "store")
	tools := filepath.Join(t.TempDir(), "tools")
	if err := os.Mkdir(tools, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tools, "probe.exe")
	if err := os.WriteFile(bin, exe, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "host",
		"--env", liveProbeEnv+"=1", "--exec-host", bin, "--", "sleep:300")
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "host") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	rec := liveRecord(t, storeDir, "host")
	if !appcontainer.SamePath(rec.HostBinary, bin) || !strings.HasPrefix(rec.HostBinaryDigest, "sha256:") {
		t.Fatalf("record: %+v", rec)
	}
	out, err = liveHull(t, storeDir, "exec", "--env", liveProbeEnv+"=1", "host", bin, "appcontainer:",
		"write:"+filepath.Join(tools, "x.txt"))
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, out)
	}
	if !strings.Contains(out, "appcontainer=true") {
		t.Errorf("the exec is not in an AppContainer:\n%s", out)
	}
	checkLine(t, out, "write:"+filepath.Join(tools, "x.txt"), false)

	// A running image cannot be written, but its name can be moved: put
	// another file at the path.
	if err := os.Rename(bin, filepath.Join(tools, "old.exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, append(exe, 0), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err = liveHull(t, storeDir, "exec", "--env", liveProbeEnv+"=1", "host", bin, "appcontainer:")
	if err == nil || !strings.Contains(out, "changed since the run recorded it") {
		t.Fatalf("exec after the binary changed: %v\n%s", err, out)
	}
}

// liveShortStore is a store whose relay socket paths fit AF_UNIX's 108
// bytes. t.TempDir() carries the test's name and is too long.
func liveShortStore(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// liveWaitStatus waits until inspect reports id with status want.
func liveWaitStatus(t *testing.T, storeDir, id, want string, within time.Duration) *store.InstanceState {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		rec := liveRecord(t, storeDir, id)
		if string(rec.Status) == want {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("instance %s is %s after %v, want %s", id, rec.Status, within, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// An image that names no command runs under hull's init, which idles, so
// the instance stays up for hull exec. Without the init there is nothing to
// run. The init passes the command's own exit status on.
func TestLiveInitNoCommandWindows(t *testing.T) {
	liveSkip(t)
	ref := serveProbeImages(t, true, nil)
	storeDir := liveShortStore(t)
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "idle", ref)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "idle") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	time.Sleep(2 * time.Second)
	rec := liveWaitStatus(t, storeDir, "idle", "running", 5*time.Second)
	if rec.Init != initHull || rec.PID <= 0 {
		t.Fatalf("record: init %q, pid %d; want hull's init running", rec.Init, rec.PID)
	}
	out, err = liveHull(t, storeDir, "exec", "idle", `C:\probe\probe.exe`, "appcontainer:")
	if err != nil || !strings.Contains(out, "appcontainer=true") {
		t.Fatalf("exec in an idle instance: %v\n%s", err, out)
	}

	out, err = liveHull(t, storeDir, "run", "--isolation", "process", "--init", "none", "--name", "bare", ref)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "bare") })
	if err == nil || !strings.Contains(out, "names no command") {
		t.Errorf("--init none with no command: %v\n%s", err, out)
	}

	ref = serveProbeIndex(t, true)
	out, err = liveHull(t, storeDir, "run", "--isolation", "process", "--name", "status", ref, "exit:3")
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "status") })
	if err == nil || !strings.Contains(out, "exited with status 3") {
		t.Errorf("a command that exits 3 under the init: %v\n%s", err, out)
	}
	if rec := liveRecord(t, storeDir, "status"); rec.ExitCode == nil || *rec.ExitCode != 3 {
		t.Errorf("recorded exit code %v, want 3", rec.ExitCode)
	}
}

// A stop of an idle init ends the instance at once: the job ends the init,
// which has no grace period of its own.
func TestLiveInitStopWindows(t *testing.T) {
	liveSkip(t)
	ref := serveProbeImages(t, true, nil)
	storeDir := liveShortStore(t)
	out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "quick", ref)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "quick") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	rec := liveWaitStatus(t, storeDir, "quick", "running", 5*time.Second)
	start := time.Now()
	out, err = liveHull(t, storeDir, "stop", "quick")
	took := time.Since(start)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	t.Logf("stop took %v", took)
	if took > time.Second {
		t.Errorf("stop took %v, want under 1s", took)
	}
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(rec.PID)); err == nil {
		ev, _ := windows.WaitForSingleObject(h, 0)
		_ = windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Errorf("the init, pid %d, outlived the stop", rec.PID)
		}
	}
	if rec := liveRecord(t, storeDir, "quick"); rec.Status != "stopped" {
		t.Errorf("status after stop = %s", rec.Status)
	}
}

// The gateway the live proxy tests join. It allows liveProxyHost, a --host
// record for 127.0.0.1, and denies everything else.
var (
	liveProxyNetOnce sync.Once
	liveProxyNet     *netgw.Network
	liveProxyNetErr  error
)

// liveProxyHost is the name the live proxy tests reach the upstream at.
// Go's clients send a request for a loopback address past the proxy, so the
// upstream needs a name.
const liveProxyHost = "web.hull.test"

// liveDeniedURL is a target the live gateway's policy refuses.
const liveDeniedURL = "http://192.0.2.1/"

func liveProxyNetwork(t *testing.T) *netgw.Network {
	t.Helper()
	liveProxyNetOnce.Do(func() {
		var policy *netgw.Policy
		policy, liveProxyNetErr = netgw.ParseEgressPolicy("deny", []string{"host=" + liveProxyHost}, nil)
		if liveProxyNetErr != nil {
			return
		}
		liveProxyNet, liveProxyNetErr = netgw.New(netgw.Config{
			MTU:               1500,
			Subnet:            "10.88.0.0/24",
			GatewayIP:         "10.88.0.1",
			GatewayMacAddress: "5a:94:ef:e4:0c:de",
			Egress:            policy,
			DNSZones: []gvntypes.Zone{{
				Name:    "hull.test.",
				Records: []gvntypes.Record{{Name: "web", IP: net.ParseIP("127.0.0.1")}},
			}},
		})
	})
	if liveProxyNetErr != nil {
		t.Fatalf("netgw.New: %v", liveProxyNetErr)
	}
	return liveProxyNet
}

// liveProxyUpstream serves 200 on a host loopback port and returns the URL
// an instance fetches it at through the gateway.
func liveProxyUpstream(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "upstream\n")
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + net.JoinHostPort(liveProxyHost, u.Port()) + "/"
}

// A process instance with --gateway-sock reaches the network only through
// its proxy member, which applies the gateway's policy. The member lives as
// long as the instance: it is gone once a foreground run ends, and once a
// detached instance is stopped or removed.
func TestLiveProxyWindows(t *testing.T) {
	liveSkip(t)
	vn := liveProxyNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	allowed := liveProxyUpstream(t)
	ref := serveProbeIndex(t, true)
	storeDir := liveShortStore(t)

	t.Run("foreground", func(t *testing.T) {
		out, err := liveHull(t, storeDir, "run", "--isolation", "process", "--name", "pfg", "--gateway-sock", sock,
			ref, "http-get:"+allowed, "http-get:"+liveDeniedURL)
		t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "pfg") })
		if err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		t.Logf("what the command got:\n%s", out)
		if !strings.Contains(out, "http-get:"+allowed+" status=200") {
			t.Errorf("the allowed fetch did not get 200:\n%s", out)
		}
		if !strings.Contains(out, "http-get:"+liveDeniedURL+" status=403") {
			t.Errorf("the denied fetch did not get 403:\n%s", out)
		}
		awaitProxyMembers(t, vn, "pfg", 0, 5*time.Second)
	})

	t.Run("detached", func(t *testing.T) {
		out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "pdt", "--gateway-sock", sock,
			ref, "http-get:"+allowed, "sleep:300")
		t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "pdt") })
		if err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		awaitProxyMembers(t, vn, "pdt", 1, 10*time.Second)
		rec := liveRecord(t, storeDir, "pdt")
		if !strings.HasPrefix(rec.ProxyAddr, rec.LoopbackAddr+":") || rec.GatewaySocket != sock {
			t.Errorf("record: proxyAddr %q, loopbackAddr %q, gatewaySocket %q", rec.ProxyAddr, rec.LoopbackAddr,
				rec.GatewaySocket)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			logs, _ := liveHull(t, storeDir, "logs", "pdt")
			if strings.Contains(logs, "status=200") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the detached command never got 200:\n%s", logs)
			}
			time.Sleep(200 * time.Millisecond)
		}
		out, err = liveHull(t, storeDir, "exec", "pdt", `C:\probe\probe.exe`, "http-get:"+liveDeniedURL)
		if err != nil || !strings.Contains(out, "status=403") {
			t.Errorf("exec of a denied fetch: %v\n%s", err, out)
		}
		if out, err := liveHull(t, storeDir, "stop", "pdt"); err != nil {
			t.Fatalf("stop: %v\n%s", err, out)
		}
		awaitProxyMembers(t, vn, "pdt", 0, 5*time.Second)
	})

	t.Run("rm", func(t *testing.T) {
		out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "prm", "--gateway-sock", sock,
			ref, "sleep:300")
		t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "prm") })
		if err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		awaitProxyMembers(t, vn, "prm", 1, 10*time.Second)
		if out, err := liveHull(t, storeDir, "rm", "--force", "prm"); err != nil {
			t.Fatalf("rm: %v\n%s", err, out)
		}
		awaitProxyMembers(t, vn, "prm", 0, 5*time.Second)
	})
}

// The gateway listens on the host's 127.0.0.1, which the AppContainer
// cannot reach, so the instance gets to the proxy only through its relay.
func TestLiveProxyDirectDeniedWindows(t *testing.T) {
	liveSkip(t)
	vn := liveProxyNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	allowed := liveProxyUpstream(t)
	ref := serveProbeIndex(t, true)
	storeDir := liveShortStore(t)
	out, err := liveHull(t, storeDir, "run", "--isolation", "process", "--name", "pdirect", "--gateway-sock", sock,
		ref, "direct-proxy:", "http-get:"+allowed)
	t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "pdirect") })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	t.Logf("what the command got:\n%s", out)
	checkLine(t, out, "direct-proxy:", false)
	if !strings.Contains(out, "http-get:"+allowed+" status=200") {
		t.Errorf("the fetch through the relay did not get 200:\n%s", out)
	}
}
