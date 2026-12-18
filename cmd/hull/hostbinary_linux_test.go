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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/containerd"
)

// hostTool writes an executable file at dir/name, making dir, and returns
// its path.
func hostTool(t *testing.T, dir, name string) string {
	t.Helper()
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	err = os.WriteFile(path, []byte("#!/bin/sh\necho tool\n"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// privateStateDirs points hull's state directories at directories of the
// test's own, so a binary in a temporary directory is under none of them.
func privateStateDirs(t *testing.T) (xdgState string) {
	t.Helper()
	privateLogDirs(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUDO_USER", "")
	t.Setenv("SUDO_UID", "")
	return os.Getenv("XDG_STATE_HOME")
}

// openTempDirs lets --exec-host-dir take a directory under the temporary
// directory: it drops /tmp from the system directories, and the homes are
// homes alone. It skips the test when the temporary directory is under
// another system directory.
func openTempDirs(t *testing.T, homes ...string) {
	t.Helper()
	oldSys, oldHomes := execHostDirSystem, userHomesFn
	t.Cleanup(func() { execHostDirSystem, userHomesFn = oldSys, oldHomes })
	execHostDirSystem = slices.DeleteFunc(slices.Clone(oldSys), func(d string) bool { return d == "/tmp" })
	userHomesFn = func() ([]string, error) { return homes, nil }
	if sys := underSystemDir(realDir(os.TempDir())); sys != "" {
		t.Skipf("the temporary directory %s is under the system directory %s", os.TempDir(), sys)
	}
}

func TestResolveLinuxExecHost(t *testing.T) {
	privateStateDirs(t)
	root := t.TempDir()
	tool := hostTool(t, filepath.Join(root, "tools"), "tool")
	link := filepath.Join(root, "link")
	err := os.Symlink(tool, link)
	if err != nil {
		t.Fatal(err)
	}
	// A read-only share above the binary, and a read-write one beside it.
	mounts := []specs.Mount{
		{Source: root, Destination: "/src", Options: []string{"rbind", "rprivate", "ro"}},
		{Source: t.TempDir(), Destination: "/work", Options: []string{"rbind", "rprivate", "rw"}},
	}
	got, err := resolveLinuxExecHost(link, "", mounts)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("#!/bin/sh\necho tool\n"))
	want := "sha256:" + hex.EncodeToString(sum[:])
	real, _ := filepath.EvalSymlinks(tool)
	if got.Path != real || got.Digest != want || got.Dir != "" {
		t.Errorf("exec host = %+v, want %s at %s and no directory", got, want, real)
	}

	err = recheckExecHost("proc", got)
	if err != nil {
		t.Errorf("recheck of an unchanged binary: %v", err)
	}
	f, err := os.OpenFile(tool, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{0})
	_ = f.Close()
	err = recheckExecHost("proc", got)
	if !errors.Is(err, containerd.ErrExecHostChanged) ||
		!strings.Contains(err.Error(), "changed since the run recorded it") {
		t.Errorf("recheck of a changed binary: %v, want ErrExecHostChanged", err)
	}
	if err := recheckExecHost("proc", nil); err != nil {
		t.Errorf("recheck without --exec-host: %v", err)
	}

	// The instance gets the binary alone, so one in a system directory is
	// taken: nothing else of the directory is bound.
	for _, p := range []string{"/usr/bin/env", "/bin/sh"} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		got, err := resolveLinuxExecHost(p, "", nil)
		if err != nil || got.Dir != "" {
			t.Errorf("%s: %+v, %v; want the binary alone", p, got, err)
		}
	}
}

func TestResolveLinuxExecHostRefusals(t *testing.T) {
	xdgState := privateStateDirs(t)
	root := t.TempDir()
	tool := hostTool(t, filepath.Join(root, "tools"), "tool")
	share := t.TempDir()
	inShare := hostTool(t, filepath.Join(share, "bin"), "tool")
	inState := hostTool(t, filepath.Join(xdgState, "hull", "ns"), "tool")
	inLogs := hostTool(t, filepath.Join(rootLogDir, "bin"), "tool")
	notExec := hostTool(t, filepath.Join(root, "plain"), "tool")
	err := os.Chmod(notExec, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	rw := func(src, dst string) specs.Mount {
		return specs.Mount{Source: src, Destination: dst, Options: []string{"rbind", "rprivate", "rw"}}
	}

	for _, tc := range []struct {
		name   string
		path   string
		mounts []specs.Mount
		want   string
	}{
		{"relative", "tools/tool", nil, "give an absolute path"},
		{"missing", filepath.Join(root, "none"), nil, "no such file"},
		{"directory", root, nil, "not an executable regular file"},
		{"no exec bit", notExec, nil, "not an executable regular file"},
		{"hull's state", inState, nil, "which holds hull's or containerd's state"},
		{"root's logs", inLogs, nil, "which holds hull's or containerd's state"},
		{"under a rw share", inShare, []specs.Mount{rw(share, "/work")}, "is under the read-write share " + share},
		{"rw share at the binary", tool, []specs.Mount{rw(t.TempDir(), tool)}, "would hold it"},
		{"rw share above the binary", tool, []specs.Mount{rw(t.TempDir(), root)}, "would hold it"},
	} {
		_, err := resolveLinuxExecHost(tc.path, "", tc.mounts)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// --exec-host-dir binds a directory that holds the binary, by its real path.
func TestResolveLinuxExecHostDir(t *testing.T) {
	privateStateDirs(t)
	openTempDirs(t, os.Getenv("HOME"))
	root := t.TempDir()
	tool := hostTool(t, filepath.Join(root, "tools", "bin"), "tool")
	link := filepath.Join(t.TempDir(), "tools")
	if err := os.Symlink(filepath.Join(root, "tools"), link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "tools"), filepath.Join(root, "tools", "bin"), link} {
		got, err := resolveLinuxExecHost(tool, dir, nil)
		if err != nil {
			t.Fatalf("--exec-host-dir %s: %v", dir, err)
		}
		if want := realDir(dir); got.Dir != want || got.Path != realDir(tool) {
			t.Errorf("--exec-host-dir %s: %+v, want the directory %s", dir, got, want)
		}
	}
}

// Each refusal of --exec-host-dir, by the path given and by its real path.
func TestResolveLinuxExecHostDirRefusals(t *testing.T) {
	xdgState := privateStateDirs(t)
	home := os.Getenv("HOME")
	openTempDirs(t, home, "/home/alice", "/data/users/bob", "/")
	root := t.TempDir()
	tool := hostTool(t, filepath.Join(root, "tools"), "tool")
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()
	link := func(name, to string) string {
		t.Helper()
		p := filepath.Join(links, name)
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	share := t.TempDir()
	inShare := hostTool(t, filepath.Join(share, "tools"), "tool")
	rw := func(src, dst string) specs.Mount {
		return specs.Mount{Source: src, Destination: dst, Options: []string{"rbind", "rprivate", "rw"}}
	}
	ro := func(src, dst string) specs.Mount {
		return specs.Mount{Source: src, Destination: dst, Options: []string{"rbind", "rprivate", "ro"}}
	}

	inDir := filepath.Join(root, "tools", "lib")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type refusal struct {
		name   string
		dir    string
		bin    string
		mounts []specs.Mount
		want   string
	}
	cases := []refusal{
		{name: "relative", dir: "tools", want: "give an absolute path"},
		{name: "root", dir: "/", want: "it is /"},
		{name: "a home", dir: "/home/alice", want: "is, holds or is under the home directory /home/alice"},
		{name: "under a home", dir: "/home/alice/bin", want: "the home directory /home/alice"},
		{name: "holds a home", dir: "/data", want: "the home directory /data/users/bob"},
		{name: "holds every home", dir: "/home", want: "the home directory /home/alice"},
		{name: "$HOME", dir: home, want: "the home directory " + home},
		{name: "hull's logs", dir: rootLogDir, want: "which holds hull's or containerd's state"},
		{name: "holds hull's state", dir: xdgState, want: "which holds hull's or containerd's state"},
		{name: "containerd's state", dir: "/var/lib/containerd", want: "/var, a system directory"},
		{name: "missing", dir: filepath.Join(root, "none"), want: "no such file"},
		{name: "a file", dir: file, want: "not a directory"},
		{name: "not holding the binary", dir: t.TempDir(), want: "does not hold the binary"},
		{name: "a link to a home", dir: link("home", home), want: "which is " + realDir(home)},
		{name: "a link to /usr", dir: link("usr", "/usr"), want: "it is or is under /usr, a system directory"},
		{name: "under a rw share", dir: filepath.Join(share, "tools"), bin: inShare,
			mounts: []specs.Mount{rw(share, "/work")}, want: "is under the read-write share " + share},
		{name: "a rw share holds its mount point", dir: filepath.Join(root, "tools"),
			mounts: []specs.Mount{rw(t.TempDir(), root)}, want: "would hold --exec-host-dir"},
		{name: "a rw share source inside it", dir: filepath.Join(root, "tools"),
			mounts: []specs.Mount{rw(inDir, "/x")}, want: "lies inside it"},
		{name: "a share under it", dir: filepath.Join(root, "tools"),
			mounts: []specs.Mount{ro(t.TempDir(), filepath.Join(root, "tools", "data"))}, want: "would sit under it"},
	}
	for _, sys := range []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/usr", "/usr/local/bin",
		"/etc", "/boot", "/dev", "/proc", "/sys", "/run", "/var", "/srv", "/mnt", "/opt", "/opt/tools"} {
		cases = append(cases, refusal{name: sys, dir: sys, want: "a system directory"})
	}
	for _, tc := range cases {
		bin := tool
		if tc.bin != "" {
			bin = tc.bin
		}
		_, err := resolveLinuxExecHost(bin, tc.dir, tc.mounts)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: --exec-host-dir %s: %v, want %q", tc.name, tc.dir, err, tc.want)
		}
	}

	// /tmp is a system directory too, with the real list.
	execHostDirSystem = append(execHostDirSystem, "/tmp")
	for _, dir := range []string{"/tmp", "/tmp/tools"} {
		_, err := resolveLinuxExecHost(tool, dir, nil)
		if err == nil || !strings.Contains(err.Error(), "/tmp, a system directory") {
			t.Errorf("--exec-host-dir %s: %v, want /tmp refused", dir, err)
		}
	}

	// A passwd database that cannot be read refuses the directory, so no
	// home goes unchecked.
	userHomesFn = userHomes
	usePasswd(t, filepath.Join(root, "no-passwd"), filepath.Join(root, "no-getent"))
	_, err := resolveLinuxExecHost(tool, filepath.Join(root, "tools"), nil)
	if err == nil || !strings.Contains(err.Error(), "read the users' home directories") {
		t.Errorf("without a passwd database: %v, want it refused", err)
	}
}

// usePasswd points the passwd lookups at the file passwd and the program
// getent until the test ends.
func usePasswd(t *testing.T, passwd, getent string) {
	t.Helper()
	oldPasswd, oldGetent := containerd.PasswdPath, containerd.GetentPath
	t.Cleanup(func() { containerd.PasswdPath, containerd.GetentPath = oldPasswd, oldGetent })
	containerd.PasswdPath, containerd.GetentPath = passwd, getent
}

// stubGetent writes a getent that answers `getent passwd` with enumerated
// and `getent passwd <key>` with the line of byKey for the key, exiting 2,
// getent's not found, for any other key. It returns its path.
func stubGetent(t *testing.T, enumerated string, byKey map[string]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n[ \"$1\" = passwd ] || exit 1\n")
	b.WriteString("if [ $# -eq 1 ]; then printf '%s' '" + enumerated + "'; exit 0; fi\n")
	b.WriteString("case \"$2\" in\n")
	for k, line := range byKey {
		b.WriteString(k + ") printf '%s\\n' '" + line + "' ;;\n")
	}
	b.WriteString("*) exit 2 ;;\nesac\n")
	p := filepath.Join(t.TempDir(), "getent")
	if err := os.WriteFile(p, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// userHomes lists the passwd database's homes, $HOME and the sudo user's.
func TestUserHomes(t *testing.T) {
	passwd := filepath.Join(t.TempDir(), "passwd")
	err := os.WriteFile(passwd, []byte("# users\nalice:x:1000:1000:Alice:/home/alice:/bin/sh\n"+
		"svc:x:998:998::/:/usr/sbin/nologin\nbad line\nbob:x:1001:1001::/data/users/bob/:/bin/sh\n"+
		"root:x:0:0:root:/root:/bin/sh\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	usePasswd(t, passwd, filepath.Join(t.TempDir(), "no-getent"))
	t.Setenv("HOME", "/h/me")
	t.Setenv("SUDO_USER", "root")
	t.Setenv("SUDO_UID", "")
	homes, err := userHomes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/home/alice", "/", "/data/users/bob", "/h/me", "/root"} {
		if !slices.Contains(homes, want) {
			t.Errorf("homes = %q, want %s in it", homes, want)
		}
	}
}

// A user the name service switch serves, as SSSD or LDAP does, is found
// through getent: the home of a sudo invoker that /etc/passwd does not list,
// and the homes getent enumerates, are refused as /etc/passwd's are.
func TestUserHomesThroughGetent(t *testing.T) {
	privateStateDirs(t)
	root := t.TempDir()
	passwd := filepath.Join(root, "passwd")
	if err := os.WriteFile(passwd, []byte("alice:x:1000:1000::/home/alice:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	carolHome := filepath.Join(root, "net", "home", "carol")
	carol := "carol:*:5000:5000:Carol:" + carolHome + ":/bin/bash"
	getent := stubGetent(t, "dave:x:2000:2000::/srv/dave:/bin/sh\n",
		map[string]string{"carol": carol, "5000": carol})
	usePasswd(t, passwd, getent)
	t.Setenv("SUDO_USER", "carol")
	t.Setenv("SUDO_UID", "5000")

	homes, err := userHomes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/home/alice", "/srv/dave", carolHome} {
		if !slices.Contains(homes, want) {
			t.Errorf("homes = %q, want %s in it", homes, want)
		}
	}
	if u, ok := sudoUser(); !ok || u.Home != carolHome {
		t.Errorf("sudoUser() = %+v, %v; want carol's entry", u, ok)
	}

	// --exec-host-dir refuses carol's home and what is under it.
	oldSys, oldHomes := execHostDirSystem, userHomesFn
	t.Cleanup(func() { execHostDirSystem, userHomesFn = oldSys, oldHomes })
	execHostDirSystem = slices.DeleteFunc(slices.Clone(oldSys), func(d string) bool { return d == "/tmp" })
	userHomesFn = userHomes
	tool := hostTool(t, filepath.Join(carolHome, "tools"), "tool")
	for _, dir := range []string{carolHome, filepath.Join(carolHome, "tools")} {
		if _, err := resolveLinuxExecHost(tool, dir, nil); err == nil || !strings.Contains(err.Error(), "home directory "+carolHome) {
			t.Errorf("--exec-host-dir %s: %v, want carol's home refused", dir, err)
		}
	}
}

// Without getent, a user is looked up in /etc/passwd alone; a getent that
// fails falls back to it too.
func TestPasswdLookupWithoutGetent(t *testing.T) {
	root := t.TempDir()
	passwd := filepath.Join(root, "passwd")
	if err := os.WriteFile(passwd, []byte("alice:x:1000:1000::/home/alice:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(root, "broken-getent")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, getent := range []string{filepath.Join(root, "none"), broken} {
		usePasswd(t, passwd, getent)
		if u, ok, err := containerd.LookupName("alice"); err != nil || !ok || u.Home != "/home/alice" || u.UID != 1000 {
			t.Errorf("getent %s: LookupName(alice) = %+v, %v, %v", getent, u, ok, err)
		}
		if _, ok, err := containerd.LookupUID(5000); err != nil || ok {
			t.Errorf("getent %s: LookupUID(5000) = %v, %v; want none", getent, ok, err)
		}
	}
}

// A binary in the directories a daemon configured away from the defaults
// keeps its data and state in is refused once the daemon reports them.
func TestCheckExecHostDaemonDirs(t *testing.T) {
	root := t.TempDir()
	ctrRoot := filepath.Join(root, "srv", "ctr", "root")
	if err := os.MkdirAll(ctrRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := []string{"/var/lib/containerd", "/run/containerd", ctrRoot}
	for _, tc := range []struct {
		name string
		host containerd.ExecHost
		bad  string
	}{
		{"elsewhere", containerd.ExecHost{Path: filepath.Join(root, "tools", "tool")}, ""},
		{"in the daemon's root", containerd.ExecHost{Path: filepath.Join(ctrRoot, "snap", "tool")}, "is under " + ctrRoot},
		{"a dir holding the root", containerd.ExecHost{Path: filepath.Join(root, "srv", "tool"), Dir: filepath.Join(root, "srv")},
			"overlaps " + ctrRoot},
		{"a dir beside it", containerd.ExecHost{Path: filepath.Join(root, "tools", "tool"), Dir: filepath.Join(root, "tools")}, ""},
	} {
		err := checkExecHostDaemonDirs(tc.host.Path, &tc.host, dirs)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%s: %v, want it taken", tc.name, err)
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.bad)
		}
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		path, dir string
		want      bool
	}{
		{"/a/b", "/a", true},
		{"/a", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
		{"/a/..b", "/a", true},
		{"/x", "/", true},
	} {
		if got := within(tc.path, tc.dir); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.path, tc.dir, got, tc.want)
		}
	}
}
