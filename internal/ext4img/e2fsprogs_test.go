package ext4img

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// e2fsprogsDirs are searched after PATH. Homebrew keeps e2fsprogs out
// of PATH because it is keg-only.
var e2fsprogsDirs = []string{"/opt/homebrew/opt/e2fsprogs/sbin", "/usr/local/opt/e2fsprogs/sbin", "/usr/sbin", "/sbin"}

// findTool looks an e2fsprogs binary up in PATH, then in the usual
// places. It returns "" when there is none.
func findTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range e2fsprogsDirs {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// tool finds an e2fsprogs binary or skips the test with a message that
// says what is missing.
func tool(t testing.TB, name string) string {
	t.Helper()
	p := findTool(name)
	if p == "" {
		t.Skipf("skipping: %s not found in PATH or %v (install e2fsprogs to run the ext4 checks)", name, e2fsprogsDirs)
	}
	return p
}

func run(t testing.TB, bin string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s: %v", bin, err)
		}
		code = ee.ExitCode()
	}
	return out.String(), code
}

// fsck runs e2fsck -fn and fails the test unless it exits 0. The output
// is logged so a run shows the exit status and the summary line.
func fsck(t testing.TB, img string) {
	t.Helper()
	out, code := run(t, tool(t, "e2fsck"), "-fn", img)
	t.Logf("e2fsck -fn %s: exit %d\n%s", filepath.Base(img), code, strings.TrimSpace(out))
	if code != 0 {
		t.Fatalf("e2fsck -fn exited %d", code)
	}
}

// ext reads an image through debugfs.
type ext struct {
	t   testing.TB
	img string
	bin string
}

func openExt(t testing.TB, img string) *ext {
	return &ext{t: t, img: img, bin: tool(t, "debugfs")}
}

func (e *ext) cmd(c string) string {
	e.t.Helper()
	out, code := run(e.t, e.bin, "-R", c, e.img)
	if code != 0 {
		e.t.Fatalf("debugfs %q exited %d: %s", c, code, out)
	}
	return out
}

// istat is the part of `debugfs stat` the tests compare.
type istat struct {
	exists bool
	typ    string
	mode   int // octal permission bits including setuid, setgid, sticky
	uid    int
	gid    int
	size   int64
	links  int
	inode  int
	link   string // fast symlink target
	dev    string // "major:minor" in hex as debugfs prints it
	xattrs []string
	mtime  int64
}

var (
	reInode = regexp.MustCompile(`Inode: (\d+)\s+Type: ([A-Za-z ]+?)\s+Mode:\s+(\d+)`)
	reOwner = regexp.MustCompile(`User:\s+(\d+)\s+Group:\s+(\d+)(?:\s+Project:\s+\d+)?\s+Size: (\d+)`)
	reLinks = regexp.MustCompile(`Links: (\d+)`)
	reFast  = regexp.MustCompile(`Fast link dest: "(.*)"`)
	reDev   = regexp.MustCompile(`Device major/minor number: ([0-9a-f]+):([0-9a-f]+)`)
	reXattr = regexp.MustCompile(`^\s+(\S+) \(\d+\)`)
	reMtime = regexp.MustCompile(`mtime: 0x([0-9a-f]+):`)
)

func (e *ext) stat(path string) istat {
	e.t.Helper()
	out := e.cmd("stat " + path)
	if strings.Contains(out, "File not found") || strings.Contains(out, "is not a directory") {
		return istat{}
	}
	s := istat{exists: true}
	m := reInode.FindStringSubmatch(out)
	if m == nil {
		e.t.Fatalf("stat %s: no inode line in\n%s", path, out)
	}
	s.inode, _ = strconv.Atoi(m[1])
	s.typ = m[2]
	mode, _ := strconv.ParseInt(m[3], 8, 32)
	s.mode = int(mode)
	if m := reOwner.FindStringSubmatch(out); m != nil {
		s.uid, _ = strconv.Atoi(m[1])
		s.gid, _ = strconv.Atoi(m[2])
		s.size, _ = strconv.ParseInt(m[3], 10, 64)
	} else {
		e.t.Fatalf("stat %s: no owner line in\n%s", path, out)
	}
	if m := reLinks.FindStringSubmatch(out); m != nil {
		s.links, _ = strconv.Atoi(m[1])
	}
	if m := reFast.FindStringSubmatch(out); m != nil {
		s.link = m[1]
	}
	if m := reDev.FindStringSubmatch(out); m != nil {
		s.dev = m[1] + ":" + m[2]
	}
	if m := reMtime.FindStringSubmatch(out); m != nil {
		v, _ := strconv.ParseInt(m[1], 16, 64)
		s.mtime = v
	}
	inX := false
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "Extended attributes:") {
			inX = true
			continue
		}
		if inX {
			if m := reXattr.FindStringSubmatch(ln); m != nil {
				s.xattrs = append(s.xattrs, m[1])
			} else {
				inX = false
			}
		}
	}
	slices.Sort(s.xattrs)
	return s
}

// names lists a directory, without . and ..
func (e *ext) names(dir string) []string {
	e.t.Helper()
	out := e.cmd("ls -p " + dir)
	var names []string
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Split(ln, "/")
		// /inode/mode/uid/gid/name/size/
		if len(f) < 6 || f[5] == "." || f[5] == ".." || f[5] == "" {
			continue
		}
		names = append(names, f[5])
	}
	slices.Sort(names)
	return names
}

// read returns a file's content, without debugfs's banner line.
func (e *ext) read(path string) string {
	e.t.Helper()
	out, code := run(e.t, e.bin, "-R", "cat "+path, e.img)
	if code != 0 {
		e.t.Fatalf("cat %s exited %d", path, code)
	}
	if i := strings.Index(out, "\n"); i >= 0 && strings.HasPrefix(out, "debugfs ") {
		return out[i+1:]
	}
	return out
}

// fixtureExt builds the fixture lower and opens it.
func fixtureExt(t *testing.T) *ext {
	t.Helper()
	tool(t, "e2fsck")
	img := filepath.Join(t.TempDir(), "lower.ext4")
	buildLowerFile(t, img, fixtureLayers(t), LowerOptions{})
	return openExt(t, img)
}

func wantStat(t *testing.T, e *ext, path string, want istat) {
	t.Helper()
	got := e.stat(path)
	// Compare only what the case sets: zero fields in want are not
	// checked, except the identity ones.
	chk := func(name string, g, w any, skip bool) {
		if !skip && g != w {
			t.Errorf("%s: %s = %v, want %v", path, name, g, w)
		}
	}
	chk("exists", got.exists, want.exists, false)
	if !want.exists {
		return
	}
	chk("type", got.typ, want.typ, want.typ == "")
	chk("mode", got.mode, want.mode, want.mode == 0)
	chk("uid", got.uid, want.uid, false)
	chk("gid", got.gid, want.gid, false)
	chk("size", got.size, want.size, want.size == 0)
	chk("links", got.links, want.links, want.links == 0)
	chk("link", got.link, want.link, want.link == "")
	chk("dev", got.dev, want.dev, want.dev == "")
	chk("mtime", got.mtime, want.mtime, want.mtime == 0)
	if want.xattrs != nil && !slices.Equal(got.xattrs, want.xattrs) {
		t.Errorf("%s: xattrs = %v, want %v", path, got.xattrs, want.xattrs)
	}
}

func TestExt4LowerChecksClean(t *testing.T) {
	e := fixtureExt(t)
	fsck(t, e.img)
}

func TestExt4WhiteoutsAbsentAndNeverWritten(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/gone", istat{})
	wantStat(t, e, "/gone/a", istat{})
	wantStat(t, e, "/wh/rm", istat{})
	if got := e.names("/wh"); !slices.Equal(got, []string{"keep"}) {
		t.Errorf("/wh holds %v, want [keep]", got)
	}
	raw, err := os.ReadFile(e.img)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".wh.", ".wh..wh.plnk", "gone"} {
		if name == "gone" {
			continue
		}
		if bytes.Contains(raw, []byte(name)) {
			t.Errorf("the image contains %q", name)
		}
	}
	// No overlay-style whiteout (a 0:0 character device) either.
	for _, p := range []string{"/wh/rm", "/gone"} {
		if e.stat(p).exists {
			t.Errorf("%s exists", p)
		}
	}
	for _, d := range []string{"/", "/wh", "/cfg", "/dev"} {
		for _, n := range e.names(d) {
			if s := e.stat(filepath.ToSlash(filepath.Join(d, n))); s.typ == "character special" && s.dev == "00:00" {
				t.Errorf("%s/%s is a 0:0 whiteout device", d, n)
			}
		}
	}
}

func TestExt4OpaqueDirectory(t *testing.T) {
	e := fixtureExt(t)
	if got := e.names("/cfg"); !slices.Equal(got, []string{"new1"}) {
		t.Errorf("/cfg holds %v, want [new1]", got)
	}
	wantStat(t, e, "/cfg", istat{exists: true, typ: "directory", mode: 0o755})
	// No overlay xattr either: the lower is already flat.
	if s := e.stat("/cfg"); len(s.xattrs) != 0 {
		t.Errorf("/cfg has xattrs %v", s.xattrs)
	}
}

func TestExt4ReplacedByDifferentType(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/swap", istat{exists: true, typ: "directory", mode: 0o755})
	if got := e.names("/swap"); !slices.Equal(got, []string{"inner"}) {
		t.Errorf("/swap holds %v", got)
	}
	wantStat(t, e, "/dirtofile", istat{exists: true, typ: "regular", mode: 0o600, size: 10})
	if got := e.read("/dirtofile"); got != "now a file" {
		t.Errorf("/dirtofile = %q", got)
	}
	wantStat(t, e, "/dirtofile/child", istat{})
}

func TestExt4DirectoriesCarryTheTopLayersMetadata(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/etc", istat{exists: true, typ: "directory", mode: 0o750, uid: 3, gid: 4})
	// Parents no layer has an entry for: root-owned 0755.
	wantStat(t, e, "/implicit", istat{exists: true, typ: "directory", mode: 0o755})
	wantStat(t, e, "/implicit/deep", istat{exists: true, typ: "directory", mode: 0o755})
	wantStat(t, e, "/implicit/deep/f", istat{exists: true, typ: "regular", mode: 0o644, size: 4})
	if got := e.read("/etc/passwd"); !strings.HasPrefix(got, "root:x:0:0:root:/root:/bin/ash\n") {
		t.Errorf("/etc/passwd is the lower layer's copy: %q", got)
	}
}

func TestExt4HardLinks(t *testing.T) {
	e := fixtureExt(t)
	busybox := e.stat("/bin/busybox")
	if !busybox.exists || busybox.links != 3 {
		t.Fatalf("/bin/busybox: %+v", busybox)
	}
	for _, p := range []string{"/bin/sh", "/bin/ls"} {
		if s := e.stat(p); s.inode != busybox.inode || s.links != 3 {
			t.Errorf("%s: inode %d links %d, want inode %d links 3", p, s.inode, s.links, busybox.inode)
		}
	}
	if got := e.read("/bin/sh"); got != "BUSYBOX-BINARY" {
		t.Errorf("/bin/sh = %q", got)
	}
	// data/orig was replaced above the layer that linked to it: the two
	// names are separate files with their own content and link counts.
	orig, link := e.stat("/data/orig"), e.stat("/data/link")
	if orig.inode == link.inode {
		t.Errorf("data/orig and data/link still share inode %d", orig.inode)
	}
	if orig.links != 1 || link.links != 1 {
		t.Errorf("link counts: orig %d, link %d, want 1 and 1", orig.links, link.links)
	}
	if g := e.read("/data/orig"); g != "orig v2" {
		t.Errorf("data/orig = %q", g)
	}
	if g := e.read("/data/link"); g != "orig v1" {
		t.Errorf("data/link = %q", g)
	}
	wantStat(t, e, "/data/orig", istat{exists: true, mode: 0o600})
}

func TestExt4OwnersAndModes(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/etc/shadow", istat{exists: true, typ: "regular", mode: 0o640, gid: 42, size: 9, links: 1})
	wantStat(t, e, "/usr/bin/sudo", istat{exists: true, typ: "regular", mode: 0o4755})
	wantStat(t, e, "/usr/bin/wall", istat{exists: true, typ: "regular", mode: 0o2755, gid: 5})
	wantStat(t, e, "/tmp", istat{exists: true, typ: "directory", mode: 0o1777})
}

func TestExt4SymlinksDevicesAndFifos(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/lib/libfoo.so", istat{exists: true, typ: "symlink", mode: 0o777, link: "libfoo.so.1", size: 11})
	long := strings.Repeat("d/", 40) + "end"
	wantStat(t, e, "/lib/long", istat{exists: true, typ: "symlink", mode: 0o777, size: int64(len(long))})
	if got := strings.TrimSpace(e.read("/lib/long")); got != long {
		t.Errorf("/lib/long -> %q", got)
	}
	wantStat(t, e, "/dev/null", istat{exists: true, typ: "character special", mode: 0o666, dev: "01:03"})
	wantStat(t, e, "/dev/loop0", istat{exists: true, typ: "block special", mode: 0o660, gid: 6, dev: "07:00"})
	wantStat(t, e, "/dev/fifo", istat{exists: true, typ: "FIFO", mode: 0o600})
}

func TestExt4Xattrs(t *testing.T) {
	e := fixtureExt(t)
	wantStat(t, e, "/usr/bin/ping", istat{exists: true, typ: "regular", mode: 0o755, xattrs: []string{"security.capability", "user.note"}})
	out := e.cmd("ea_get /usr/bin/ping security.capability")
	if !strings.Contains(out, "01 00 00 02 00 20") {
		t.Errorf("security.capability value: %s", out)
	}
	wantStat(t, e, "/usr/bin/wall", istat{exists: true, mode: 0o2755, gid: 5, xattrs: nil})
	if s := e.stat("/usr/bin/wall"); len(s.xattrs) != 0 {
		t.Errorf("wall has xattrs %v", s.xattrs)
	}
}

func TestExt4ModificationTimes(t *testing.T) {
	e := fixtureExt(t)
	if got := e.stat("/etc/group").mtime; got != t0.Unix() {
		t.Errorf("/etc/group mtime %d, want %d", got, t0.Unix())
	}
	// A path no layer names gets the epoch, not the build time.
	if got := e.stat("/implicit").mtime; got != 0 {
		t.Errorf("/implicit mtime %d, want 0", got)
	}
}

func TestExt4NamesDifferingByCase(t *testing.T) {
	e := fixtureExt(t)
	if got := e.names("/opt"); !slices.Equal(got, []string{"README", "Readme"}) {
		t.Fatalf("/opt holds %v", got)
	}
	if a, b := e.read("/opt/README"), e.read("/opt/Readme"); a != "upper" || b != "mixed" {
		t.Errorf("README = %q, Readme = %q", a, b)
	}
}

func TestExt4FileContents(t *testing.T) {
	e := fixtureExt(t)
	for p, want := range map[string]string{
		"/etc/hosts":       "127.0.0.1 localhost\n",
		"/etc/group":       "root:x:0:\n",
		"/lib/libfoo.so.1": "ELF",
		"/big":             strings.Repeat("0123456789abcdef", 1024),
	} {
		if got := e.read(p); got != want {
			t.Errorf("%s = %.40q (%d bytes), want %d bytes", p, got, len(got), len(want))
		}
	}
}
