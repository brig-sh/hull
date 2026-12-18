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

package store

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// helperEnv selects what TestHelperProcess does when the test binary is
// re-run as a second process: "store" holds the store lock, "staging"
// holds a staging directory lock. HULL_HELPER_DIR is the store root or the
// staging directory.
const helperEnv = "HULL_STORE_TEST_HELPER"

// TestHelperProcess is the second process of the lock tests. Run normally
// it does nothing. It prints "held" once it holds its lock and exits when
// its stdin closes, or when it is killed.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		t.Skip("helper process of the lock tests; started by them, not run on its own")
	}
	dir := os.Getenv("HULL_HELPER_DIR")
	switch mode {
	case "store":
		s, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := s.lockFile()
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
	case "staging":
		l, err := CreateStaging(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
	_, _ = os.Stdout.WriteString("held\n")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// startHelper re-runs the test binary as the helper and waits until it
// holds its lock. It returns the process and the pipe that releases it.
func startHelper(t *testing.T, mode, dir string) (*exec.Cmd, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, "HULL_HELPER_DIR="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	held := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == "held" {
				held <- true
				break
			}
		}
		// Keep draining so the helper never blocks on its stdout.
		for sc.Scan() {
		}
		held <- false
	}()
	select {
	case ok := <-held:
		if !ok {
			t.Fatal("helper exited without taking its lock")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("helper did not take its lock in 30s")
	}
	return cmd, func() { _ = stdin.Close() }
}

func TestWindowsStoreLockExcludesAnotherProcess(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	cmd, release := startHelper(t, "store", root)
	if err := tryStoreLock(s); err == nil {
		t.Fatal("the store lock was free while another process held it")
	} else if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("try-lock error = %v, want ERROR_LOCK_VIOLATION", err)
	}

	// A blocking lock waits for the holder and gets the lock once it lets go.
	got := make(chan error, 1)
	go func() {
		unlock, err := s.lockFile()
		if err == nil {
			unlock()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("lockFile returned %v while the other process held the lock", err)
	case <-time.After(500 * time.Millisecond):
	}
	release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("lockFile after release: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("lockFile did not return after the holder released the lock")
	}
	_ = cmd.Wait()
	if err := tryStoreLock(s); err != nil {
		t.Fatalf("the store lock is still held after the holder exited: %v", err)
	}
}

func TestWindowsStoreLockExcludesInProcessHandles(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lockFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := tryStoreLock(s); err == nil {
		t.Fatal("a second handle took the store lock while the first held it")
	}
	unlock()
	if err := tryStoreLock(s); err != nil {
		t.Fatalf("lock not released by unlock: %v", err)
	}
}

func TestWindowsStagingLockFollowsRenameAndRefusesSweeper(t *testing.T) {
	s := newTestStore(t)
	name := imageDirName(testDigest) + ".tmp-77"
	dir := filepath.Join(s.ImagesDir(), name)
	l, err := CreateStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := lockDir(dir, false); !errors.Is(err, ErrStagingInUse) {
		t.Fatalf("second lock = %v, want ErrStagingInUse", err)
	}
	if !s.StagingInFlight(name) {
		t.Fatal("a held staging directory is not reported in flight")
	}
	if removed, err := s.RemoveStagingDir(name); removed || !errors.Is(err, ErrStagingInUse) {
		t.Fatalf("RemoveStagingDir = %v, %v; want false, ErrStagingInUse", removed, err)
	}

	// The lock is on the directory, so it survives a rename of it.
	aside := filepath.Join(s.ImagesDir(), imageDirName(testDigest)+".old-77-x")
	if err := renameRetry(dir, aside); err != nil {
		t.Fatalf("renaming a locked staging directory: %v", err)
	}
	if _, err := lockDir(aside, false); !errors.Is(err, ErrStagingInUse) {
		t.Fatalf("lock after rename = %v, want ErrStagingInUse", err)
	}
	if removed, err := s.RemoveStagingDir(filepath.Base(aside)); removed || !errors.Is(err, ErrStagingInUse) {
		t.Fatalf("sweeping the renamed directory = %v, %v; want false, ErrStagingInUse", removed, err)
	}

	_ = l.Close()
	if removed, err := s.RemoveStagingDir(filepath.Base(aside)); err != nil || !removed {
		t.Fatalf("RemoveStagingDir after release = %v, %v", removed, err)
	}
}

func TestWindowsStagingLockWaitsForRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	first, err := CreateStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		l, err := lockDir(dir, true)
		if err == nil {
			_ = l.Close()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("a waiting lock returned %v while the first was held", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = first.Close()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting lock did not get the directory after the release")
	}
}

func TestWindowsStagingLockGoneAfterHolderIsKilled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "held")
	cmd, _ := startHelper(t, "staging", dir)
	if _, err := lockDir(dir, false); !errors.Is(err, ErrStagingInUse) {
		t.Fatalf("lock while another process holds it = %v, want ErrStagingInUse", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	var l *StagingLock
	var err error
	for range 50 {
		if l, err = lockDir(dir, false); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the staging lock outlived its killed holder: %v", err)
	}
	_ = l.Close()
}

// openBelow opens path with no sharing at all and returns its closer: the
// state a scanner or another program leaves a file in.
func openBelow(t *testing.T, path string) func() {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = windows.CloseHandle(h) }
}

func TestWindowsCommitImageWaitsForAnOpenFile(t *testing.T) {
	s := newTestStore(t)
	staging := plantStaging(t, s, filepath.Base(s.StagingDirFor(testDigest)))
	lock := holdStaging(t, staging)
	closeFile := openBelow(t, filepath.Join(staging, "rootfs", "layer"))
	go func() {
		time.Sleep(time.Second)
		closeFile()
	}()
	start := time.Now()
	if err := s.CommitImage(testDigest, staging, lock); err != nil {
		t.Fatalf("CommitImage with a file open for one second: %v", err)
	}
	took := time.Since(start)
	if took < 800*time.Millisecond {
		t.Fatalf("CommitImage took %s: it did not wait for the open file", took)
	}
	t.Logf("commit waited %s for a file held open for 1s", took)
	if _, err := os.Stat(filepath.Join(s.ImageDir(testDigest), "rootfs", "layer")); err != nil {
		t.Fatalf("published image missing: %v", err)
	}
}

func TestWindowsCommitImageNamesTheOpenFileOnTimeout(t *testing.T) {
	old := renameBudget
	renameBudget = 600 * time.Millisecond
	defer func() { renameBudget = old }()

	s := newTestStore(t)
	staging := plantStaging(t, s, filepath.Base(s.StagingDirFor(testDigest)))
	lock := holdStaging(t, staging)
	closeFile := openBelow(t, filepath.Join(staging, "rootfs", "layer"))
	defer closeFile()
	err := s.CommitImage(testDigest, staging, lock)
	if err == nil {
		t.Fatal("CommitImage succeeded with a file held open past the budget")
	}
	if !strings.Contains(err.Error(), staging) || !strings.Contains(err.Error(), "is open") {
		t.Fatalf("error does not name the path and the open file: %v", err)
	}
	t.Logf("error after the budget: %v", err)
	if _, statErr := os.Stat(staging); statErr != nil {
		t.Fatalf("a failed commit lost the staging directory: %v", statErr)
	}
}

// A rename the destination's list denies is refused with ERROR_ACCESS_DENIED
// as long as the budget lasts, and no open file is involved. The error after
// the budget names a denial as a cause, not only an open file.
//
// The rename runs impersonating this user with no privileges. An elevated
// administrator from an SSH session has SeRestorePrivilege enabled, and the
// rename then passes the destination's DACL whatever it denies.
func TestWindowsRenameRetryNamesALastingDenial(t *testing.T) {
	logBackupPrivileges(t)
	old := renameBudget
	renameBudget = 300 * time.Millisecond
	defer func() { renameBudget = old }()

	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(base, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	tok := unprivilegedImpersonationToken(t)
	defer func() { _ = tok.Close() }()

	// Control: the same token moves a file into a directory that does not
	// deny it, and back.
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	asRestricted(t, tok, func() {
		if err := renameRetry(src, filepath.Join(open, "dst")); err != nil {
			t.Errorf("control: rename as the unprivileged user: %v", err)
			return
		}
		if err := renameRetry(filepath.Join(open, "dst"), src); err != nil {
			t.Errorf("control: rename back as the unprivileged user: %v", err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}

	// 0x6 is FILE_ADD_FILE and FILE_ADD_SUBDIRECTORY: nothing may be moved in.
	setDACL(t, locked, "D:P(D;;0x6;;;"+sid+")(A;OICI;FA;;;"+sid+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", true)
	t.Cleanup(func() { restoreDACL(locked, sid) })

	asRestricted(t, tok, func() {
		err = renameRetry(src, filepath.Join(locked, "dst"))
	})
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("renameRetry into a directory that denies it = %v, want ERROR_ACCESS_DENIED", err)
	}
	if !strings.Contains(err.Error(), "access to it is denied") {
		t.Fatalf("the error does not name a denial as a possible cause: %v", err)
	}
	t.Logf("error after the budget: %v", err)
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("a refused rename lost the source: %v", statErr)
	}
}

func TestWindowsDigestDirNameRoundTrip(t *testing.T) {
	if got, want := imageDirName(testDigest), "sha256-"+strings.TrimPrefix(testDigest, "sha256:"); got != want {
		t.Fatalf("imageDirName = %q, want %q", got, want)
	}
	if got := imageDigestFromDirName(imageDirName(testDigest)); got != testDigest {
		t.Fatalf("round trip = %q, want %q", got, testDigest)
	}
	for _, other := range []string{"junk", "sha256-short", "sha256:" + strings.Repeat("a", 64), "x.tmp-1"} {
		if got := imageDigestFromDirName(other); got != other {
			t.Fatalf("imageDigestFromDirName(%q) = %q, want it unchanged", other, got)
		}
	}
	s := newTestStore(t)
	if strings.Contains(filepath.Base(s.ImageDir(testDigest)), ":") {
		t.Fatalf("image directory %s has a colon", s.ImageDir(testDigest))
	}
	staging := filepath.Base(s.StagingDirFor(testDigest))
	aside := filepath.Base(s.displacedImageDir(testDigest))
	for _, n := range []string{staging, aside} {
		if strings.Contains(n, ":") || !isStagingDir(n) {
			t.Fatalf("%q: has a colon or is not recognised as scaffolding", n)
		}
	}
	if Displaced(staging) || !Displaced(aside) {
		t.Fatalf("Displaced(%q) = %v, Displaced(%q) = %v", staging, Displaced(staging), aside, Displaced(aside))
	}
}

func TestWindowsStagingAndDisplacedDirsAreCreatedListedAndSwept(t *testing.T) {
	s := newTestStore(t)
	saveTestImage(t, s, "example.com/img:tag")
	staging := s.StagingDirFor(testDigest)
	l, err := CreateStaging(staging)
	if err != nil {
		t.Fatal(err)
	}
	aside := s.displacedImageDir(testDigest)
	if err := os.MkdirAll(aside, 0o700); err != nil {
		t.Fatal(err)
	}
	names, err := s.StagingDirs()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 {
		t.Fatalf("StagingDirs = %v, want the staging and the displaced directory", names)
	}
	images, err := s.ListImages()
	if err != nil || len(images) != 1 {
		t.Fatalf("ListImages = %v, %v: scaffolding must not list as an image", images, err)
	}
	dirs, err := s.ImageDirNames()
	if err != nil || len(dirs) != 1 || dirs[0] != testDigest {
		t.Fatalf("ImageDirNames = %v, %v; want the digest %s", dirs, err, testDigest)
	}

	// The staging directory is held, so the sweep leaves it and takes the other.
	removed, err := s.SweepStaging()
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != filepath.Base(aside) {
		t.Fatalf("SweepStaging removed %v, want only %s", removed, filepath.Base(aside))
	}
	_ = l.Close()
	removed, err = s.SweepStaging()
	if err != nil || len(removed) != 1 || removed[0] != filepath.Base(staging) {
		t.Fatalf("SweepStaging after release = %v, %v", removed, err)
	}
	if err := s.DeleteImage(testDigest); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsDirDiskUsageSumsSizes(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "g"), make([]byte, 24), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DirDiskUsage(dir); got != 1024 {
		t.Fatalf("DirDiskUsage = %d, want 1024", got)
	}
}

func TestWindowsDirDiskUsageCountsAHardLinkOnce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Skipf("hard links are not available here: %v", err)
	}
	if got := DirDiskUsage(dir); got != 5000 {
		t.Fatalf("DirDiskUsage with a hard link = %d, want 5000", got)
	}
}

func TestWindowsDirDiskUsageOfASparseFileIsItsAllocation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sparse")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var out uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), 0x900c4 /* FSCTL_SET_SPARSE */, nil, 0, nil, 0, &out, nil); err != nil {
		_ = f.Close()
		t.Skipf("the volume does not do sparse files: %v", err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 64<<10)
	for i := range data {
		data[i] = byte(i%251 + 1)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	got := DirDiskUsage(dir)
	t.Logf("a 1 GiB sparse file with 64 KiB written occupies %d bytes", got)
	if got >= 1<<30 || got == 0 {
		t.Fatalf("DirDiskUsage of a sparse file = %d, want its allocation (less than 1 GiB, not 0)", got)
	}
}

// A pull holds its staging directory locked while it writes image.json there,
// beside its final name and renamed over it. The lock's handle does not share
// write, and a rename given a full path opens the directory for write, so the
// control shows os.Rename refused; renameRetry renames by the bare name and is
// not.
func TestRenameRetryReplacesAFileInALockedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := lockDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	final := filepath.Join(dir, "image.json")
	tmp := filepath.Join(dir, "image.json.tmp-1")
	for _, f := range []struct{ path, data string }{{final, "old"}, {tmp, "new"}} {
		if err := os.WriteFile(f.path, []byte(f.data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(tmp, final); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("control: os.Rename in a locked directory = %v, want ERROR_SHARING_VIOLATION", err)
	}
	if err := renameRetry(tmp, final); err != nil {
		t.Fatalf("renameRetry in a locked directory: %v", err)
	}
	if got, err := os.ReadFile(final); err != nil || string(got) != "new" {
		t.Fatalf("image.json = %q, %v; want the new content", got, err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("the temporary name is still there: %v", err)
	}
	if err := WriteImageMetadata(dir, &ImageMetadata{Ref: "r/x:v1", Digest: testDigest}); err != nil {
		t.Fatalf("WriteImageMetadata in a locked directory: %v", err)
	}
}
