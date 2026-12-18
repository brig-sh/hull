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

package appcontainer

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The lock file is made with the token user as its owner and a protected
// DACL for the user, SYSTEM and Administrators alone: no other user can
// open it, so none can hold its lock.
func TestLockACLMakesAnOwnerOnlyFile(t *testing.T) {
	lock := filepath.Join(t.TempDir(), LockFile)
	unlock, err := lockACL(lock)
	if err != nil {
		t.Fatal(err)
	}
	unlock()

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(lock, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil || !owner.Equals(user.User.Sid) {
		t.Fatalf("owner = %v, %v; want the token user %s", owner, err, user.User.Sid)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Error("the DACL is not protected: it would take the parent's entries")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("DACL = %v, %v", dacl, err)
	}
	var got []string
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Errorf("entry %d is of type %d", i, ace.Header.AceType)
		}
		got = append(got, (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String())
	}
	sort.Strings(got)
	want := []string{user.User.Sid.String(), "S-1-5-18", "S-1-5-32-544"}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the lock file grants %v, want exactly %v (user, SYSTEM, Administrators)", got, want)
	}
}

// A second taker waits while the lock is held and gets it once it is let go.
func TestLockACLWaitsForTheHolder(t *testing.T) {
	lock := filepath.Join(t.TempDir(), LockFile)
	unlock, err := lockACL(lock)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		u, err := lockACL(lock)
		if err == nil {
			u()
		}
		got <- err
	}()
	select {
	case err := <-got:
		unlock()
		t.Fatalf("a second lockACL returned (%v) while the lock was held", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("the second lockACL after the release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second lockACL did not get the lock after the release")
	}
}

// A wait that outlasts lockWait ends with ErrLockBusy and names the file,
// rather than blocking the run for good.
func TestLockACLGivesUpAfterLockWait(t *testing.T) {
	saved := lockWait
	lockWait = 300 * time.Millisecond
	t.Cleanup(func() { lockWait = saved })
	lock := filepath.Join(t.TempDir(), LockFile)
	unlock, err := lockACL(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start := time.Now()
	u, err := lockACL(lock)
	if err == nil {
		u()
		t.Fatal("a second lockACL got the lock while it was held")
	}
	if !errors.Is(err, ErrLockBusy) || !strings.Contains(err.Error(), lock) {
		t.Fatalf("err = %v; want ErrLockBusy naming %s", err, lock)
	}
	if d := time.Since(start); d < lockWait || d > lockWait+5*time.Second {
		t.Fatalf("gave up after %s, want about %s", d, lockWait)
	}
}

// setEntry fails, without touching the path, when the lock cannot be taken.
func TestSetEntryFailsWithoutTheLock(t *testing.T) {
	saved := lockWait
	lockWait = 100 * time.Millisecond
	t.Cleanup(func() { lockWait = saved })
	dir := t.TempDir()
	lock := filepath.Join(dir, LockFile)
	unlock, err := lockACL(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sid, err := windows.StringToSid("S-1-15-2-1-2-3-4-5-6-7")
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(lock, Grant{Path: target, Access: Read}, sid); !errors.Is(err, ErrLockBusy) {
		t.Fatalf("Apply with the lock held elsewhere = %v, want ErrLockBusy", err)
	}
	if has, err := HasEntry(target, sid); err != nil || has {
		t.Fatalf("HasEntry = %v, %v after a refused Apply", has, err)
	}
}

// A link where the lock file should be is refused, not followed.
func TestLockACLRefusesALink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, LockFile)
	if err := os.Symlink(target, lock); err != nil {
		t.Skipf("cannot make a symbolic link here: %v", err)
	}
	if u, err := lockACL(lock); err == nil {
		u()
		t.Fatal("lockACL took a lock through a symbolic link")
	}
}

// The owner rule: the user always, Administrators and SYSTEM only when
// elevated, anyone else never.
func TestLockOwnerAccepted(t *testing.T) {
	sid := func(s string) *windows.SID {
		t.Helper()
		v, err := windows.StringToSid(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	user := sid("S-1-5-21-1-2-3-1001")
	other := sid("S-1-5-21-1-2-3-1002")
	users := sid("S-1-5-32-545")
	admins := sid("S-1-5-32-544")
	system := sid("S-1-5-18")
	for _, c := range []struct {
		name     string
		owner    *windows.SID
		elevated bool
		want     bool
	}{
		{"user", user, false, true},
		{"user elevated", user, true, true},
		{"another user", other, false, false},
		{"another user elevated", other, true, false},
		{"Users", users, true, false},
		{"Administrators", admins, false, false},
		{"Administrators elevated", admins, true, true},
		{"SYSTEM", system, false, false},
		{"SYSTEM elevated", system, true, true},
		{"no owner", nil, true, false},
	} {
		if got := lockOwnerAccepted(c.owner, user, c.elevated); got != c.want {
			t.Errorf("%s: lockOwnerAccepted = %v, want %v", c.name, got, c.want)
		}
	}
}
