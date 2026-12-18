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

// Package seatbelt writes the sandbox profile a process instance runs under
// on macOS, for /usr/bin/sandbox-exec -f.
//
// The profile is plain text and the package builds it from a Policy alone, so
// it compiles and its tests run on every OS; only sandbox-exec is macOS's.
package seatbelt

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ResolverSocket is mDNSResponder's socket, through which every name lookup
// on macOS goes. A process instance may not connect to it: a lookup would
// leave the host through the host's resolver, past the gateway's policy.
const ResolverSocket = "/private/var/run/mDNSResponder"

// resolverServices are the mach services that answer name lookups for a
// client of the dnssd and Network frameworks. They are denied with the
// socket.
var resolverServices = []string{
	"com.apple.dnssd.service",
	"com.apple.mDNSResponder",
	"com.apple.mDNSResponder.dnsproxy",
	"com.apple.mDNSResponderHelper",
}

// Policy is what one process instance may reach. Every path is a real path,
// spelled as the file system stores it: Seatbelt matches the path the kernel
// resolved, so an allow written through a symlink (/var for /private/var)
// matches nothing, and neither does one in a case other than the one on disk.
// The checks here compare paths without regard to case, as the default APFS
// volume does.
type Policy struct {
	// LoopbackPorts are the ports on 127.0.0.1 the process may connect to,
	// never on ::1. Without any it has no IP network at all.
	LoopbackPorts []int
	// Private are denied for read and write as subpaths, in order: the
	// user's home, /Volumes when it exists, the whole store, and the store's
	// sparse image when there is one.
	Private []string
	// InstanceDir is the real path of <store>/instances/<id>. It gets a
	// literal metadata allow of its own, so a cd into it resolves although
	// its parent is denied.
	InstanceDir string
	// LogFile is the real path of the instance log, which a detached run
	// hands the process as its stdout and stderr, or "". It gets a literal
	// metadata allow: the process holds it open already, and a program that
	// fstats its stdout, as Python does at startup, drops the stream when
	// that fails.
	LogFile string
	// Marker is the real path of a file in InstanceDir that the process may
	// read and no other instance's may, or "". hull tells the instance's
	// processes from every other by asking the kernel whether their sandbox
	// lets them read it (hostproc.SandboxMark). The store is closed to every
	// instance, so only the profile that names the file opens it.
	Marker string
	// ReadOnly are the read-only volumes the user named. They are allowed
	// back for read, and one inside a Writable path is denied for write
	// again. One must not equal a Writable path.
	ReadOnly []string
	// Readable are allowed back for read only, where hull needs the path to
	// load or look up: the image rootfs and the directory of the --exec-host
	// binary. They carry no write intent, so a writable volume may hold or
	// equal one and stays writable.
	Readable []string
	// Writable are allowed back for read and write under a Private root:
	// the instance home, its tmp and the read-write volumes.
	Writable []string
	// Sockets are the directories under which the process may bind, listen
	// on and connect to a unix socket: the instance home and its tmp. Each
	// is one of Writable and lies in InstanceDir, so a socket there is one
	// the process made itself; every other unix socket stays denied.
	Sockets []string
	// Init is the real path of hull's binary when it is the instance's
	// init, or "". The init execs from it inside the sandbox, so it must
	// lie outside every Private root. The rule the profile gives it records
	// that intent: (allow default) already opens a path outside Private.
	// What holds it is the refusal of an Init under a Private root.
	Init string
}

// Profile returns the SBPL text for p. The output is deterministic: ports
// are sorted and deduplicated, and the path rules are ordered by depth.
//
// It refuses a path sandbox-exec could not read back as the same path, a
// port outside 1..65535, an InstanceDir that is empty or not under a Private
// root, an allow that is a Private root or holds one, since it would undo
// that root's deny, an allow that is not under a Private root, since reads
// are open there already and writes are given back only under a root, and a
// socket directory that is not a Writable path in InstanceDir.
//
// The base is allow default, and the rules below take things away. A later
// rule wins in Seatbelt, so each allow comes after the deny it narrows, and
// the denies that must hold whatever else is allowed come last.
func Profile(p Policy) (string, error) {
	if err := validate(p); err != nil {
		return "", err
	}
	ports := slices.Clone(p.LoopbackPorts)
	slices.Sort(ports)
	ports = slices.Compact(ports)

	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	// No network at all, apart from the loopback ports the run names. A unix
	// socket is network here too, so the SSH agent and every other daemon
	// socket of the user is out of reach, and so is mDNSResponder's: a name
	// lookup would leave the host through the host's resolver whatever the
	// gateway's policy says. A proxied name is resolved by the gateway.
	b.WriteString("(deny network-outbound)\n")
	b.WriteString("(deny mach-lookup")
	for _, name := range resolverServices {
		fmt.Fprintf(&b, " (global-name %q)", name)
	}
	b.WriteString(")\n")
	// The ports are allowed on the IPv4 loopback alone. "ip" would cover ::1
	// as well, where another local process can bind a port the owner holds
	// only on 127.0.0.1 and be reached in its place. A client that tries
	// ::1 first for localhost is refused there at once and goes on to
	// 127.0.0.1. Seatbelt takes no address but localhost and *, so ip4
	// narrows by family.
	for _, port := range ports {
		fmt.Fprintf(&b, "(allow network-outbound (remote ip4 \"localhost:%d\"))\n", port)
	}
	// nsurlsessiond runs a background download outside the sandbox, where
	// the network deny does not reach it.
	b.WriteString("(deny mach-lookup (global-name \"com.apple.nsurlsessiond\") " +
		"(global-name \"com.apple.nsurlsessiond-launchondemand\"))\n")
	// Nothing listens. A socket bound on any address takes connections from
	// the network this Mac is on.
	b.WriteString("(deny network-inbound)\n")
	// A unix socket of the instance's own, under its home or tmp, as an
	// agent's local IPC needs: Claude Code serves one under its tmp. Seatbelt
	// matches the path the socket is bound at, as the kernel resolved it, so
	// a symlink or a hard link there to a socket elsewhere is not reached.
	// No IP socket matches a unix-socket filter, and no later rule names the
	// network.
	for _, d := range p.Sockets {
		fmt.Fprintf(&b, "(allow network-inbound (local unix-socket (subpath %q)))\n", d)
		fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (subpath %q)))\n", d)
	}
	// Every other process of the user, hull included, would take a signal
	// from the instance. Only processes in the same sandbox can be signalled.
	b.WriteString("(deny signal)\n(allow signal (target same-sandbox))\n")
	// open(1) and AppleEvents hand work to a process outside the sandbox. An
	// app started through LaunchServices runs unconfined.
	b.WriteString("(deny lsopen)\n(deny appleevent-send)\n")
	// cfprefsd reads and writes the user's preference domains for the
	// caller, from outside the sandbox, so the file rules below do not reach
	// a defaults read or write; TestLivePreferencesDenied shows it.
	b.WriteString("(deny user-preference-read)\n(deny user-preference-write)\n")
	// SysV shared memory, semaphores and message queues answer to a key or an
	// id across the whole system, past the file rules. They are denied
	// entirely: the ipc-sysv operations cover the use of a segment, and the
	// syscall deny covers its creation, which no ipc-sysv operation checks; a
	// segment the process made and could not remove would hold one of the
	// system's few slots until reboot. POSIX shared memory and semaphores
	// stay open, so the process can use its own (Python's multiprocessing
	// needs them); their names are per user, not per instance. That is a
	// limit: a named one the process creates and does not unlink outlives
	// the instance until reboot, since hull cannot tell its name, and enough
	// of them fill the system's table (kern.posix.sem.max), so the next
	// sem_open(O_CREAT) of any program of the host fails with ENOSPC.
	b.WriteString("(deny ipc-sysv-shm)\n(deny ipc-sysv-sem)\n(deny ipc-sysv-msg)\n")
	b.WriteString("(deny syscall-unix (syscall-number SYS_shmsys SYS_shmat SYS_shmctl SYS_shmdt SYS_shmget " +
		"SYS_semsys SYS_semctl SYS_semget SYS_semop SYS_msgsys SYS_msgctl SYS_msgget SYS_msgsnd SYS_msgrcv))\n")
	// The process writes only where the rules below allow it back. Without
	// this it could change the user's shell startup files, the hull binary
	// or anything else the user owns.
	b.WriteString("(deny file-write*)\n")
	// A shell redirects to /dev/null, and an interactive exec writes to its
	// controlling terminal. /dev/fd/N is a descriptor the process already
	// holds open. The ttysN nodes are not allowed: they are the user's other
	// terminals, and a write there injects input or escape sequences.
	b.WriteString("(allow file-write-data (literal \"/dev/null\") (literal \"/dev/tty\") " +
		"(regex #\"^/dev/fd/[0-9]+$\"))\n")
	// The user's home, external volumes and the store are closed for read
	// too. A subpath deny also denies the lookup of every directory
	// below it. A cd into the instance home then fails on the first denied
	// component (eg. /Users/me/.hull), though the home itself is allowed.
	// So each directory on the way down, the instance directory included,
	// gets a literal metadata allow. It resolves, and it still cannot be
	// listed or read.
	for _, d := range p.Private {
		fmt.Fprintf(&b, "(deny file-read* file-write* (subpath %q))\n", d)
	}
	for _, d := range ancestorsOf(p.Private, p.InstanceDir, slices.Concat(p.ReadOnly, p.Readable, p.Writable)) {
		fmt.Fprintf(&b, "(allow file-read-metadata (literal %q))\n", d)
	}
	if p.LogFile != "" {
		fmt.Fprintf(&b, "(allow file-read-metadata (literal %q))\n", p.LogFile)
	}
	if p.Marker != "" {
		b.WriteString(markerRule(p.Marker))
	}
	// The image rootfs, the host binary's directory and the read-only
	// volumes come back for read; the instance home, its tmp and the
	// read-write volumes for read and write. A volume may lie inside another,
	// at any depth, so the rules go out shallowest first: the last rule that
	// matches a path is the deepest volume's that holds it.
	for _, r := range pathRules(p) {
		b.WriteString(r)
	}
	// A rename moves a directory out of the rules written for its path. So a
	// directory that holds a read-only volume inside a writable one cannot
	// be renamed or removed itself, and neither can a writable volume inside
	// a read-only one. What is in them is still written as its rule says.
	for _, d := range renameGuards(p) {
		fmt.Fprintf(&b, "(deny file-write* (literal %q))\n", d)
	}
	// Every bpf device, not only the first four. macOS clones more on
	// demand, and each one can read and inject packets.
	b.WriteString("(deny file-read* file-write* (regex #\"^/dev/bpf[0-9]+$\"))\n")
	// The disks of the user. An attached volume's device node is owned by the
	// user and readable, so the bytes of a closed store, or of any file under
	// a closed root, can be read through it past the path rules.
	b.WriteString("(deny file-read* file-write* (regex #\"^/dev/r?disk[0-9]+(s[0-9]+)*$\"))\n")
	// The other terminals of the user: a read takes keystrokes typed there.
	// The process keeps the terminal it holds, as an open descriptor, and
	// /dev/tty. A stat opens nothing, and ttyname(3) needs one to name the
	// terminal the process holds, so tty(1) still works.
	b.WriteString("(deny file-read* file-write* (regex #\"^/dev/ttys[0-9]+$\"))\n")
	b.WriteString("(allow file-read-metadata (regex #\"^/dev/ttys[0-9]+$\"))\n")
	// A pseudo-terminal of the process's own, for script, expect or a pty
	// library. Opening /dev/ptmx gives the process a sandbox extension for
	// the one ttysN it made, and the allow on ttysN holds only with that
	// extension, so the user's other terminals stay closed.
	b.WriteString("(allow pseudo-tty)\n")
	b.WriteString("(allow file-read* file-write* file-ioctl (literal \"/dev/ptmx\"))\n")
	b.WriteString("(allow file-read* file-write* file-ioctl (require-all (regex #\"^/dev/ttys[0-9]+$\") " +
		"(extension \"com.apple.sandbox.pty\")))\n")
	// The login keychain answers any process that runs as the user, so
	// without this the process reads its secrets with security(1).
	b.WriteString("(deny mach-lookup (global-name \"com.apple.SecurityServer\"))\n")
	// The pasteboard answers any process of the user too, and often holds a
	// password just copied from a password manager. pbpaste, pbcopy and
	// NSPasteboard all go through pboard, which serves this name.
	b.WriteString("(deny mach-lookup (global-name \"com.apple.pasteboard.1\"))\n")
	// TIOCSTI types into the terminal the process shares with the user's
	// shell, which runs what it reads once the process exits.
	b.WriteString("(deny file-ioctl (ioctl-command TIOCSTI))\n")
	// A mount over an allowed directory would hide it behind the process's
	// own files. diskarbitrationd mounts for hdiutil from outside the
	// sandbox, so it is denied as well.
	b.WriteString("(deny file-mount)\n(deny file-unmount)\n")
	b.WriteString("(deny mach-lookup (global-name \"com.apple.DiskArbitration.diskarbitrationd\") " +
		"(global-name \"com.apple.DiskArbitration.DiskArbitrationAgent\"))\n")
	if p.Init != "" {
		fmt.Fprintf(&b, "(allow file-read* process-exec (literal %q))\n", p.Init)
	}
	return b.String(), nil
}

// markerRule is the allow of a marker file: its contents and its metadata,
// as a literal, so nothing beside it or below it opens.
func markerRule(path string) string {
	return fmt.Sprintf("(allow file-read-data file-read-metadata (literal %q))\n", path)
}

// WithMarker returns profile, a profile Profile wrote, with an allow of one
// more marker file at its end. An exec runs under its instance's profile with
// a marker of its own added, so what it leaves is told from what the run and
// the other execs left. Nothing in the profile denies the path after that
// allow, and it is in the store, which the profile closes, so it is the only
// rule that opens it.
func WithMarker(profile, marker string) (string, error) {
	if err := sbplPath(marker); err != nil {
		return "", err
	}
	if !strings.HasPrefix(profile, "(version 1)\n") || !strings.HasSuffix(profile, "\n") {
		return "", errors.New("not a profile hull wrote")
	}
	return profile + markerRule(marker), nil
}

// validate runs every check Profile makes before it writes a line.
func validate(p Policy) error {
	for _, port := range p.LoopbackPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("loopback port %d is outside 1..65535", port)
		}
	}
	paths := slices.Concat(p.Private, p.ReadOnly, p.Readable, p.Writable, p.Sockets)
	if p.InstanceDir != "" {
		paths = append(paths, p.InstanceDir)
	}
	if p.LogFile != "" {
		paths = append(paths, p.LogFile)
	}
	if p.Marker != "" {
		paths = append(paths, p.Marker)
	}
	for _, path := range paths {
		if err := sbplPath(path); err != nil {
			return err
		}
	}
	if p.InstanceDir == "" {
		return errors.New("the policy names no instance directory")
	}
	if !underAny(p.Private, p.InstanceDir) {
		return fmt.Errorf("instance directory %s is not under a private root", p.InstanceDir)
	}
	if p.LogFile != "" && !under(p.InstanceDir, p.LogFile) {
		return fmt.Errorf("log file %s is not in the instance directory", p.LogFile)
	}
	if p.Marker != "" && !samePath(filepath.Dir(p.Marker), p.InstanceDir) {
		return fmt.Errorf("marker %s is not in the instance directory", p.Marker)
	}
	for _, ro := range p.ReadOnly {
		if slices.ContainsFunc(p.Writable, func(w string) bool { return samePath(w, ro) }) {
			return fmt.Errorf("%s is both read-only and read-write", ro)
		}
	}
	for _, path := range slices.Concat(p.ReadOnly, p.Readable, p.Writable) {
		for _, root := range p.Private {
			if samePath(root, path) {
				return fmt.Errorf("%s is a private root; an allow on it would undo its deny", path)
			}
			if under(path, root) {
				return fmt.Errorf("%s holds the private root %s; an allow on it would undo that deny", path, root)
			}
		}
		if !underAny(p.Private, path) {
			return fmt.Errorf("%s is not under a private root; reads are open there already, "+
				"and the profile gives writes back only under a private root", path)
		}
	}
	for _, d := range p.Sockets {
		if !under(p.InstanceDir, d) || !slices.ContainsFunc(p.Writable, func(w string) bool { return samePath(w, d) }) {
			return fmt.Errorf("socket directory %s is not a writable directory of the instance", d)
		}
	}
	return nil
}

// sbplPath refuses a path that cannot be written into an SBPL string as
// itself. SBPL strings take no escapes hull can rely on, so a quote or a
// backslash would end or change the string, and a control or an invalid
// UTF-8 byte would name a different file from the one hull resolved. A path
// that is not absolute and clean would not match what the kernel looks up.
func sbplPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%q is not an absolute, clean path", p)
	}
	if !utf8.ValidString(p) || strings.ContainsAny(p, `"\`) ||
		strings.ContainsFunc(p, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return fmt.Errorf("%q has a character a sandbox profile cannot hold", p)
	}
	return nil
}

// components splits a clean absolute path into its names; "/" has none.
func components(p string) []string {
	if p == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

// samePath reports whether a and b name the same path on a volume that
// ignores case, as the default APFS volume does.
func samePath(a, b string) bool {
	return slices.EqualFunc(components(a), components(b), strings.EqualFold)
}

// under reports whether p lies strictly below root, ignoring case as
// samePath does.
func under(root, p string) bool {
	cr, cp := components(root), components(p)
	return len(cp) > len(cr) && slices.EqualFunc(cr, cp[:len(cr)], strings.EqualFold)
}

// underAny reports whether p lies strictly below one of roots.
func underAny(roots []string, p string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return under(root, p) })
}

// atOrUnderAny reports whether p is one of roots or lies below one.
func atOrUnderAny(roots []string, p string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return samePath(root, p) || under(root, p) })
}

// pathRules are the allows of the image, the host binary's directory and the
// volumes, ordered by depth: the deepest rule that matches a path comes last
// and wins. Paths at one depth keep the order Readable, ReadOnly, Writable,
// and the order given within each. A read-only path inside a writable one
// carries a write deny of its own, since the writable allow above it would
// otherwise reach it.
func pathRules(p Policy) []string {
	type rule struct {
		depth int
		text  string
	}
	var rules []rule
	add := func(path, text string) {
		rules = append(rules, rule{len(components(path)), text})
	}
	for _, d := range p.Readable {
		add(d, fmt.Sprintf("(allow file-read* (subpath %q))\n", d))
	}
	for _, d := range p.ReadOnly {
		text := fmt.Sprintf("(allow file-read* (subpath %q))\n", d)
		if underAny(p.Writable, d) {
			text += fmt.Sprintf("(deny file-write* (subpath %q))\n", d)
		}
		add(d, text)
	}
	for _, d := range p.Writable {
		add(d, fmt.Sprintf("(allow file-read* file-write* (subpath %q))\n", d))
	}
	slices.SortStableFunc(rules, func(a, b rule) int { return a.depth - b.depth })
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = r.text
	}
	return out
}

// renameGuards are the directories a rename must not move. One is every
// directory above a read-only path that lies in a writable one, up to and
// including the outermost writable path that holds it: renamed, it would
// carry the read-only path to a name no read-only rule matches, where the
// writable rule above it lets it be written. The other is every writable
// path inside a read-only one: moved out, it would take an entry of the
// read-only volume with it. The result is sorted and holds each directory
// once.
func renameGuards(p Policy) []string {
	seen := map[string]bool{}
	for _, ro := range p.ReadOnly {
		if !underAny(p.Writable, ro) {
			continue
		}
		for dir := filepath.Dir(ro); dir != "/" && atOrUnderAny(p.Writable, dir); dir = filepath.Dir(dir) {
			seen[dir] = true
		}
	}
	for _, w := range p.Writable {
		if underAny(p.ReadOnly, w) {
			seen[w] = true
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	slices.Sort(out)
	return out
}

// ancestorsOf returns the directories that need a literal metadata allow so
// a path allowed back under a denied root still resolves: instanceDir, and
// every directory from each Private root (inclusive) down to each allowed
// path (exclusive). A subpath deny on a directory also denies the lookup of
// its own entry, so without these a cd into an allowed home fails on the
// first denied component, though the home itself is allowed.
//
// The result is sorted and holds each directory once, however many roots
// and allowed paths share it.
func ancestorsOf(private []string, instanceDir string, allowed []string) []string {
	seen := map[string]bool{instanceDir: true}
	for _, a := range allowed {
		for _, root := range private {
			if !under(root, a) {
				continue
			}
			for dir := filepath.Dir(a); ; dir = filepath.Dir(dir) {
				seen[dir] = true
				if samePath(dir, root) || dir == "/" {
					break
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	slices.Sort(out)
	return out
}
