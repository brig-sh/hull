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
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWithWriter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		acl, want []aclEntry
	}{
		{"a mode alone, 0755",
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclGroupObj, 5, aclNoID}, {aclOther, 5, aclNoID}},
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 2, 1500}, {aclGroupObj, 5, aclNoID}, {aclMask, 7, aclNoID}, {aclOther, 5, aclNoID}}},
		{"beside other entries, in order",
			[]aclEntry{{aclUserObj, 6, aclNoID}, {aclUser, 2, 1000}, {aclUser, 4, 2000}, {aclGroupObj, 0, aclNoID}, {aclGroup, 4, 50}, {aclMask, 6, aclNoID}, {aclOther, 0, aclNoID}},
			[]aclEntry{{aclUserObj, 6, aclNoID}, {aclUser, 2, 1000}, {aclUser, 2, 1500}, {aclUser, 4, 2000}, {aclGroupObj, 0, aclNoID}, {aclGroup, 4, 50}, {aclMask, 6, aclNoID}, {aclOther, 0, aclNoID}}},
		// The old mask kept 2000 and the group from writing. The new one has
		// to allow it for 1500, so their own entries lose it.
		{"what the mask withheld stays withheld",
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 7, 2000}, {aclGroupObj, 7, aclNoID}, {aclMask, 4, aclNoID}, {aclOther, 0, aclNoID}},
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 2, 1500}, {aclUser, 4, 2000}, {aclGroupObj, 4, aclNoID}, {aclMask, 6, aclNoID}, {aclOther, 0, aclNoID}}},
		{"the user's own entry gains the bit",
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 4, 1500}, {aclGroupObj, 0, aclNoID}, {aclMask, 4, aclNoID}, {aclOther, 0, aclNoID}},
			[]aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 6, 1500}, {aclGroupObj, 0, aclNoID}, {aclMask, 6, aclNoID}, {aclOther, 0, aclNoID}}},
	} {
		got := withWriter(tc.acl, 1500)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if !writable(got, 1, 1500) {
			t.Errorf("%s: uid 1500 still may not write", tc.name)
		}
		for _, uid := range []uint32{1000, 2000, 3000} {
			if writable(got, 1, uid) != writable(tc.acl, 1, uid) {
				t.Errorf("%s: what uid %d may do changed", tc.name, uid)
			}
		}
		back, err := parseACL(formatACL(got))
		if err != nil || !reflect.DeepEqual(back, got) {
			t.Errorf("%s: read back as %v, %v", tc.name, back, err)
		}
	}
}

func TestParseACLRefusesAnotherForm(t *testing.T) {
	for _, b := range [][]byte{nil, {2, 0, 0}, {3, 0, 0, 0}, {2, 0, 0, 0, 1, 0, 7, 0}} {
		acl, err := parseACL(b)
		if err == nil {
			t.Errorf("parseACL(%v) = %v, want an error", b, acl)
		}
	}
}

func TestWritable(t *testing.T) {
	mode := func(u, g, o uint16) []aclEntry {
		return []aclEntry{{aclUserObj, u, aclNoID}, {aclGroupObj, g, aclNoID}, {aclOther, o, aclNoID}}
	}
	for _, tc := range []struct {
		name string
		acl  []aclEntry
		uid  uint32
		want bool
	}{
		{"the owner", mode(6, 0, 0), 1, true},
		{"the owner without the bit, whatever others have", mode(4, 6, 6), 1, false},
		{"another user", mode(7, 7, 5), 1500, false},
		{"another user, others may write", mode(7, 5, 7), 1500, true},
		{"a named entry the mask cuts", append(mode(7, 7, 7), aclEntry{aclUser, 7, 1500}, aclEntry{aclMask, 5, aclNoID}), 1500, false},
	} {
		got := writable(tc.acl, 1, tc.uid)
		if got != tc.want {
			t.Errorf("%s: writable = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// aclSocket returns a listening socket no other user may write to, in a
// directory whose filesystem takes ACLs.
func aclSocket(t *testing.T) string {
	t.Helper()
	sock := qemuGatewaySock(listenGateway(t))
	err := os.Chmod(sock, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	probe := qemuGatewaySock(listenGateway(t))
	err = allowWrite(probe, 1)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("the filesystem of %s takes no ACLs", probe)
	}
	return sock
}

// What replaced the socket since hull run checked it is left alone, and so
// is what a symlink in its place leads to.
func TestAllowWriteTakesOnlyASocket(t *testing.T) {
	sock := aclSocket(t)
	dir := t.TempDir()
	plain := filepath.Join(dir, "file")
	err := os.WriteFile(plain, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"to-a-file": plain, "to-a-socket": sock} {
		err = os.Symlink(target, filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"file", "to-a-file", "to-a-socket"} {
		err = allowWrite(filepath.Join(dir, name), 1500)
		if err == nil || !strings.Contains(err.Error(), "is not a socket") {
			t.Errorf("%s: error = %v, want a refusal", name, err)
		}
	}
	for _, path := range []string{plain, sock} {
		ok, err := mayWrite(path, 1500)
		if err != nil || ok {
			t.Errorf("mayWrite(%s) = %t, %v; want nobody let in", path, ok, err)
		}
	}
}

// The socket gets an entry for the one user, its mode is what others still
// go by, and a second run changes nothing.
func TestAllowWriteLetsOneUserIn(t *testing.T) {
	sock := aclSocket(t)
	for range 2 {
		err := allowWrite(sock, 1500)
		if err != nil {
			t.Fatal(err)
		}
		acl, err := readACL(sock)
		if err != nil {
			t.Fatal(err)
		}
		want := []aclEntry{{aclUserObj, 7, aclNoID}, {aclUser, 2, 1500}, {aclGroupObj, 5, aclNoID}, {aclMask, 7, aclNoID}, {aclOther, 5, aclNoID}}
		if !reflect.DeepEqual(acl, want) {
			t.Fatalf("ACL = %v, want %v", acl, want)
		}
	}
	for uid, want := range map[uint32]bool{1500: true, 1501: false} {
		got, err := mayWrite(sock, uid)
		if err != nil || got != want {
			t.Errorf("mayWrite(%d) = %t, %v; want %t", uid, got, err, want)
		}
	}
}

// The kernel agrees: the user hull let in connects, and another does not.
func TestAllowWriteAsTheKernelSeesIt(t *testing.T) {
	const target = "HULL_TEST_CONNECT"
	sock := os.Getenv(target)
	if sock != "" {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("only root can connect as another user")
	}
	sock = aclSocket(t)
	// The test's own directories are root's alone. The monitor has none to
	// pass, since urunc mounts the socket into its root filesystem.
	for dir := filepath.Dir(sock); dir != "/" && dir != os.TempDir(); dir = filepath.Dir(dir) {
		err := os.Chmod(dir, 0o711)
		if err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(filepath.Dir(sock), "connect")
	data, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(bin, data, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	connect := func(uid uint32) (string, error) {
		cmd := exec.Command(bin, "-test.run=^TestAllowWriteAsTheKernelSeesIt$")
		cmd.Dir = "/"
		cmd.Env = append(os.Environ(), target+"="+sock)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := connect(1500)
	if err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("before: uid 1500 got %v, want a refusal:\n%s", err, out)
	}
	err = allowWrite(sock, 1500)
	if err != nil {
		t.Fatal(err)
	}
	out, err = connect(1500)
	if err != nil {
		t.Errorf("uid 1500 was refused: %v\n%s", err, out)
	}
	out, err = connect(1501)
	if err == nil || !strings.Contains(out, "permission denied") {
		t.Errorf("uid 1501 got %v, want a refusal:\n%s", err, out)
	}
}

// Runs that share a gateway keep each other's entries.
func TestAllowWriteAtOnce(t *testing.T) {
	sock := aclSocket(t)
	var wg sync.WaitGroup
	for uid := uint32(2000); uid < 2032; uid++ {
		wg.Go(func() {
			err := allowWrite(sock, uid)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for uid := uint32(2000); uid < 2032; uid++ {
		ok, err := mayWrite(sock, uid)
		if err != nil || !ok {
			t.Errorf("mayWrite(%d) = %t, %v after every run", uid, ok, err)
		}
	}
}

func TestAdmitMonitor(t *testing.T) {
	sock := aclSocket(t)
	admit := func(uid uint32, sock string, rootless bool) string {
		var out bytes.Buffer
		admitMonitor(&out, uid, sock, rootless)
		return out.String()
	}
	mayJoin := func(when string, uid uint32, want bool) {
		t.Helper()
		ok, err := mayWrite(sock, uid)
		if err != nil || ok != want {
			t.Errorf("%s: mayWrite(%d) = %t, %v; want %t", when, uid, ok, err, want)
		}
	}
	before, err := readACL(sock)
	if err != nil {
		t.Fatal(err)
	}

	// Under a rootless daemon hvi runs as the socket's owner, so nobody else
	// is let in.
	for _, tc := range []struct {
		name     string
		uid      uint32
		rootless bool
	}{
		{"root", 0, false},
		{"rootless root", 0, true},
		{"rootless uid 65532", 65532, true},
	} {
		got := admit(tc.uid, sock, tc.rootless)
		if got != "" {
			t.Errorf("%s: warned %q", tc.name, got)
		}
		acl, err := readACL(sock)
		if err != nil || !reflect.DeepEqual(acl, before) {
			t.Errorf("%s: the socket's ACL is %v, %v; want it left at %v", tc.name, acl, err, before)
		}
	}

	mayJoin("before a rootful run", 65532, false)
	got := admit(65532, sock, false)
	if got != "" {
		t.Errorf("rootful, uid 65532: warned %q", got)
	}
	mayJoin("after a rootful run", 65532, true)
	mayJoin("after a rootful run, another user", 65533, false)

	got = admit(65532, filepath.Join(t.TempDir(), "gone.sock"), false)
	if !strings.Contains(got, "warning: the image runs as uid 65532") || !strings.Contains(got, "unlikely to boot") {
		t.Errorf("a socket that is gone: warned %q", got)
	}
}
