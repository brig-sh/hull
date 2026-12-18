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

// Live proof of the paths that reach past the file rules: a daemon or an
// IPC object outside the sandbox that answers for the caller, and the store,
// which is closed whole, not only its instances directory.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sysvScript tries to create a SysV shared memory segment, a semaphore set and
// a message queue, prints kind=created and removes each one it made, or
// kind=denied:errno. perl has the calls built in, so no compiler is needed.
const sysvScript = `for my $k (qw(shm sem msg)) {
	my $id = $k eq "shm" ? shmget(0, 4096, 01600) : $k eq "sem" ? semget(0, 1, 01600) : msgget(0, 01600);
	if (!defined $id) { print "$k=denied:", $! + 0, "\n"; next }
	my $rm = $k eq "shm" ? shmctl($id, 0, 0) : $k eq "sem" ? semctl($id, 0, 0, 0) : msgctl($id, 0, 0);
	print "$k=created\n", "${k}rm=", ($rm ? "ok" : "failed"), "\n";
}`

// SysV IPC is denied entirely, creation included: an object the process made
// and could not remove would hold one of the system's few slots past the
// instance, and an object an unsandboxed process made answers to its key.
func TestLiveSysVIPCDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	out, err := exec.Command("/usr/bin/perl", "-e", sysvScript).CombinedOutput()
	if err != nil {
		t.Skipf("perl outside the sandbox: %v\n%s", err, out)
	}
	outside := logValues(string(out))
	_, _, log, _ := liveScript(t, storeDir, "sysvnew", nil, `/usr/bin/perl -e "$1"`, sysvScript)
	inside := logValues(log)
	for _, k := range []string{"shm", "sem", "msg"} {
		if outside[k] != "created" {
			t.Logf("%s: not created outside the sandbox either (%q); skipped", k, outside[k])
			continue
		}
		if !strings.HasPrefix(inside[k], "denied:") {
			t.Errorf("SysV %s inside the sandbox: %q, want its creation denied:\n%s", k, inside[k], log)
		}
	}

	t.Run("outside objects", func(t *testing.T) {
		bin := buildProbe(t)
		key := fmt.Sprintf("%d", 0x48000000+os.Getpid())
		for _, c := range []struct{ mk, rm, use string }{
			{"msgmk", "msgrm", "msg"},
			{"semmk", "semrm", "sem"},
		} {
			if out, err := exec.Command(bin, c.mk, key).CombinedOutput(); err != nil {
				t.Skipf("cannot create %s outside the sandbox: %v\n%s", c.use, err, out)
			}
			t.Cleanup(func() { _ = exec.Command(bin, c.rm, key).Run() })
			if got := probeOutside(t, bin, c.use, key); got["errno"] != "0" {
				t.Skipf("the object does not open outside the sandbox either: errno %s", got["errno"])
			}
			_, _, log, _ := liveScript(t, storeDir, c.use, nil, `"$1" "$2" "$3"`, bin, c.use, key)
			if got := logValues(log)["errno"]; got == "" || got == "0" {
				t.Errorf("%s %s inside the sandbox: errno %q, want a failure:\n%s", c.use, key, got, log)
			}
		}
	})
}

// POSIX shared memory and semaphores the process makes for itself work, as
// Python's multiprocessing needs them: a lock and a queue are made and used.
func TestLivePOSIXIPCWorksInside(t *testing.T) {
	storeDir := liveStore(t, false)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	// /usr/bin/python3 is a shim that finds the developer tools' python
	// through xcrun, which keeps a cache in the user's temporary directory,
	// closed to an instance. The interpreter itself is what is under test, so
	// it is asked outside the sandbox where it is and where its library is.
	out, err := exec.Command(python, "-c",
		"import os, sys; print(os.path.realpath(sys.executable)); print(os.path.realpath(sys.base_prefix))").Output()
	where := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(where) != 2 {
		t.Skipf("python3 outside the sandbox: %q, %v", out, err)
	}
	python = where[0]
	const prog = `import multiprocessing as m; l=m.Lock(); q=m.Queue(); q.put(1); print(q.get())`
	if out, err := exec.Command(python, "-c", prog).Output(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skipf("python3 outside the sandbox: %q, %v", out, err)
	}
	// Developer tools installed under the home, as Xcode in ~/Applications
	// is, are closed with the home: the run opens them as a read-only
	// volume, the directory that holds the interpreter and its library.
	var flags []string
	if home, err := os.UserHomeDir(); err == nil {
		if home, err = filepath.EvalSymlinks(home); err == nil && pathUnder(home, python) {
			flags = []string{"-v", commonDir(python, where[1]) + ":ro"}
		}
	}
	_, _, log, status := liveScript(t, storeDir, "posixipc", flags, `"$1" -c "$2" 2>&1; echo "rc=$?"`, python, prog)
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if status != 0 || logValues(log)["rc"] != "0" || !slices.Contains(lines, "1") {
		t.Errorf("multiprocessing inside the sandbox: status %d:\n%s", status, log)
	}
}

// commonDir is the deepest directory that holds both a and b, clean absolute
// paths.
func commonDir(a, b string) string {
	ca, cb := pathComponents(a), pathComponents(b)
	n := 0
	for n < len(ca) && n < len(cb) && ca[n] == cb[n] {
		n++
	}
	if n == len(ca) && len(ca) == len(cb) {
		n-- // a and b are the same path: its directory holds both
	}
	return "/" + filepath.Join(ca[:max(n, 0)]...)
}

// The raw device of an attached volume is readable by the user, and holds the
// bytes of every file on it, so a closed store is open through it.
func TestLiveRawDiskDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	bin := buildProbe(t)
	devs, _ := filepath.Glob("/dev/rdisk*")
	dev := ""
	for _, d := range devs {
		if probeOutside(t, bin, "open", d)["errno"] == "0" {
			dev = d
			break
		}
	}
	if dev == "" {
		t.Skip("no raw disk device is readable by this user")
	}
	_, _, log, _ := liveScript(t, storeDir, "rawdisk", nil, `"$1" open "$2"`, bin, dev)
	if got := logValues(log)["errno"]; got == "" || got == "0" {
		t.Errorf("open of %s inside the sandbox: errno %q, want a failure:\n%s", dev, got, log)
	}
}

// The sparse image behind a store outside the home is a file the user can
// read, and holds the bytes of the closed store.
func TestLiveStoreImageUnreadable(t *testing.T) {
	storeDir := liveStore(t, false)
	image := storeImagePath(storeDir, defaultStoreDir())
	if !strings.HasSuffix(image, ".sparseimage") {
		t.Skipf("unexpected image path %s", image)
	}
	if err := os.WriteFile(image, []byte("image\n"), 0o644); err != nil {
		t.Skipf("cannot place an image beside the store: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(image) })
	bin := buildProbe(t)
	if got := probeOutside(t, bin, "open", image); got["errno"] != "0" {
		t.Fatalf("%s outside the sandbox: errno %s", image, got["errno"])
	}
	_, _, log, _ := liveScript(t, storeDir, "image", nil, `"$1" open "$2"`, bin, image)
	if got := logValues(log)["errno"]; got == "" || got == "0" {
		t.Errorf("open of %s inside the sandbox: errno %q, want a failure:\n%s", image, got, log)
	}
}

// With the store outside the home and /Volumes, the images and the crash
// logs beside the instances are closed too.
func TestLiveStoreOutsideHomeUnreadable(t *testing.T) {
	storeDir := liveStore(t, false)
	other := filepath.Join(storeDir, "images", "sha256-other", "rootfs", "etc")
	crash := filepath.Join(storeDir, "compose", "crashlogs")
	for _, d := range []string{other, crash} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secrets := []string{filepath.Join(other, "secret"), filepath.Join(crash, "svc-1.1.log")}
	for _, f := range secrets {
		if err := os.WriteFile(f, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(f); err != nil || string(data) != "secret\n" {
			t.Fatalf("%s outside the sandbox: %q, %v", f, data, err)
		}
	}
	const script = `if cat "$1" >/dev/null 2>&1; then echo image=read; else echo image=denied; fi
if cat "$2" >/dev/null 2>&1; then echo crash=read; else echo crash=denied; fi`
	_, _, log, _ := liveScript(t, storeDir, "outside", nil, script, secrets[0], secrets[1])
	got := logValues(log)
	if got["image"] != "denied" || got["crash"] != "denied" {
		t.Errorf("another image %q, a crash log %q; want both denied:\n%s", got["image"], got["crash"], log)
	}
}
