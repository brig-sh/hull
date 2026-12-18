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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/containerd"
)

// execHostDirSystem are the directories --exec-host-dir refuses a directory
// in or under: the instance would see the host's system files, or the
// directory would cover the image's own. "/lib*" stands for every top-level
// directory whose name starts with "lib", such as /lib32 and /libx32.
var execHostDirSystem = []string{
	"/bin", "/sbin", "/lib*", "/usr", "/etc", "/boot", "/dev", "/proc", "/sys", "/run", "/var", "/srv",
	"/mnt", "/opt", "/tmp",
}

// userHomesFn lists the users' home directories. A variable, so a test
// lists the homes it picks; containerd.GetentPath and PasswdPath give a test
// a database of its own.
var userHomesFn = userHomes

// execHostStateDirs returns the directories that hold hull's and
// containerd's state, which an --exec-host binary cannot be under and an
// --exec-host-dir directory cannot overlap. Under sudo they are listed for
// the invoking user too.
func execHostStateDirs() []string {
	dirs := []string{rootLogDir, "/var/lib/containerd", "/run/containerd"}
	homes := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		homes = append(homes, home)
	}
	if u, ok := sudoUser(); ok {
		homes = append(homes, u.Home)
	}
	for _, home := range homes {
		if filepath.IsAbs(home) {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "containerd"),
				filepath.Join(home, ".local", "state", "hull"))
		}
	}
	if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		dirs = append(dirs, filepath.Join(state, "hull"))
	}
	return dirs
}

// sudoUser returns the user who ran hull through sudo, and whether there is
// one, through the name service switch (containerd.LookupName), so a user
// SSSD or LDAP serves is found as one in /etc/passwd is.
func sudoUser() (containerd.PasswdEntry, bool) {
	if name := os.Getenv("SUDO_USER"); name != "" {
		if u, ok, err := containerd.LookupName(name); err == nil && ok {
			return u, true
		}
	}
	if id, err := strconv.ParseUint(os.Getenv("SUDO_UID"), 10, 32); err == nil {
		if u, ok, err := containerd.LookupUID(uint32(id)); err == nil && ok {
			return u, true
		}
	}
	return containerd.PasswdEntry{}, false
}

// userHomes returns every user's home directory: each one the passwd
// database lists (containerd.PasswdEntries, through getent and
// /etc/passwd), $HOME, and the home of the user who ran hull, through sudo or
// not, each looked up by name or uid, so an SSSD or LDAP user that the
// database does not enumerate is still there. A database that cannot be read
// is an error, so a home is never missed.
func userHomes() ([]string, error) {
	entries, err := containerd.PasswdEntries()
	if err != nil {
		return nil, fmt.Errorf("read the users' home directories: %w", err)
	}
	var homes []string
	add := func(home string) {
		if filepath.IsAbs(home) {
			homes = append(homes, filepath.Clean(home))
		}
	}
	for _, e := range entries {
		add(e.Home)
	}
	add(os.Getenv("HOME"))
	if u, ok := sudoUser(); ok {
		add(u.Home)
	}
	if u, ok, err := containerd.LookupUID(uint32(os.Getuid())); err == nil && ok {
		add(u.Home)
	}
	slices.Sort(homes)
	return slices.Compact(homes), nil
}

// within returns whether path is dir or below it. Both must be clean and
// absolute.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// realDir returns dir with its symbolic links resolved, or dir clean when
// they cannot be.
func realDir(dir string) string {
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return r
}

// withReal returns each of dirs and, where it differs, its real path.
func withReal(dirs []string) []string {
	out := make([]string, 0, 2*len(dirs))
	for _, d := range dirs {
		out = append(out, filepath.Clean(d))
		if r := realDir(d); r != filepath.Clean(d) {
			out = append(out, r)
		}
	}
	return out
}

// underSystemDir returns the system directory of execHostDirSystem that dir
// is or is under, by its name or by its real path, or "".
func underSystemDir(dir string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(dir, "/"), "/")
	for _, sys := range execHostDirSystem {
		if sys == "/lib*" {
			if strings.HasPrefix(first, "lib") {
				return "/" + first
			}
			continue
		}
		for _, d := range withReal([]string{sys}) {
			if within(dir, d) {
				return d
			}
		}
	}
	return ""
}

// checkExecHostDir refuses dir, a clean absolute path, as an --exec-host-dir
// directory: /, a system directory or one under it, a directory that is, holds
// or is under a user's home, and one that overlaps hull's or containerd's
// state. A home of / counts only when dir is / itself, which is refused
// already: some system users have it.
func checkExecHostDir(dir string, homes, state []string) error {
	if dir == "/" {
		return errors.New("it is /, which would show the instance all of the host")
	}
	if sys := underSystemDir(dir); sys != "" {
		return fmt.Errorf("it is or is under %s, a system directory", sys)
	}
	for _, home := range withReal(homes) {
		if home == "/" {
			continue
		}
		if within(dir, home) || within(home, dir) {
			return fmt.Errorf("it is, holds or is under the home directory %s", home)
		}
	}
	for _, s := range withReal(state) {
		if within(dir, s) || within(s, dir) {
			return fmt.Errorf("it overlaps %s, which holds hull's or containerd's state", s)
		}
	}
	return nil
}

// resolveLinuxExecHost returns the --exec-host binary at path, with its
// real path and digest, for a process instance that takes the shares
// mounts.
//
// Without dir the instance gets the binary alone, a read-only bind of the
// file at its real path, so nothing else of the host is visible. It refuses
// a binary under hull's or containerd's state, where the instance's own
// root file system is, one the instance could change through a read-write
// share, and a read-write share that would hold the bind's mount point.
//
// With dir, from --exec-host-dir, the instance gets dir read-only at its real
// path instead, and dir must hold the binary. dir is refused, by the path
// given and by its real path, as checkExecHostDir says, and when a
// read-write share holds it, or a share would sit under it.
func resolveLinuxExecHost(path, dir string, mounts []specs.Mount) (*containerd.ExecHost, error) {
	realPath, digest, err := containerd.HostBinaryDigest(path)
	if err != nil {
		return nil, err
	}
	for _, state := range execHostStateDirs() {
		state = realDir(state)
		if within(realPath, state) {
			return nil, fmt.Errorf("--exec-host %s is under %s, which holds hull's or containerd's state; "+
				"put the binary elsewhere", path, state)
		}
	}
	host := &containerd.ExecHost{Path: realPath, Digest: digest}
	target, what := realPath, "it"
	if dir != "" {
		host.Dir, err = resolveExecHostDir(dir, realPath)
		if err != nil {
			return nil, err
		}
		target, what = host.Dir, "--exec-host-dir "+host.Dir
	}
	for _, m := range mounts {
		dest := filepath.Clean(m.Destination)
		if dir != "" && within(dest, target) && dest != target {
			return nil, fmt.Errorf("--exec-host-dir %s: the share at %s would sit under it", dir, m.Destination)
		}
		if slices.Contains(m.Options, "ro") {
			continue
		}
		src := realDir(m.Source)
		if within(realPath, src) || (dir != "" && within(target, src)) {
			return nil, fmt.Errorf("--exec-host %s: %s is under the read-write share %s, so the instance "+
				"could change it", path, what, m.Source)
		}
		if dir != "" && within(src, target) {
			return nil, fmt.Errorf("--exec-host-dir %s: the read-write share %s lies inside it, so the "+
				"instance could change files the binary loads", dir, m.Source)
		}
		if within(target, dest) {
			return nil, fmt.Errorf("--exec-host %s: the read-write share at %s would hold %s, and runc "+
				"would make its mount point in %s", path, m.Destination, what, m.Source)
		}
	}
	return host, nil
}

// checkExecHostDaemonDirs refuses the --exec-host binary e, given as path,
// when it lies in one of dirs, the directories the daemon keeps its data and
// state in (containerd.DaemonDirs), and its --exec-host-dir directory when
// that overlaps one of them. resolveLinuxExecHost checks the default
// locations before the daemon is reached; a daemon configured elsewhere is
// checked here.
func checkExecHostDaemonDirs(path string, e *containerd.ExecHost, dirs []string) error {
	for _, d := range withReal(dirs) {
		if within(e.Path, d) {
			return fmt.Errorf("--exec-host %s is under %s, which holds containerd's data or state; "+
				"put the binary elsewhere", path, d)
		}
		if e.Dir != "" && (within(e.Dir, d) || within(d, e.Dir)) {
			return fmt.Errorf("--exec-host-dir %s overlaps %s, which holds containerd's data or state", e.Dir, d)
		}
	}
	return nil
}

// resolveExecHostDir returns the real path of the --exec-host-dir directory
// dir, which must hold the binary at realPath. dir is checked by the path
// given and by its real path.
func resolveExecHostDir(dir, realPath string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("--exec-host-dir %s: give an absolute path", dir)
	}
	homes, err := userHomesFn()
	if err != nil {
		return "", fmt.Errorf("--exec-host-dir %s: %w", dir, err)
	}
	state := execHostStateDirs()
	named := filepath.Clean(dir)
	if err := checkExecHostDir(named, homes, state); err != nil {
		return "", fmt.Errorf("--exec-host-dir %s: %w", dir, err)
	}
	resolved, err := filepath.EvalSymlinks(named)
	if err != nil {
		return "", fmt.Errorf("--exec-host-dir %s: %w", dir, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("--exec-host-dir %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("--exec-host-dir %s: not a directory", dir)
	}
	if resolved != named {
		if err := checkExecHostDir(resolved, homes, state); err != nil {
			return "", fmt.Errorf("--exec-host-dir %s, which is %s: %w", dir, resolved, err)
		}
	}
	if !within(realPath, resolved) {
		return "", fmt.Errorf("--exec-host-dir %s does not hold the binary, which is %s", dir, realPath)
	}
	return resolved, nil
}

// recheckExecHost checks, just before the instance is created, that the
// --exec-host binary still has the digest the run read.
func recheckExecHost(name string, e *containerd.ExecHost) error {
	if e == nil {
		return nil
	}
	return containerd.VerifyExecHost(name, map[string]string{
		containerd.LabelExecHost:       e.Path,
		containerd.LabelExecHostDigest: e.Digest,
	})
}
