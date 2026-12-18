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

package seatbelt

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	home      = "/Users/me"
	instances = "/Users/me/.hull/store/instances"
	web       = instances + "/web"
	rootfs    = "/Users/me/.hull/store/images/sha256-abc/rootfs"
)

// basePolicy is a valid policy for the refusal tests to break one field of.
func basePolicy() Policy {
	return Policy{
		Private:     []string{home, "/Volumes", instances},
		InstanceDir: web,
		Marker:      web + "/marker-0f1e",
		ReadOnly:    []string{rootfs},
		Writable:    []string{web + "/home", web + "/tmp"},
		Sockets:     []string{web + "/home", web + "/tmp"},
	}
}

func TestSBPLPathRefusals(t *testing.T) {
	for _, p := range []string{
		"relative/path",
		"/a/../b",
		`/Users/me/"x`,
		`/Users/me/a\b`,
		"/Users/me/\u009bx",
		"/Users/me/\x00x",
		"/Users/me/\xffx",
	} {
		if err := sbplPath(p); err == nil {
			t.Errorf("sbplPath(%q) accepted", p)
		}
	}
	if err := sbplPath("/Users/me/.hull/store/instances/web/home"); err != nil {
		t.Errorf("plain path refused: %v", err)
	}
	if err := sbplPath("/Users/me/Ünïcode dir"); err != nil {
		t.Errorf("printable non-ASCII path refused: %v", err)
	}
	if err := sbplPath(`/Users/me/"x`); err == nil || !strings.Contains(err.Error(), "a sandbox profile cannot hold") {
		t.Errorf("quote: %v", err)
	}
}

func TestAncestorsOf(t *testing.T) {
	got := ancestorsOf([]string{home, instances}, web, []string{web + "/home"})
	want := []string{home, home + "/.hull", home + "/.hull/store", instances, web}
	if !slices.Equal(got, want) {
		t.Fatalf("ancestorsOf = %q\nwant %q", got, want)
	}

	// Two allowed paths under both roots share every ancestor; each is
	// listed once.
	got = ancestorsOf([]string{home, instances}, web, []string{web + "/home", web + "/tmp", rootfs})
	want = []string{
		home, home + "/.hull", home + "/.hull/store",
		home + "/.hull/store/images", home + "/.hull/store/images/sha256-abc",
		instances, web,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ancestorsOf = %q\nwant %q", got, want)
	}

	// An allowed path under no root adds nothing but the instance directory.
	if got := ancestorsOf([]string{instances}, web, []string{"/opt/x"}); !slices.Equal(got, []string{web}) {
		t.Fatalf("outside every root: %q", got)
	}
}

func TestProfileRefusesBadPorts(t *testing.T) {
	for _, port := range []int{0, -1, 65536} {
		p := basePolicy()
		p.LoopbackPorts = []int{8080, port}
		out, err := Profile(p)
		if err == nil || !strings.Contains(err.Error(), "outside 1..65535") || out != "" {
			t.Errorf("port %d: %q, %v", port, out, err)
		}
	}
}

func TestProfileRefusesAPathOutsideThePrivateRoots(t *testing.T) {
	p := basePolicy()
	p.Writable = append(p.Writable, "/opt/elsewhere")
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "not under a private root") {
		t.Errorf("writable outside: %v", err)
	}

	p = basePolicy()
	p.InstanceDir = "/opt/instances/web"
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "not under a private root") {
		t.Errorf("instance dir outside: %v", err)
	}

	p = basePolicy()
	p.InstanceDir = ""
	if _, err := Profile(p); err == nil {
		t.Error("empty instance dir accepted")
	}

	p = basePolicy()
	p.Writable = append(p.Writable, web+"/a\"b")
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "cannot hold") {
		t.Errorf("quoted writable: %v", err)
	}
}

func TestProfileRefusesAnAllowOnAPrivateRoot(t *testing.T) {
	p := basePolicy()
	p.ReadOnly = []string{home}
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "is a private root") {
		t.Errorf("read-only on a root: %v", err)
	}
	// A root that lies under another root is still a root.
	p = basePolicy()
	p.Writable = []string{instances}
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "is a private root") {
		t.Errorf("writable on a nested root: %v", err)
	}
}

// linesWith returns the lines of profile that start with prefix, in order.
func linesWith(profile, prefix string) []string {
	var out []string
	for _, line := range strings.Split(profile, "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

// readGolden returns testdata/name. The golden files are the spec of the
// profile and are written by hand, so no flag rewrites them.
func readGolden(t *testing.T, name string) string {
	t.Helper()
	blob, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(blob)
}

// mustProfile returns Profile(p) and fails the test on an error.
func mustProfile(t *testing.T, p Policy) string {
	t.Helper()
	out, err := Profile(p)
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}
	return out
}

func TestProfileGolden(t *testing.T) {
	twoPorts := basePolicy()
	twoPorts.LoopbackPorts = []int{8080, 48711, 8080}
	volumes := basePolicy()
	volumes.ReadOnly = append(volumes.ReadOnly, home+"/data")
	volumes.Writable = append(volumes.Writable, home+"/proj")

	for _, tc := range []struct {
		golden string
		policy Policy
	}{
		{"no-ports.sb", basePolicy()},
		{"two-ports.sb", twoPorts},
		{"volumes.sb", volumes},
		{"nested.sb", nestedPolicy()},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			got := mustProfile(t, tc.policy)
			if want := readGolden(t, tc.golden); got != want {
				t.Errorf("profile differs from testdata/%s\ngot:\n%s\nwant:\n%s", tc.golden, got, want)
			}
		})
	}
}

func TestProfileNetworkAllows(t *testing.T) {
	for _, ports := range [][]int{nil, {8080}, {8080, 48711, 8080}, {443, 22, 443, 22, 1}} {
		p := basePolicy()
		p.LoopbackPorts = ports
		out := mustProfile(t, p)
		unique := slices.Compact(slices.Sorted(slices.Values(ports)))

		// The loopback ports alone: no unix socket but under the
		// instance's own home and tmp (TestProfileOwnUnixSockets),
		// mDNSResponder's included, and no other address.
		var allows []string
		for _, line := range linesWith(out, "(allow network") {
			if !strings.Contains(line, " unix-socket (subpath \""+web+"/") {
				allows = append(allows, line)
			}
		}
		if len(allows) != len(unique) {
			t.Errorf("ports %v: %d network allows, want %d:\n%s",
				ports, len(allows), len(unique), strings.Join(allows, "\n"))
		}
		if strings.Contains(out, ResolverSocket) {
			t.Errorf("ports %v: the profile names the resolver socket:\n%s", ports, out)
		}
		for _, name := range resolverServices {
			if !strings.Contains(out, fmt.Sprintf("(global-name %q)", name)) {
				t.Errorf("ports %v: the profile does not deny the mach service %s", ports, name)
			}
		}
		loopback := linesWith(out, `(allow network-outbound (remote ip4 "localhost:`)
		if len(loopback) != len(unique) {
			t.Errorf("ports %v: loopback allows %q", ports, loopback)
		}
		if !strings.Contains(out, "(deny network-outbound)\n") ||
			!strings.Contains(out, "(deny network-inbound)\n") {
			t.Errorf("ports %v: a network deny is missing", ports)
		}
	}
}

func TestProfileDenies(t *testing.T) {
	p := basePolicy()
	p.LoopbackPorts = []int{8080}
	p.ReadOnly = append(p.ReadOnly, home+"/data")
	out := mustProfile(t, p)

	for _, want := range []string{
		`(global-name "com.apple.nsurlsessiond")`,
		`(global-name "com.apple.nsurlsessiond-launchondemand")`,
		`(deny mach-lookup (global-name "com.apple.SecurityServer"))`,
		`(deny mach-lookup (global-name "com.apple.pasteboard.1"))`,
		`(global-name "com.apple.DiskArbitration.diskarbitrationd")`,
		`(global-name "com.apple.DiskArbitration.DiskArbitrationAgent")`,
		`(deny file-ioctl (ioctl-command TIOCSTI))`,
		`(deny file-read* file-write* (regex #"^/dev/bpf[0-9]+$"))`,
		`(deny file-read* file-write* (regex #"^/dev/ttys[0-9]+$"))`,
		"(deny signal)\n(allow signal (target same-sandbox))\n",
		"(deny lsopen)\n",
		"(deny appleevent-send)\n",
		"(deny user-preference-read)\n(deny user-preference-write)\n",
		"(deny ipc-sysv-shm)\n(deny ipc-sysv-sem)\n(deny ipc-sysv-msg)\n",
		"(deny syscall-unix (syscall-number SYS_shmsys SYS_shmat SYS_shmctl SYS_shmdt SYS_shmget " +
			"SYS_semsys SYS_semctl SYS_semget SYS_semop SYS_msgsys SYS_msgctl SYS_msgget SYS_msgsnd SYS_msgrcv))\n",
		"(allow pseudo-tty)\n",
		`(allow file-read* file-write* file-ioctl (require-all (regex #"^/dev/ttys[0-9]+$") ` +
			`(extension "com.apple.sandbox.pty")))`,
		`(deny file-read* file-write* (regex #"^/dev/r?disk[0-9]+(s[0-9]+)*$"))`,
		"(deny file-mount)\n(deny file-unmount)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("profile lacks %s", want)
		}
	}

	// The log a detached run writes to answers fstat, and nothing else in
	// the instance directory does.
	p.LogFile = web + "/log"
	if out := mustProfile(t, p); !strings.Contains(out, `(allow file-read-metadata (literal "`+web+`/log"))`) {
		t.Errorf("profile lacks the log's metadata allow:\n%s", out)
	}
	p.LogFile = home + "/elsewhere.log"
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "is not in the instance directory") {
		t.Errorf("a log outside the instance directory: err = %v, want a refusal", err)
	}

	// The process's own POSIX shared memory and semaphores work.
	if strings.Contains(out, "ipc-posix") {
		t.Errorf("profile denies POSIX IPC:\n%s", strings.Join(linesWith(out, "ipc-posix"), "\n"))
	}

	// Seatbelt takes the last rule that matches, so the write deny has to
	// come before every file allow, and the deny of the user's terminals
	// before the allow of the process's own.
	lines := strings.Split(out, "\n")
	ttys := slices.Index(lines, `(deny file-read* file-write* (regex #"^/dev/ttys[0-9]+$"))`)
	own := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "com.apple.sandbox.pty") })
	if ttys < 0 || own < ttys {
		t.Errorf("the allow of the process's own ttys (line %d) does not follow the ttys deny (line %d)", own, ttys)
	}
	deny := slices.Index(lines, "(deny file-write*)")
	if deny < 0 {
		t.Fatal("profile has no (deny file-write*)")
	}
	for i, line := range lines {
		if strings.HasPrefix(line, "(allow file-") && i < deny {
			t.Errorf("line %d %q comes before (deny file-write*) at %d", i, line, deny)
		}
	}
}

func TestProfileRefusesUnwritablePaths(t *testing.T) {
	for _, bad := range []string{
		web + "/a\"b",
		web + `/a\b`,
		web + "/a\u0085b",
		web + "/a\u009bb",
	} {
		p := basePolicy()
		p.Writable = append(p.Writable, bad)
		out, err := Profile(p)
		if err == nil || out != "" {
			t.Errorf("writable %q: %q, %v", bad, out, err)
		}
	}

	p := basePolicy()
	p.ReadOnly = []string{"/Volumes"}
	out, err := Profile(p)
	if err == nil || out != "" || !strings.Contains(err.Error(), "is a private root") {
		t.Errorf("read-only equal to a private root: %q, %v", out, err)
	}
}

func TestProfileAncestorMetadataAllows(t *testing.T) {
	p := basePolicy()
	p.ReadOnly = append(p.ReadOnly, home+"/data")
	p.Writable = append(p.Writable, home+"/proj")
	got := linesWith(mustProfile(t, p), "(allow file-read-metadata (literal")

	var want []string
	for _, dir := range []string{
		home,
		home + "/.hull",
		home + "/.hull/store",
		home + "/.hull/store/images",
		home + "/.hull/store/images/sha256-abc",
		instances,
		web,
	} {
		want = append(want, `(allow file-read-metadata (literal "`+dir+`"))`)
	}
	if !slices.Equal(got, want) {
		t.Errorf("metadata allows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A subpath deny on instances/ also denies the lookup of instances/web, so
// without its own literal allow a cd into instances/web/home fails although
// the home is allowed.
func TestProfileInstanceDirResolvesUnderADeniedParent(t *testing.T) {
	out := mustProfile(t, basePolicy())
	lines := strings.Split(out, "\n")

	literal := slices.Index(lines, `(allow file-read-metadata (literal "`+web+`"))`)
	if literal < 0 {
		t.Fatalf("no metadata allow for the instance directory:\n%s", out)
	}
	parentDeny := slices.Index(lines, `(deny file-read* file-write* (subpath "`+instances+`"))`)
	if parentDeny < 0 || parentDeny > literal {
		t.Errorf("parent deny at %d, instance literal at %d", parentDeny, literal)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "(allow") && strings.Contains(line, `(subpath "`+instances+`")`) {
			t.Errorf("the instances directory is allowed back: %s", line)
		}
		if strings.Contains(line, `(subpath "`+web+`")`) {
			t.Errorf("the instance directory is opened as a subpath: %s", line)
		}
	}
}

// The marker is the one file of the instance directory the process may read,
// as a literal after the store's deny, and nothing denies it after; it must
// be in the instance directory itself. An exec's marker is added at the end.
func TestProfileMarker(t *testing.T) {
	p := basePolicy()
	out := mustProfile(t, p)
	lines := strings.Split(out, "\n")
	rule := `(allow file-read-data file-read-metadata (literal "` + p.Marker + `"))`
	at := slices.Index(lines, rule)
	deny := slices.Index(lines, `(deny file-read* file-write* (subpath "`+instances+`"))`)
	if at < 0 || deny < 0 || at < deny {
		t.Fatalf("marker allow at %d, store deny at %d:\n%s", at, deny, out)
	}
	for i, line := range lines[at+1:] {
		if strings.HasPrefix(line, "(deny file-read") && !strings.Contains(line, "(regex") {
			t.Errorf("line %d %q follows the marker allow and may deny it", at+1+i, line)
		}
	}
	p.Marker = ""
	if out := mustProfile(t, p); strings.Contains(out, "file-read-data file-read-metadata") {
		t.Errorf("no marker, yet the profile allows one:\n%s", out)
	}
	for _, bad := range []string{web + "/home/marker", instances + "/marker", home + "/marker", "marker"} {
		p.Marker = bad
		if _, err := Profile(p); err == nil {
			t.Errorf("marker %s: accepted", bad)
		}
	}

	execMarker := web + "/marker-0f1e-exec-77"
	got, err := WithMarker(out, execMarker)
	if err != nil {
		t.Fatal(err)
	}
	if want := out + `(allow file-read-data file-read-metadata (literal "` + execMarker + "\"))\n"; got != want {
		t.Errorf("WithMarker added\n%s", strings.TrimPrefix(got, out))
	}
	for _, c := range []struct{ profile, marker string }{
		{out, web + `/a"b`},
		{out, "rel"},
		{"", execMarker},
		{"(allow default)\n", execMarker},
	} {
		if _, err := WithMarker(c.profile, c.marker); err == nil {
			t.Errorf("WithMarker(%.20q, %q) accepted", c.profile, c.marker)
		}
	}
}

// nestedPolicy has volumes four deep, read-write, read-only, read-write and
// read-only again, given shallowest last so the order is the profile's work.
func nestedPolicy() Policy {
	p := basePolicy()
	p.ReadOnly = append(p.ReadOnly, home+"/p/x/ro/rw2/m/ro2", home+"/p/x/ro")
	p.Writable = append(p.Writable, home+"/p/x/ro/rw2", home+"/p")
	return p
}

// A read-only path equal to a read-write one is refused, in any case.
func TestProfileRefusesReadOnlyEqualToWritable(t *testing.T) {
	for _, ro := range []string{home + "/proj", home + "/PROJ"} {
		p := basePolicy()
		p.Writable = append(p.Writable, home+"/proj")
		p.ReadOnly = append(p.ReadOnly, ro)
		if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "both read-only and read-write") {
			t.Errorf("read-only %s equal to the read-write %s/proj: err = %v, want a refusal", ro, home, err)
		}
	}
}

// Seatbelt takes the last rule that matches, so at every depth the deepest
// volume's rule must come after the rules of the volumes that hold it. Each
// read-only level carries its own write deny, and the directories a rename
// would carry a read-only level out of the rules through are guarded.
func TestProfileNestedVolumesDeepestRuleWins(t *testing.T) {
	out := mustProfile(t, nestedPolicy())
	lines := strings.Split(out, "\n")
	at := func(line string) int {
		t.Helper()
		i := slices.Index(lines, line)
		if i < 0 {
			t.Fatalf("profile lacks %s:\n%s", line, out)
		}
		return i
	}
	order := []int{
		at(`(allow file-read* file-write* (subpath "` + home + `/p"))`),
		at(`(allow file-read* (subpath "` + home + `/p/x/ro"))`),
		at(`(deny file-write* (subpath "` + home + `/p/x/ro"))`),
		at(`(allow file-read* file-write* (subpath "` + home + `/p/x/ro/rw2"))`),
		at(`(allow file-read* (subpath "` + home + `/p/x/ro/rw2/m/ro2"))`),
		at(`(deny file-write* (subpath "` + home + `/p/x/ro/rw2/m/ro2"))`),
	}
	if !slices.IsSorted(order) {
		t.Errorf("path rules out of depth order (lines %v):\n%s", order, out)
	}
	var guards []string
	for _, dir := range []string{"/p", "/p/x", "/p/x/ro", "/p/x/ro/rw2", "/p/x/ro/rw2/m"} {
		line := `(deny file-write* (literal "` + home + dir + `"))`
		guards = append(guards, line)
		if at(line) < order[len(order)-1] {
			t.Errorf("guard %s comes before the last path rule", line)
		}
	}
	if got := linesWith(out, "(deny file-write* (literal"); !slices.Equal(got, guards) {
		t.Errorf("rename guards:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(guards, "\n"))
	}
}

// A read-only volume spelled in another case than the read-write one that
// holds it is still inside it, as APFS sees it, and keeps its write deny.
func TestProfileNestedVolumesIgnoreCase(t *testing.T) {
	p := basePolicy()
	p.Writable = append(p.Writable, home+"/Code")
	p.ReadOnly = append(p.ReadOnly, home+"/code/secrets")
	out := mustProfile(t, p)
	for _, want := range []string{
		`(deny file-write* (subpath "` + home + `/code/secrets"))`,
		`(deny file-write* (literal "` + home + `/code"))`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("profile lacks %s:\n%s", want, out)
		}
	}
}

// An allow that holds a private root would undo its deny, in any case and
// whatever kind of allow it is.
func TestProfileRefusesAnAllowHoldingAPrivateRoot(t *testing.T) {
	for _, set := range []func(*Policy, string){
		func(p *Policy, d string) { p.Writable = append(p.Writable, d) },
		func(p *Policy, d string) { p.ReadOnly = append(p.ReadOnly, d) },
		func(p *Policy, d string) { p.Readable = append(p.Readable, d) },
	} {
		for _, d := range []string{home + "/.hull", home + "/.HULL/Store"} {
			p := basePolicy()
			set(&p, d)
			if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "holds the private root") {
				t.Errorf("allow on %s: err = %v, want a refusal", d, err)
			}
		}
	}
	p := basePolicy()
	p.Writable = append(p.Writable, "/VOLUMES")
	if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "is a private root") {
		t.Errorf("allow on /VOLUMES: err = %v, want a refusal", err)
	}
}

func TestSamePathAndUnder(t *testing.T) {
	for _, tc := range []struct {
		a, b        string
		same, under bool
	}{
		{"/Users/me", "/users/ME", true, false},
		{"/Users/me", "/Users/me/x", false, true},
		{"/Users/me", "/USERS/me/x/y", false, true},
		{"/Users/me", "/Users/meX", false, false},
		{"/", "/a", false, true},
		{"/", "/", true, false},
	} {
		if got := samePath(tc.a, tc.b); got != tc.same {
			t.Errorf("samePath(%q, %q) = %v", tc.a, tc.b, got)
		}
		if got := under(tc.a, tc.b); got != tc.under {
			t.Errorf("under(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

// A Readable path is there for lookup, so a read-write volume that equals or
// holds it stays writable and the profile adds no write deny for it.
func TestProfileReadableUnderWritableStaysWritable(t *testing.T) {
	p := basePolicy()
	p.Readable = []string{home + "/proj", home + "/proj/bin"}
	p.Writable = append(p.Writable, home+"/proj")
	out := mustProfile(t, p)
	if !strings.Contains(out, `(allow file-read* file-write* (subpath "`+home+`/proj"))`) {
		t.Errorf("the read-write volume lost its allow:\n%s", out)
	}
	if strings.Contains(out, `(deny file-write* (subpath`) {
		t.Errorf("a Readable path got a write deny:\n%s", out)
	}
}

func TestProfileAllowsTheInit(t *testing.T) {
	p := basePolicy()
	if got := mustProfile(t, p); strings.Contains(got, "process-exec") {
		t.Errorf("a policy with no Init allows an exec:\n%s", got)
	}
	p.Init = "/usr/local/bin/hull"
	want := `(allow file-read* process-exec (literal "/usr/local/bin/hull"))`
	if got := mustProfile(t, p); !strings.Contains(got, want) {
		t.Errorf("profile lacks %s:\n%s", want, got)
	}
}

// The instance's home and tmp take its own unix sockets: bind and listen
// (network-inbound) on a local address under them, connect
// (network-outbound) to a remote one. The allows follow both network denies,
// nothing after them names the network, and no other unix-socket rule is
// written.
func TestProfileOwnUnixSockets(t *testing.T) {
	out := mustProfile(t, basePolicy())
	var want []string
	for _, d := range []string{web + "/home", web + "/tmp"} {
		want = append(want,
			fmt.Sprintf("(allow network-inbound (local unix-socket (subpath %q)))", d),
			fmt.Sprintf("(allow network-outbound (remote unix-socket (subpath %q)))", d))
	}
	var got []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "unix-socket") {
			got = append(got, line)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unix-socket rules = %q\nwant %q", got, want)
	}
	lines := strings.Split(out, "\n")
	first := slices.Index(lines, want[0])
	for _, deny := range []string{"(deny network-outbound)", "(deny network-inbound)"} {
		if i := slices.Index(lines, deny); i < 0 || i > first {
			t.Errorf("%s at line %d, want it before the socket allows at %d", deny, i, first)
		}
	}
	for i, line := range lines[first+len(want):] {
		if strings.Contains(line, "network") {
			t.Errorf("line %d after the socket allows names the network: %s", first+len(want)+i, line)
		}
	}

	p := basePolicy()
	p.Sockets = nil
	if out := mustProfile(t, p); strings.Contains(out, "unix-socket") {
		t.Errorf("a policy with no socket directories allows a unix socket:\n%s", out)
	}
}

// A socket directory must be a writable directory in the instance: one
// outside it, or one the process cannot write, would let it reach a socket
// something else bound.
func TestProfileRefusesASocketDirectoryNotTheInstances(t *testing.T) {
	for _, d := range []string{
		instances + "/other/tmp", // another instance's
		web,                      // the instance directory itself, which holds sock
		web + "/sock",            // in the instance, not writable
		home + "/proj",           // writable, not in the instance
		"/private/tmp",
	} {
		p := basePolicy()
		p.Writable = append(p.Writable, home+"/proj")
		p.Sockets = append(p.Sockets, d)
		if _, err := Profile(p); err == nil || !strings.Contains(err.Error(), "not a writable directory of the instance") {
			t.Errorf("socket directory %s: err = %v, want a refusal", d, err)
		}
	}
	p := basePolicy()
	p.Sockets = []string{web + "/TMP"}
	if _, err := Profile(p); err != nil {
		t.Errorf("socket directory in another case: %v", err)
	}
}
