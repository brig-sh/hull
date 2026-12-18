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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsStoreRootDACLIsReadBack(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	acl, err := readDACL(root)
	if err != nil {
		t.Fatal(err)
	}
	if !acl.protected {
		t.Fatal("the store root inherits its access list; it must be protected")
	}
	want := ownerOnlyWant(t)
	var got []string
	for _, e := range acl.entries {
		if !e.allow {
			t.Fatalf("unexpected deny entry for %s", e.sid)
		}
		const objectInherit, containerInherit = 0x1, 0x2
		if e.flags&(objectInherit|containerInherit) != objectInherit|containerInherit {
			t.Errorf("entry for %s has flags %#x, want object and container inheritance", e.sid, e.flags)
		}
		got = append(got, e.sid.String())
		t.Logf("root ACE: %s (%s) mask %#x flags %#x", sidName(e.sid), e.sid, e.mask, e.flags)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("root grants %v, want exactly %v (user, SYSTEM, Administrators)", got, want)
	}
	if err := VerifyOwnerOnly(root); err != nil {
		t.Fatalf("VerifyOwnerOnly on a fresh store: %v", err)
	}
	if wide, err := wideGrants(root); err != nil || len(wide) != 0 {
		t.Fatalf("wideGrants = %v, %v", wide, err)
	}

	// What is made under the root inherits the same three entries.
	sub := s.InstanceDir("x")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "state.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	facl, err := readDACL(file)
	if err != nil {
		t.Fatal(err)
	}
	if facl.protected {
		t.Error("a file under the root is protected; it should inherit")
	}
	var fgot []string
	for _, e := range facl.entries {
		fgot = append(fgot, e.sid.String())
	}
	sort.Strings(fgot)
	if strings.Join(fgot, ",") != strings.Join(want, ",") {
		t.Fatalf("a file under the root grants %v, want %v", fgot, want)
	}
}

// ownerOnlyWant is the sorted string SIDs of the three principals.
func ownerOnlyWant(t *testing.T) []string {
	t.Helper()
	sids, err := ownerOnlySIDs()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range sids {
		out = append(out, s.String())
	}
	sort.Strings(out)
	return out
}

// The ACE is for the token user and not the token owner. An elevated
// administrator's default owner is the Administrators group, and a DACL
// that named it in the user's place would let every administrator in.
func TestWindowsRootNamesTheTokenUserNotTheOwner(t *testing.T) {
	tok := windows.GetCurrentProcessToken()
	user, err := tok.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("token user %s", user.User.Sid)
	root := filepath.Join(t.TempDir(), "store")
	if _, err := New(root); err != nil {
		t.Fatal(err)
	}
	acl, err := readDACL(root)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range acl.entries {
		if windows.EqualSid(e.sid, user.User.Sid) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no ACE for the token user %s", user.User.Sid)
	}
}

func TestWindowsVerifyOwnerOnlyRefusesWiderDirectories(t *testing.T) {
	parent := t.TempDir()

	// A plain MkdirAll inherits the parent's list: not protected.
	plain := filepath.Join(parent, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOwnerOnly(plain); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("VerifyOwnerOnly on an inheriting directory = %v, want a refusal that says protected", err)
	}
	if err := MkdirOwnerOnly(plain); err == nil {
		t.Fatal("MkdirOwnerOnly accepted a directory somebody else made with an inherited list")
	}

	// A protected list that also admits Users is refused, naming Users.
	wide := filepath.Join(parent, "wide")
	if err := MkdirOwnerOnly(wide); err != nil {
		t.Fatal(err)
	}
	user, _ := windows.GetCurrentProcessToken().GetTokenUser()
	setDACL(t, wide, fmt.Sprintf("D:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;BU)", user.User.Sid), true)
	err := VerifyOwnerOnly(wide)
	if err == nil || !strings.Contains(err.Error(), "Users") {
		t.Fatalf("VerifyOwnerOnly on a directory that admits Users = %v", err)
	}
	t.Logf("refusal: %v", err)

	// MkdirOwnerOnly on a new nested path makes the parents with defaults and
	// the leaf owner-only, and is idempotent.
	leaf := filepath.Join(parent, "a", "b", "sockets")
	if err := MkdirOwnerOnly(leaf); err != nil {
		t.Fatal(err)
	}
	if err := MkdirOwnerOnly(leaf); err != nil {
		t.Fatalf("second MkdirOwnerOnly: %v", err)
	}
}

func TestWindowsExistingRootWithWideGrantsIsFoundAndWarned(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	user, _ := windows.GetCurrentProcessToken().GetTokenUser()
	setDACL(t, root, fmt.Sprintf("D:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;AU)(A;OICI;FR;;;WD)", user.User.Sid), true)
	wide, err := wideGrants(root)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(wide)
	if got := strings.Join(wide, ","); got != `Everyone,NT AUTHORITY\Authenticated Users` {
		t.Fatalf("wideGrants = %q", got)
	}
	// New accepts the store, as it did before the warning existed.
	if _, err := New(root); err != nil {
		t.Fatalf("New on an existing root with wide grants: %v", err)
	}
}

// setDACL replaces the DACL of path with the one an SDDL string describes.
func setDACL(t *testing.T, path, sddl string, protected bool) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if protected {
		info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	} else {
		info |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

var procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// restrictedImpersonationToken makes a token for the current user with every
// privilege dropped and BUILTIN\Users as its only restricting SID, as an
// impersonation token. Access checks on it pass only where the DACL admits
// both the user's SIDs and BUILTIN\Users.
func restrictedImpersonationToken(t *testing.T) windows.Token {
	t.Helper()
	users, err := windows.StringToSid("S-1-5-32-545")
	if err != nil {
		t.Fatal(err)
	}
	return impersonationWithoutPrivileges(t, []windows.SIDAndAttributes{{Sid: users}})
}

// unprivilegedImpersonationToken makes a token for the current user, with
// its groups as they are and every privilege but SeChangeNotifyPrivilege
// dropped, as an impersonation token. A test that wants the DACL to decide
// runs under it: an administrator's token from a network logon, which is
// what an SSH session gets, has SeBackupPrivilege and SeRestorePrivilege
// enabled, and with them an open for backup passes a DACL that denies read
// or write, so a denial the test sets up is never seen.
func unprivilegedImpersonationToken(t *testing.T) windows.Token {
	t.Helper()
	return impersonationWithoutPrivileges(t, nil)
}

// impersonationWithoutPrivileges is CreateRestrictedToken with
// DISABLE_MAX_PRIVILEGE and the given restricting SIDs, duplicated as an
// impersonation token.
func impersonationWithoutPrivileges(t *testing.T, restricting []windows.SIDAndAttributes) windows.Token {
	t.Helper()
	const disableMaxPrivilege = 0x1
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer func() { _ = self.Close() }()
	var restrictPtr uintptr
	if len(restricting) > 0 {
		restrictPtr = uintptr(unsafe.Pointer(&restricting[0]))
	}
	var restricted windows.Token
	r, _, callErr := procCreateRestrictedToken.Call(
		uintptr(self), disableMaxPrivilege,
		0, 0, 0, 0,
		uintptr(len(restricting)), restrictPtr,
		uintptr(unsafe.Pointer(&restricted)))
	runtime.KeepAlive(restricting)
	if r == 0 {
		t.Fatalf("CreateRestrictedToken: %v", callErr)
	}
	defer func() { _ = restricted.Close() }()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE,
		nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		t.Fatalf("DuplicateTokenEx: %v", err)
	}
	return imp
}

// asRestricted runs f on a locked OS thread that impersonates tok.
func asRestricted(t *testing.T, tok windows.Token, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := windows.SetThreadToken(nil, tok); err != nil {
			t.Errorf("SetThreadToken: %v", err)
			return
		}
		defer func() {
			if err := windows.RevertToSelf(); err != nil {
				t.Errorf("RevertToSelf: %v", err)
			}
		}()
		f()
	}()
	<-done
}

// logBackupPrivileges says whether this process's token has
// SeBackupPrivilege and SeRestorePrivilege enabled, which is what lets an
// elevated SSH session past a denying DACL when it is not impersonating.
func logBackupPrivileges(t *testing.T) {
	t.Helper()
	tok := windows.GetCurrentProcessToken()
	var n uint32
	_ = windows.GetTokenInformation(tok, windows.TokenPrivileges, nil, 0, &n)
	if n == 0 {
		return
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenPrivileges, &buf[0], n, &n); err != nil {
		t.Logf("token privileges: %v", err)
		return
	}
	privs := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0])).AllPrivileges()
	for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege"} {
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &luid); err != nil {
			continue
		}
		state := "absent"
		for _, p := range privs {
			if p.Luid == luid {
				state = "present, disabled"
				if p.Attributes&windows.SE_PRIVILEGE_ENABLED != 0 {
					state = "enabled"
				}
			}
		}
		t.Logf("this process's %s: %s (the check runs without it)", name, state)
	}
}

// The negative test for the store's access list. The principal is not the
// anonymous token, which is denied nearly everywhere and would pass against
// a wide open list: it is the current user restricted to BUILTIN\Users, which
// the default list of an ordinary directory admits. So the same principal
// must be allowed on a control directory made with plain MkdirAll and denied
// on the file hull made.
func TestWindowsRestrictedPrincipalIsDeniedOnTheStore(t *testing.T) {
	base := t.TempDir()
	storeRoot := filepath.Join(base, "store")
	s, err := New(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance("neg"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(&InstanceState{ID: "neg", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(s.InstanceDir("neg"), "state.json")

	control := filepath.Join(base, "control")
	if err := os.MkdirAll(control, 0o700); err != nil {
		t.Fatal(err)
	}
	controlFile := filepath.Join(control, "state.json")
	write := func() {
		if err := os.WriteFile(controlFile, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()

	tok := restrictedImpersonationToken(t)
	defer func() { _ = tok.Close() }()

	read := func(path string) error {
		var err error
		asRestricted(t, tok, func() {
			var f *os.File
			if f, err = os.Open(path); err == nil {
				_ = f.Close()
			}
		})
		return err
	}

	err = read(controlFile)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// The volume's inherited list does not admit BUILTIN\Users. Add a read
		// entry for it to the control directory so the control means something.
		user, _ := windows.GetCurrentProcessToken().GetTokenUser()
		setDACL(t, control, fmt.Sprintf("D:AI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;BU)", user.User.Sid), false)
		write()
		t.Logf("the inherited list of %s does not admit BUILTIN\\Users; added a read entry for it to the control directory", control)
		err = read(controlFile)
	}
	if err != nil {
		t.Fatalf("restricted principal on the control file: %v", err)
	}
	t.Logf("restricted principal ALLOWED on the control file %s", controlFile)

	err = read(stateFile)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("restricted principal on the store file = %v, want ERROR_ACCESS_DENIED", err)
	}
	t.Logf("restricted principal DENIED on the store file %s: %v", stateFile, err)

	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("owner on the store file after RevertToSelf: %v", err)
	}
	t.Logf("owner ALLOWED on the store file after RevertToSelf (%d bytes)", len(data))
}

// A directory owned by anybody but the process user (or, when elevated,
// Administrators or SYSTEM) is refused, even with a list that names only the
// three allowed principals.
func TestWindowsVerifyOwnerOnlyRefusesAForeignOwner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "owned")
	if err := MkdirOwnerOnly(dir); err != nil {
		t.Fatal(err)
	}
	acl, err := readDACL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwnerOnly(dir, acl); err != nil {
		t.Fatalf("a directory this user made: %v", err)
	}
	foreign, err := windows.StringToSid("S-1-5-21-1111111111-2222222222-3333333333-1001")
	if err != nil {
		t.Fatal(err)
	}
	acl.owner = foreign
	err = checkOwnerOnly(dir, acl)
	if err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("a directory owned by another user = %v, want a refusal that names the owner", err)
	}
	t.Logf("refusal: %v", err)
	if err := verifyOwner(dir, foreign); err == nil {
		t.Fatal("verifyOwner accepted another user")
	}
	// Everyone and Users never own a directory hull may use.
	for _, s := range []string{"S-1-1-0", "S-1-5-32-545"} {
		sid, _ := windows.StringToSid(s)
		if err := verifyOwner(dir, sid); err == nil {
			t.Fatalf("verifyOwner accepted %s", s)
		}
	}
}

func TestWindowsOwnerRule(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	admins, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	system, _ := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if windows.EqualSid(user.User.Sid, system) {
		t.Skip("the token user is SYSTEM, which the rule accepts as the user")
	}
	other, _ := windows.StringToSid("S-1-5-21-1111111111-2222222222-3333333333-1001")
	cases := []struct {
		name     string
		owner    *windows.SID
		elevated bool
		want     bool
	}{
		{"the user", user.User.Sid, false, true},
		{"the user, elevated", user.User.Sid, true, true},
		{"administrators, not elevated", admins, false, false},
		{"administrators, elevated", admins, true, true},
		{"system, not elevated", system, false, false},
		{"system, elevated", system, true, true},
		{"another user, elevated", other, true, false},
		{"no owner", nil, true, false},
	}
	for _, c := range cases {
		if got := ownerAccepted(c.owner, user.User.Sid, c.elevated); got != c.want {
			t.Errorf("%s: ownerAccepted = %v, want %v", c.name, got, c.want)
		}
	}
}

// Every kind of allow entry for a principal outside the allowed three is
// refused, including the kinds that an access check evaluates but that are
// not ACCESS_ALLOWED_ACE_TYPE: a callback ACE and an object ACE.
func TestWindowsVerifyOwnerOnlyRefusesForeignAllowEntries(t *testing.T) {
	user, _ := windows.GetCurrentProcessToken().GetTokenUser()
	base := fmt.Sprintf("(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", user.User.Sid)
	cases := []struct{ name, extra string }{
		{"a plain allow for another user", "(A;OICI;FR;;;S-1-5-21-1111111111-2222222222-3333333333-1001)"},
		{"a callback allow for Everyone", "(XA;OICI;FR;;;WD;(Member_of {SID(BA)}))"},
		{"an object allow for Everyone", "(OA;OICI;CC;bf967aba-0de6-11d0-a285-00aa003049e2;;WD)"},
	}
	allowed := mustOwnerOnlySIDs(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "d")
			if err := MkdirOwnerOnly(dir); err != nil {
				t.Fatal(err)
			}
			if err := VerifyOwnerOnly(dir); err != nil {
				t.Fatalf("control, before the foreign entry: %v", err)
			}
			setDACL(t, dir, "D:PAI"+base+c.extra, true)
			acl, err := readDACL(dir)
			if err != nil {
				t.Fatal(err)
			}
			var sawForeign bool
			for _, e := range acl.entries {
				if e.allow && (e.sid == nil || !sidIn(e.sid, allowed)) {
					sawForeign = true
					t.Logf("entry type %d for %s", e.aceType, sidName(e.sid))
				}
			}
			if !sawForeign {
				t.Fatalf("the foreign entry %s was not read back as an allow entry", c.extra)
			}
			err = VerifyOwnerOnly(dir)
			if err == nil {
				t.Fatalf("VerifyOwnerOnly accepted %s", c.name)
			}
			t.Logf("refusal: %v", err)
			if _, err := New(dir); err != nil {
				t.Fatalf("an existing root with a foreign entry is used with a warning, got %v", err)
			}
		})
	}
}

// A root whose access list is missing (a NULL DACL, which lets everyone in)
// is refused, not used as if its list were fine.
func TestWindowsStoreRootWithANullDACLIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root); err != nil {
		t.Fatalf("control, before the list is removed: %v", err)
	}
	setDACL(t, root, "D:NO_ACCESS_CONTROL", true)
	if _, err := readDACL(root); err == nil {
		t.Fatal("readDACL read a NULL DACL as a list")
	}
	_, err := New(root)
	if err == nil || !strings.Contains(err.Error(), "no access list") {
		t.Fatalf("New on a root with a NULL DACL = %v, want a refusal that says it has no access list", err)
	}
	t.Logf("refusal: %v", err)
}

// A root whose owner and list this user cannot read is refused: nothing
// shows that it keeps other users out.
//
// The checks run impersonating this user with no privileges. An elevated
// administrator from an SSH session has SeBackupPrivilege enabled, and
// GetNamedSecurityInfo then reads the list whatever it denies; that token
// is let past every DACL in any case, so only a token without the
// privilege can show the refusal.
func TestWindowsStoreRootWithReadControlDeniedIsRefused(t *testing.T) {
	logBackupPrivileges(t)
	root := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	tok := unprivilegedImpersonationToken(t)
	defer func() { _ = tok.Close() }()

	// Control: with the list that is about to be replaced, the same token
	// reads it and New accepts the root.
	asRestricted(t, tok, func() {
		if _, err := readDACL(root); err != nil {
			t.Errorf("control: readDACL as the unprivileged user: %v", err)
		}
		if _, err := New(root); err != nil {
			t.Errorf("control: New as the unprivileged user: %v", err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}

	// The user is denied READ_CONTROL by name. OWNER RIGHTS takes away the
	// READ_CONTROL an owner has without any entry, which matters when the
	// owner is Administrators, as it is for a directory an elevated run
	// made, and the token holds that group.
	setDACL(t, root, fmt.Sprintf("D:P(D;;RC;;;OW)(D;;RC;;;%s)(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", sid, sid), true)
	t.Cleanup(func() { restoreDACL(root, sid) })

	var readErr, newErr error
	asRestricted(t, tok, func() {
		_, readErr = readDACL(root)
		_, newErr = New(root)
	})
	if !errors.Is(readErr, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("readDACL with READ_CONTROL denied = %v, want ERROR_ACCESS_DENIED", readErr)
	}
	if !errors.Is(newErr, windows.ERROR_ACCESS_DENIED) || !strings.Contains(newErr.Error(), "cannot be checked") {
		t.Fatalf("New on a root this user cannot read the list of = %v, want the refusal for a list that cannot be read, with ERROR_ACCESS_DENIED", newErr)
	}
	t.Logf("refusal: %v", newErr)
}

// restoreDACL gives dir back a list the test cleanup can remove it under.
// Errors are ignored: it runs after the assertions.
func restoreDACL(dir, sid string) {
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", sid))
	if err != nil {
		return
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return
	}
	_ = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// images and instances get an owner-only list of their own, so a root that
// grants Authenticated Users Modify, which New uses with a warning, does
// not pass that grant on to the image files and upper disks below them.
func TestWindowsStoreDirsDoNotInheritAWideRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	user, _ := windows.GetCurrentProcessToken().GetTokenUser()
	setDACL(t, root, fmt.Sprintf("D:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;AU)", user.User.Sid), true)
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{s.ImagesDir(), filepath.Join(root, "instances")} {
		if err := VerifyOwnerOnly(sub); err != nil {
			t.Errorf("%s under a wide root: %v", sub, err)
		}
	}
	imageFile := filepath.Join(s.ImageDir(testDigest), "rootfs.ext4")
	if err := os.MkdirAll(filepath.Dir(imageFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageFile, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	acl, err := readDACL(imageFile)
	if err != nil {
		t.Fatal(err)
	}
	if others := foreignGrants(acl); len(others) != 0 {
		t.Fatalf("an image file under a wide root grants %v", others)
	}
	if wide, err := wideGrants(root); err != nil || len(wide) == 0 {
		t.Fatalf("control: the root itself should still grant Authenticated Users, got %v, %v", wide, err)
	}
}

// The negative test for the same rule. The restricted principal of
// TestWindowsRestrictedPrincipalIsDeniedOnTheStore is admitted by a root that
// grants BUILTIN\Users, and must still be denied on an image file below
// images.
func TestWindowsRestrictedPrincipalIsDeniedBelowAWideRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	user, _ := windows.GetCurrentProcessToken().GetTokenUser()
	setDACL(t, root, fmt.Sprintf("D:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;BU)", user.User.Sid), true)
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(root, "control")
	imageFile := filepath.Join(s.ImageDir(testDigest), "rootfs.ext4")
	if err := os.MkdirAll(filepath.Dir(imageFile), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{control, imageFile} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tok := restrictedImpersonationToken(t)
	defer func() { _ = tok.Close() }()
	write := func(path string) error {
		var err error
		asRestricted(t, tok, func() {
			var f *os.File
			if f, err = os.OpenFile(path, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
			}
		})
		return err
	}
	if err := write(control); err != nil {
		t.Fatalf("restricted principal on a file directly under the wide root: %v", err)
	}
	t.Logf("restricted principal ALLOWED on %s", control)
	err = write(imageFile)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("restricted principal on the image file = %v, want ERROR_ACCESS_DENIED", err)
	}
	t.Logf("restricted principal DENIED on %s: %v", imageFile, err)
}

// The owner-only descriptor names the token user as owner, so a store made
// by an elevated run is not owned by Administrators and stays usable by the
// same user without elevation.
func TestWindowsOwnerOnlyDirectoriesAreOwnedByTheTokenUser(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := ownerOnlyDescriptor()
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !windows.EqualSid(owner, user.User.Sid) {
		t.Fatalf("the descriptor's owner = %v, %v; want the token user %s", owner, err, user.User.Sid)
	}
	root := filepath.Join(t.TempDir(), "store")
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("elevated: %v", windows.GetCurrentProcessToken().IsElevated())
	for _, dir := range []string{root, s.ImagesDir(), filepath.Join(root, "instances")} {
		acl, err := readDACL(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !windows.EqualSid(acl.owner, user.User.Sid) {
			t.Errorf("%s is owned by %s, want the token user %s", dir, sidName(acl.owner), user.User.Sid)
		}
	}
	// The rule a later run without elevation applies.
	acl, _ := readDACL(root)
	if !ownerAccepted(acl.owner, user.User.Sid, false) {
		t.Fatalf("a run without elevation would refuse the store owned by %s", sidName(acl.owner))
	}
}

func mustOwnerOnlySIDs(t *testing.T) []*windows.SID {
	t.Helper()
	sids, err := ownerOnlySIDs()
	if err != nil {
		t.Fatal(err)
	}
	return sids
}
