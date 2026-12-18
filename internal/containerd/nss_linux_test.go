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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nssStub points the passwd lookups at a getent that knows carol, uid 5000,
// by name and by uid alone, as SSSD serves a user, and at a passwd file
// that lists alice alone.
func nssStub(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	passwd := filepath.Join(dir, "passwd")
	if err := os.WriteFile(passwd, []byte("alice:x:1000:1000::/home/alice:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	getent := filepath.Join(dir, "getent")
	script := `#!/bin/sh
[ "$1" = passwd ] || exit 1
[ $# -eq 1 ] && exit 0
case "$2" in
carol|5000) echo 'carol:*:5000:5000:Carol:/net/home/carol:/bin/bash' ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(getent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPasswd, oldGetent := PasswdPath, GetentPath
	t.Cleanup(func() { PasswdPath, GetentPath = oldPasswd, oldGetent })
	PasswdPath, GetentPath = passwd, getent
}

// The static hull names a user the name service switch serves through
// getent, which pure-Go os/user cannot.
func TestLookupUserNameThroughGetent(t *testing.T) {
	nssStub(t)
	if name, err := lookupUserName("5000"); err != nil || name != "carol" {
		t.Fatalf("lookupUserName(5000) = %q, %v; want carol", name, err)
	}
	if _, err := lookupUserName("1000"); err == nil {
		t.Error("getent answered, so /etc/passwd is not read: uid 1000 should not be found")
	}
	if e, ok, err := LookupName("carol"); err != nil || !ok || e.Home != "/net/home/carol" || e.UID != 5000 {
		t.Errorf("LookupName(carol) = %+v, %v, %v", e, ok, err)
	}
}

// /etc/subuid ranges listed under an SSSD user's name match: the caller's
// name comes through getent.
func TestSubIDRangeOfAnNSSUser(t *testing.T) {
	nssStub(t)
	oldLookup := lookupUserFn
	t.Cleanup(func() { lookupUserFn = oldLookup })
	lookupUserFn = lookupUserName
	caller := Caller{UID: 5000, GID: 5000, Name: userName(5000)}
	if caller.Name != "carol" {
		t.Fatalf("the caller's name = %q, want carol", caller.Name)
	}
	r, ok, err := parseSubIDs(strings.NewReader("alice:100000:65536\ncarol:300000:65536\n"), caller.Name, caller.UID)
	if err != nil || !ok || r.Start != 300000 {
		t.Fatalf("carol's range = %+v, %v, %v; want 300000", r, ok, err)
	}
}
