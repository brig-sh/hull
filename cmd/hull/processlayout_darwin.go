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

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/brig-sh/hull/internal/procinit"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/unix"
)

// A process instance keeps everything it writes under its instance
// directory: its home, its tmp, and one file per exec'd process in pids.

func processHomeDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "home")
}

func processTmpDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "tmp")
}

func processPidsDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "pids")
}

func processProfilePath(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "profile.sb")
}

// processImageRoot is where a process instance sees its image: rootfs, a
// symlink in the instance directory to the store's copy, named under the
// directory's real path so the profile's allow on it matches. The store keeps
// an image under its digest, sha256:<hex>, and PATH splits on ':' with no way
// to quote one, so a PATH entry under the store's own path would name two
// directories, neither of them the image's.
func processImageRoot(s *store.Store, id string) (string, error) {
	dir, err := realPathUnder(s.InstanceDir(id))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "rootfs"), nil
}

// sandboxExecPath is the sandbox launcher. A variable so a test can stand a
// script in for it.
var sandboxExecPath = "/usr/bin/sandbox-exec"

// sandboxScript runs inside the sandbox: it enters the working directory,
// reads the command's environment from descriptor 3, and
// execs the command with it. The cd happens under the profile, so a directory
// the profile denies fails here, with a sentence, rather than in hull.
//
// sandbox-exec itself starts with sandboxLauncherEnv, a fixed environment
// hull chooses: it runs before the profile applies, so a variable from the
// image or an --env would be honoured there unsandboxed, as dyld honours
// DYLD_INSERT_LIBRARIES with SIP off and libmalloc MallocStackLogging. The
// workload's own environment is set only here, inside the sandbox, from a
// file hull wrote and unlinked (sandboxEnvFile): never argv, which any process
// of the user can read with ps. The file is a list of export lines that sh
// reads whole, then evaluates; its names are shell names and each value is
// single-quoted, so evaluating it runs nothing but the exports. "command"
// keeps a variable the shell holds read-only (bash's UID) from ending the
// script. The names the script itself uses are unset before the command runs.
//
// /bin/sh is whichever shell /var/select/sh names, bash or dash, so the
// script is plain POSIX: dash's exec takes no "--", and reads one as the
// command. sandboxArgv refuses a command that starts with '-' instead, which
// exec would take for an option.
const sandboxScript = `cd -- "$1" || { printf 'hull: cannot enter %s\n' "$1" >&2; exit 125; }; shift; ` +
	`__hull_env=; while IFS= read -r __hull_line <&3 || [ -n "$__hull_line" ]; do ` +
	`__hull_env="$__hull_env$__hull_line
"; done; exec 3<&-; eval "$__hull_env"; unset __hull_env __hull_line; exec "$@"`

// sandboxArgv is the argv that runs cmd in cwd under profile. The command's
// environment goes to the script on descriptor 3 (sandboxEnvFile).
func sandboxArgv(profile, cwd string, cmd []string) ([]string, error) {
	if len(cmd) == 0 || cmd[0] == "" {
		return nil, errors.New("no command given")
	}
	if strings.HasPrefix(cmd[0], "-") {
		return nil, fmt.Errorf("command %q: a command name cannot start with '-'", cmd[0])
	}
	if cwd == "" {
		cwd = "."
	}
	argv := []string{sandboxExecPath, "-f", profile, "/bin/sh", "-c", sandboxScript, "hull-process", cwd}
	return append(argv, cmd...), nil
}

// initCommand returns cmd as hull's init at initBin runs it: initBin
// __init, then --hold-fd and --stop-sandbox when holdFD is not -1, then --
// and cmd when cmd is not empty. With no initBin it returns cmd as it is.
func initCommand(initBin string, holdFD int, cmd []string) []string {
	if initBin == "" {
		return cmd
	}
	out := []string{initBin, procinit.CommandName}
	if holdFD >= 0 {
		out = append(out, "--hold-fd", strconv.Itoa(holdFD), "--stop-sandbox")
	}
	if len(cmd) > 0 {
		out = append(append(out, "--"), cmd...)
	}
	return out
}

// sandboxLauncherPath is the PATH sandbox-exec and the sandbox shell start
// with, before the script sets the command's.
const sandboxLauncherPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// sandboxLauncherEnv is the whole environment of sandbox-exec: a PATH of the
// system's directories, the instance's home and tmp, and a UTF-8 locale.
// Nothing of the image's, the user's or hull's own environment reaches the
// launcher, which runs before the profile applies; the script gives the
// command its environment inside the sandbox.
func sandboxLauncherEnv(home, tmp string) []string {
	return []string{"PATH=" + sandboxLauncherPath, "HOME=" + home, "TMPDIR=" + tmp, "LANG=en_US.UTF-8"}
}

// sandboxBaseEnv are the host variables a process instance inherits; every
// LC_* is kept too. Anything else in hull's environment, a token or a cloud
// credential among them, stays out.
var sandboxBaseEnv = []string{
	"PATH", "TERM", "COLORTERM", "LANG", "TZ", "USER", "LOGNAME", "SHELL", "__CF_USER_TEXT_ENCODING",
}

// shellName reports whether k is a name sh can export: letters, digits and
// '_', not starting with a digit.
func shellName(k string) bool {
	if k == "" || (k[0] >= '0' && k[0] <= '9') {
		return false
	}
	for _, c := range []byte(k) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// loopbackAddrEnv names the address a process instance reaches its allowed
// loopback ports at. Every OS that relays or allows such ports sets it, so a
// client in the instance is written once: on macOS the sandbox allows the
// ports on the host's own loopback, so it is 127.0.0.1.
const loopbackAddrEnv = "HULL_LOOPBACK_ADDR"

// sandboxLoopbackAddr is the loopback address of a process instance on macOS.
const sandboxLoopbackAddr = "127.0.0.1"

// sandboxEnv builds a process instance's environment, which the command gets
// inside the sandbox: the allowed subset of hostEnv, then HOME and TMPDIR in
// the instance, then the image's variables with its PATH mapped into rootfs
// and the host PATH after it, then extra, then HULL_LOOPBACK_ADDR. A later KEY
// replaces an earlier one where it stood. DYLD_* and LD_* pass like any other variable: they reach
// only the sandboxed command, never the launcher.
//
// The sandbox shell sets each variable, so a name it cannot export is left
// out: from the image with a warning, and from extra, the user's --env and
// --env-fd, with an error that names it.
func sandboxEnv(hostEnv []string, home, tmp, rootfs string, imageEnv, extra []string) ([]string, error) {
	var keys []string
	vals := map[string]string{}
	set := func(k, v string) {
		if _, ok := vals[k]; !ok {
			keys = append(keys, k)
		}
		vals[k] = v
	}
	hostPath := ""
	for _, kv := range hostEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || (!slices.Contains(sandboxBaseEnv, k) && !strings.HasPrefix(k, "LC_")) || !shellName(k) {
			continue
		}
		if k == "PATH" {
			hostPath = v
		}
		set(k, v)
	}
	set("HOME", home)
	set("TMPDIR", tmp)
	for _, kv := range imageEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if !shellName(k) {
			log.Warnf("image variable %q is not a name a shell can set; the process does not get it", k)
			continue
		}
		if k == "PATH" {
			v = mapImagePathList(rootfs, v)
			if hostPath != "" {
				v += ":" + hostPath
			}
		}
		set(k, v)
	}
	for _, kv := range extra {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if !shellName(k) {
			return nil, fmt.Errorf("--env %s: a process instance takes only variable names a shell can set "+
				"(letters, digits and _, not starting with a digit)", strconv.Quote(k))
		}
		set(k, v)
	}
	// hull's own, last, so nothing the image or the user sets replaces it:
	// where the process reaches the ports --allow-loopback-port named.
	set(loopbackAddrEnv, sandboxLoopbackAddr)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+vals[k])
	}
	return env, nil
}

// sandboxEnvScript is env as the sandbox script evaluates it: the launcher's
// own variables unset, then an export line for each KEY=value of env, its
// value single-quoted. Every name must be a shellName.
func sandboxEnvScript(env []string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("unset PATH HOME TMPDIR LANG\n")
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !shellName(k) {
			return nil, fmt.Errorf("environment entry %s is not KEY=value with a shell name", strconv.Quote(kv))
		}
		fmt.Fprintf(&b, "command export %s='%s' 2>/dev/null\n", k, strings.ReplaceAll(v, "'", `'\''`))
	}
	return b.Bytes(), nil
}

// sandboxEnvFile writes env for the sandbox script into a file in dir, and
// returns it open at its start and already unlinked, so the environment is
// read once, by the process it is for, and is nowhere on disk after. The
// caller hands it to the command as descriptor 3, the first of exec.Cmd's
// ExtraFiles, and closes its own copy once the command has started.
func sandboxEnvFile(dir string, env []string) (*os.File, error) {
	script, err := sandboxEnvScript(env)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".env-*")
	if err != nil {
		return nil, fmt.Errorf("writing the process environment: %w", err)
	}
	_ = os.Remove(f.Name())
	if _, err := f.Write(script); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing the process environment: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing the process environment: %w", err)
	}
	return f, nil
}

// mapImagePath maps an absolute path in the image to where the image's
// files are on the host. There is no chroot: an image path names a file in
// the store's copy of the image, always, and a relative path is left alone.
func mapImagePath(rootfs, p string) string {
	if !filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(rootfs, p)
}

// mapImagePathList maps each entry of a ':'-separated list.
func mapImagePathList(rootfs, v string) string {
	parts := strings.Split(v, ":")
	for i, p := range parts {
		parts[i] = mapImagePath(rootfs, p)
	}
	return strings.Join(parts, ":")
}

// resolveImageCommand maps the command an image runs. An absolute argv[0]
// names a file in the image; a relative one is found on the mapped image PATH
// and then the host PATH, by the sandbox shell or by hull's init. An empty
// command is an error unless withInit is set, since hull's init then runs
// with no command.
func resolveImageCommand(rootfs string, cmd []string, withInit bool) ([]string, error) {
	if len(cmd) == 0 {
		if withInit {
			return nil, nil
		}
		return nil, errors.New("the image names no entrypoint or cmd, and the run gives no command")
	}
	out := slices.Clone(cmd)
	out[0] = mapImagePath(rootfs, out[0])
	return out, nil
}

// checkSandboxCommand fails a run whose command cannot start before the
// process does, as Linux and Windows fail it, so a detached run does not
// report an instance that exits 127 at once. cmd[0] with a '/' must name an
// executable file, relative to cwd when it is relative. A bare name must be
// an executable file in a directory of the PATH env gives the command, which
// is where the sandbox shell or hull's init looks it up. An empty cmd, the
// idling init's, passes.
func checkSandboxCommand(cmd, env []string, cwd string) error {
	if len(cmd) == 0 {
		return nil
	}
	name := cmd[0]
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		return executableFile(name, p)
	}
	path := sandboxLauncherPath
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = cwd
		}
		if executableFile(name, filepath.Join(dir, name)) == nil {
			return nil
		}
	}
	return fmt.Errorf("command %s: not found on the instance's PATH (%s)", name, path)
}

// executableFile reports why p, the command name, is not an executable
// file, or nil when it is one.
func executableFile(name, p string) error {
	fi, err := os.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("command %s: no such file", name)
	case err != nil:
		return fmt.Errorf("command %s: %w", name, err)
	case fi.IsDir():
		return fmt.Errorf("command %s: %s is a directory", name, p)
	case fi.Mode().Perm()&0o111 == 0:
		return fmt.Errorf("command %s: %s is not executable", name, p)
	}
	return nil
}

// resolveImageCwd picks the directory a process instance starts in: the
// image's WorkingDir when it is a volume's path or a directory in the image,
// and the instance home otherwise. volumes are as the record holds them,
// "/p" or "/p:ro".
func resolveImageCwd(rootfs, workdir, home string, volumes []string) string {
	if workdir == "" || !filepath.IsAbs(workdir) {
		return home
	}
	workdir = filepath.Clean(workdir)
	for _, v := range volumes {
		if strings.TrimSuffix(v, ":ro") == workdir {
			return workdir
		}
	}
	mapped := mapImagePath(rootfs, workdir)
	if fi, err := os.Stat(mapped); err == nil && fi.IsDir() {
		return mapped
	}
	return home
}

// resolveExecCwd maps the --cwd of an exec into an image instance as run maps
// the image's WorkingDir: a path at or under a volume stays as it is, and any
// other absolute path names a directory in the image. A relative one is left
// to the sandbox shell, which starts in the instance home. volumes are as the
// record holds them, "/p" or "/p:ro".
func resolveExecCwd(rootfs, cwd string, volumes []string) string {
	if rootfs == "" || !filepath.IsAbs(cwd) {
		return cwd
	}
	cwd = filepath.Clean(cwd)
	for _, v := range volumes {
		if v = strings.TrimSuffix(v, ":ro"); v == cwd || strings.HasPrefix(cwd, v+"/") {
			return cwd
		}
	}
	return mapImagePath(rootfs, cwd)
}

// realPathUnder returns p's real absolute path, in the case the file system
// stores each name in. A profile rule matches the path the kernel resolved:
// one written through a symlink matches nothing (a store under /var is
// really under /private/var), and on the default APFS volume, which ignores
// case, neither does one spelled in another case than the one on disk.
func realPathUnder(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	// The kernel's own name for the file is what a rule has to match. A name
	// that is not the same path apart from case (a hard link's other name) is
	// not taken.
	if stored, err := storedPath(real); err == nil && samePathFold(stored, real) {
		return stored, nil
	}
	return real, nil
}

// storedPath asks the kernel for the path of the file at p, with each name
// as the file system stores it. O_EVTONLY opens a directory or a file the
// user cannot read.
func storedPath(p string) (string, error) {
	fd, err := unix.Open(p, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = unix.Close(fd) }()
	// A size that is not a constant keeps the buffer on the heap, where it
	// does not move while the kernel writes into it.
	size := unix.PathMax
	buf := make([]byte, size)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&buf[0]))))
	runtime.KeepAlive(buf)
	if err != nil {
		return "", err
	}
	if n := bytes.IndexByte(buf, 0); n >= 0 {
		buf = buf[:n]
	}
	return string(buf), nil
}

// pathComponents splits a clean absolute path into its names.
func pathComponents(p string) []string {
	if p == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

// samePathFold reports whether a and b are the same path on a volume that
// ignores case, as the default APFS volume does.
func samePathFold(a, b string) bool {
	return slices.EqualFunc(pathComponents(a), pathComponents(b), strings.EqualFold)
}
