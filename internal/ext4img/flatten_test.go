package ext4img

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// t0 is the base mtime of the fixtures. Whole seconds, so a round trip
// through an ext4 inode compares equal.
var t0 = time.Unix(1_700_000_000, 0).UTC()

// fe is one fixture tar entry.
type fe struct {
	name   string
	typ    byte
	mode   int64
	uid    int
	gid    int
	link   string
	body   string
	major  int64
	minor  int64
	mtime  time.Time
	xattrs map[string]string
}

func (e fe) header() *tar.Header {
	h := &tar.Header{
		Name:     e.name,
		Typeflag: e.typ,
		Mode:     e.mode,
		Uid:      e.uid,
		Gid:      e.gid,
		Linkname: e.link,
		Size:     int64(len(e.body)),
		Devmajor: e.major,
		Devminor: e.minor,
		ModTime:  e.mtime,
		Format:   tar.FormatPAX,
	}
	if h.ModTime.IsZero() {
		h.ModTime = t0
	}
	if e.typ != tar.TypeReg {
		h.Size = 0
	}
	for k, v := range e.xattrs {
		if h.PAXRecords == nil {
			h.PAXRecords = map[string]string{}
		}
		h.PAXRecords["SCHILY.xattr."+k] = v
	}
	return h
}

func dir(name string, mode int64) fe { return fe{name: name, typ: tar.TypeDir, mode: mode} }
func file(name string, mode int64, body string) fe {
	return fe{name: name, typ: tar.TypeReg, mode: mode, body: body}
}
func sym(name, to string) fe { return fe{name: name, typ: tar.TypeSymlink, mode: 0o777, link: to} }
func hard(name, to string) fe {
	return fe{name: name, typ: tar.TypeLink, mode: 0o644, link: to}
}
func wh(name string) fe { return fe{name: name, typ: tar.TypeReg, mode: 0o644} }

// layerOf builds one tar layer.
func layerOf(t testing.TB, entries ...fe) Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if err := tw.WriteHeader(e.header()); err != nil {
			t.Fatalf("%s: %v", e.name, err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// rawLayerOf builds a layer from headers written as given, without the
// fixture defaults.
func rawLayerOf(t testing.TB, hdrs ...*tar.Header) Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

var typeChar = map[byte]string{
	tar.TypeDir: "d", tar.TypeReg: "f", tar.TypeSymlink: "l", tar.TypeLink: "h",
	tar.TypeChar: "c", tar.TypeBlock: "b", tar.TypeFifo: "p",
}

// summarize flattens the layers and renders every entry as one line:
//
//	<type> <name> <mode> <uid>:<gid> [-> link] [dev M:m] [xattr k=v ...] [data=...] [mtime=...]
//
// mtime only appears when it is not t0.
func summarize(t testing.TB, layers ...Layer) []string {
	t.Helper()
	flat, err := Flatten(layers)
	if err != nil {
		t.Fatalf("Flatten: %v", err)
	}
	var out []string
	for e, err := range flat.All() {
		if err != nil {
			t.Fatalf("All: %v", err)
		}
		h := e.Header
		s := fmt.Sprintf("%s %s %04o %d:%d", typeChar[h.Typeflag], h.Name, h.Mode, h.Uid, h.Gid)
		if h.Linkname != "" {
			s += " -> " + h.Linkname
		}
		if h.Typeflag == tar.TypeChar || h.Typeflag == tar.TypeBlock {
			s += fmt.Sprintf(" dev %d:%d", h.Devmajor, h.Devminor)
		}
		var xs []string
		for k, v := range h.PAXRecords {
			xs = append(xs, strings.TrimPrefix(k, "SCHILY.xattr.")+"="+v)
		}
		slices.Sort(xs)
		for _, x := range xs {
			s += " xattr " + x
		}
		if e.Data != nil {
			b, err := io.ReadAll(e.Data)
			if err != nil {
				t.Fatal(err)
			}
			s += fmt.Sprintf(" data=%q", b)
		}
		if len(e.Aliases) > 0 {
			s += " aliases=" + strings.Join(e.Aliases, ",")
		}
		if h.Typeflag != tar.TypeLink && !h.ModTime.Equal(t0) {
			s += fmt.Sprintf(" mtime=%d", h.ModTime.Unix())
		}
		out = append(out, s)
	}
	if len(out) != flat.Len() {
		t.Fatalf("Len() = %d, All yielded %d", flat.Len(), len(out))
	}
	return out
}

func wantLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	t.Errorf("entries differ\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
}

func TestFlattenWhiteoutRemovesLowerEntry(t *testing.T) {
	l0 := layerOf(t, dir("d/", 0o755), file("d/keep", 0o644, "k"), file("d/gone", 0o644, "g"), file("top", 0o644, "t"))
	l1 := layerOf(t, wh("d/.wh.gone"), wh(".wh.top"))
	got := summarize(t, l0, l1)
	wantLines(t, got,
		"d . 0755 0:0 mtime=0",
		"d d 0755 0:0",
		`f d/keep 0644 0:0 data="k"`,
	)
	for _, l := range got {
		if strings.Contains(l, ".wh.") {
			t.Errorf("whiteout reached the output: %s", l)
		}
	}
}

func TestFlattenWhiteoutOfDirectoryRemovesSubtree(t *testing.T) {
	l0 := layerOf(t, dir("a/", 0o755), dir("a/b/", 0o755), file("a/b/c", 0o644, "x"), file("keep", 0o600, "y"))
	l1 := layerOf(t, wh(".wh.a"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		`f keep 0600 0:0 data="y"`,
	)
}

func TestFlattenWhiteoutSameLayerEntryStays(t *testing.T) {
	// A whiteout only applies to lower layers, whatever the tar order.
	l0 := layerOf(t, file("f", 0o644, "old"))
	l1 := layerOf(t, file("f", 0o644, "new"), wh(".wh.f"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		`f f 0644 0:0 data="new"`,
	)
}

func TestFlattenOpaqueDirectory(t *testing.T) {
	l0 := layerOf(t, dir("cfg/", 0o755), file("cfg/old1", 0o644, "1"), dir("cfg/sub/", 0o755), file("cfg/sub/old2", 0o644, "2"), file("other", 0o644, "o"))
	l1 := layerOf(t, dir("cfg/", 0o700), wh("cfg/.wh..wh..opq"), file("cfg/new", 0o644, "n"))
	got := summarize(t, l0, l1)
	wantLines(t, got,
		"d . 0755 0:0 mtime=0",
		"d cfg 0700 0:0",
		`f other 0644 0:0 data="o"`, // layer 0 before layer 1
		`f cfg/new 0644 0:0 data="n"`,
	)
}

func TestFlattenIgnoresAufsBookkeeping(t *testing.T) {
	l0 := layerOf(t, file("a", 0o644, "a"))
	l1 := layerOf(t, wh(".wh..wh.plnk"), wh(".wh..wh.aufs"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		`f a 0644 0:0 data="a"`,
	)
}

func TestFlattenReplacedByDifferentType(t *testing.T) {
	l0 := layerOf(t,
		file("swap", 0o644, "was a file"),
		dir("tree/", 0o755), file("tree/child", 0o644, "c"), dir("tree/sub/", 0o755), file("tree/sub/g", 0o644, "g"),
		sym("ln", "target"),
		dir("d2/", 0o755), file("d2/x", 0o644, "x"),
	)
	l1 := layerOf(t,
		dir("swap/", 0o750), file("swap/inner", 0o644, "i"), // file -> directory
		file("tree", 0o600, "now a file"), // directory with children -> file
		file("ln", 0o644, "now a file too"),
		sym("d2", "elsewhere"), // directory -> symlink
	)
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d swap 0750 0:0",
		`f swap/inner 0644 0:0 data="i"`,
		`f tree 0600 0:0 data="now a file"`,
		`f ln 0644 0:0 data="now a file too"`,
		"l d2 0777 0:0 -> elsewhere",
	)
}

func TestFlattenDirectoriesFirstWithHighestLayerMetadata(t *testing.T) {
	later := time.Unix(1_800_000_000, 0).UTC()
	l0 := layerOf(t, dir("./", 0o755), dir("etc/", 0o755), file("etc/a", 0o644, "a"), dir("var/", 0o755), dir("var/log/", 0o755))
	d1 := dir("etc/", 0o750)
	d1.uid, d1.gid, d1.mtime = 3, 4, later
	r1 := dir("./", 0o711)
	r1.uid = 9
	l1 := layerOf(t, file("zz", 0o644, "z"), d1, r1, file("etc/b", 0o644, "b"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0711 9:0",
		"d etc 0750 3:4 mtime=1800000000",
		"d var 0755 0:0",
		"d var/log 0755 0:0",
		`f etc/a 0644 0:0 data="a"`,
		`f zz 0644 0:0 data="z"`, // layer order: layer 0 before layer 1
		`f etc/b 0644 0:0 data="b"`,
	)
}

func TestFlattenImplicitParentsAreRootOwned(t *testing.T) {
	l0 := layerOf(t, file("a/b/c", 0o644, "c"))
	wantLines(t, summarize(t, l0),
		"d . 0755 0:0 mtime=0",
		"d a 0755 0:0 mtime=0",
		"d a/b 0755 0:0 mtime=0",
		`f a/b/c 0644 0:0 data="c"`,
	)
}

func TestFlattenHardLinksFollowTheirTarget(t *testing.T) {
	// Names sort so that the link comes before its target and in a
	// directory that sorts first.
	l0 := layerOf(t, dir("b/", 0o755), file("b/target", 0o755, "bin"), dir("a/", 0o755), hard("a/link", "b/target"), hard("a/link2", "a/link"))
	wantLines(t, summarize(t, l0),
		"d . 0755 0:0 mtime=0",
		"d a 0755 0:0",
		"d b 0755 0:0",
		`f a/link 0755 0:0 data="bin" aliases=a/link2,b/target`,
		"h a/link2 0000 0:0 -> a/link",
		"h b/target 0000 0:0 -> a/link",
	)
}

func TestFlattenHardLinkAcrossLayers(t *testing.T) {
	l0 := layerOf(t, file("t", 0o644, "data"))
	l1 := layerOf(t, hard("l", "t"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		`f l 0644 0:0 data="data" aliases=t`,
		"h t 0000 0:0 -> l",
	)
}

func TestFlattenHardLinkSurvivesReplacedTarget(t *testing.T) {
	// The link keeps the old content when a higher layer replaces the
	// name it pointed at, and the two names stop sharing an inode.
	l0 := layerOf(t, file("orig", 0o644, "old content"), hard("link", "orig"))
	l1 := layerOf(t, file("orig", 0o600, "new content"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		`f link 0644 0:0 data="old content"`,
		`f orig 0600 0:0 data="new content"`,
	)
}

func TestFlattenHardLinkToMissingTargetFails(t *testing.T) {
	_, err := Flatten([]Layer{layerOf(t, hard("l", "nothing"))})
	if err == nil || !strings.Contains(err.Error(), "hard link target nothing not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestFlattenOwnersAndSpecialModes(t *testing.T) {
	su := file("sudo", 0o4755, "s")
	su.uid, su.gid = 0, 0
	sg := file("wall", 0o2755, "w")
	sg.gid = 5
	st := dir("tmp/", 0o1777)
	both := file("both", 0o6711, "b")
	both.uid, both.gid = 1000, 2000
	big := file("big", 0o644, "b")
	big.uid, big.gid = 70000, 4000000
	wantLines(t, summarize(t, layerOf(t, su, sg, st, both, big)),
		"d . 0755 0:0 mtime=0",
		"d tmp 1777 0:0",
		`f sudo 4755 0:0 data="s"`,
		`f wall 2755 0:5 data="w"`,
		`f both 6711 1000:2000 data="b"`,
		`f big 0644 70000:4000000 data="b"`,
	)
}

func TestFlattenSymlinksDevicesAndFifos(t *testing.T) {
	null := fe{name: "dev/null", typ: tar.TypeChar, mode: 0o666, major: 1, minor: 3}
	loop := fe{name: "dev/loop0", typ: tar.TypeBlock, mode: 0o660, gid: 6, major: 7, minor: 0}
	fifo := fe{name: "run/fifo", typ: tar.TypeFifo, mode: 0o600}
	long := strings.Repeat("x/", 40) + "end"
	l := layerOf(t, dir("dev/", 0o755), null, loop, dir("run/", 0o755), fifo, sym("a", "../b"), sym("long", long), sym("dangling", "/nowhere"))
	wantLines(t, summarize(t, l),
		"d . 0755 0:0 mtime=0",
		"d dev 0755 0:0",
		"d run 0755 0:0",
		"c dev/null 0666 0:0 dev 1:3",
		"b dev/loop0 0660 0:6 dev 7:0",
		"p run/fifo 0600 0:0",
		"l a 0777 0:0 -> ../b",
		"l long 0777 0:0 -> "+long,
		"l dangling 0777 0:0 -> /nowhere",
	)
}

func TestFlattenXattrsIncludingCapabilities(t *testing.T) {
	cap := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	ping := file("ping", 0o755, "p")
	ping.xattrs = map[string]string{"security.capability": cap, "user.note": "hi"}
	d := dir("d/", 0o755)
	d.xattrs = map[string]string{"user.dir": "1"}
	got := summarize(t, layerOf(t, ping, d))
	wantLines(t, got,
		"d . 0755 0:0 mtime=0",
		"d d 0755 0:0 xattr user.dir=1",
		fmt.Sprintf("f ping 0755 0:0 xattr security.capability=%s xattr user.note=hi data=\"p\"", cap),
	)
}

func TestFlattenKeepsModificationTimes(t *testing.T) {
	odd := file("odd", 0o644, "o")
	odd.mtime = time.Unix(1_234_567_890, 987_654_321).UTC()
	old := file("old", 0o644, "o")
	old.mtime = time.Unix(86400, 0).UTC()
	l := layerOf(t, odd, old)
	flat, err := Flatten([]Layer{l})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Time{}
	for e, err := range flat.All() {
		if err != nil {
			t.Fatal(err)
		}
		got[e.Header.Name] = e.Header.ModTime
	}
	if !got["odd"].Equal(odd.mtime) {
		t.Errorf("odd mtime %v, want %v", got["odd"], odd.mtime)
	}
	if !got["old"].Equal(old.mtime) {
		t.Errorf("old mtime %v, want %v", got["old"], old.mtime)
	}
}

func TestFlattenNamesDifferingByCase(t *testing.T) {
	l0 := layerOf(t, dir("opt/", 0o755), file("opt/README", 0o644, "upper"), file("opt/Readme", 0o644, "mixed"))
	l1 := layerOf(t, file("opt/readme", 0o644, "lower"), wh("opt/.wh.Readme"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d opt 0755 0:0",
		`f opt/README 0644 0:0 data="upper"`,
		`f opt/readme 0644 0:0 data="lower"`,
	)
}

func TestFlattenRefusesUnsafeNames(t *testing.T) {
	cases := map[string]struct {
		name string
		want string
	}{
		"absolute":    {"/etc/passwd", "absolute path"},
		"parent":      {"../escape", "path leaves the rootfs"},
		"deep parent": {"a/../../escape", "path leaves the rootfs"},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			l := rawLayerOf(t, &tar.Header{Name: c.name, Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatPAX})
			_, err := Flatten([]Layer{l})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	t.Run("link target", func(t *testing.T) {
		l := rawLayerOf(t,
			&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatPAX},
			&tar.Header{Name: "l", Typeflag: tar.TypeLink, Linkname: "/a", Format: tar.FormatPAX})
		if _, err := Flatten([]Layer{l}); err == nil || !strings.Contains(err.Error(), "absolute path") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("dot dot inside is cleaned", func(t *testing.T) {
		l := rawLayerOf(t, &tar.Header{Name: "a/../b", Typeflag: tar.TypeSymlink, Linkname: "x", Mode: 0o777, Format: tar.FormatPAX})
		wantLines(t, summarize(t, l), "d . 0755 0:0 mtime=0", "l b 0777 0:0 -> x mtime=0")
	})
	t.Run("file below a file", func(t *testing.T) {
		l := layerOf(t, file("f", 0o644, "x"), file("f/g", 0o644, "y"))
		if _, err := Flatten([]Layer{l}); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestFlattenIsStableAcrossRuns(t *testing.T) {
	layers := fixtureLayers(t)
	first := summarize(t, layers...)
	for i := 0; i < 5; i++ {
		if got := summarize(t, layers...); !slices.Equal(got, first) {
			t.Fatalf("run %d differs from the first", i)
		}
	}
}

func TestFlattenStopsEarly(t *testing.T) {
	flat, err := Flatten(fixtureLayers(t))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, err := range flat.All() {
		if err != nil {
			t.Fatal(err)
		}
		if n++; n == 3 {
			break
		}
	}
	if n != 3 {
		t.Fatalf("n = %d", n)
	}
}

func TestFlattenLayerErrors(t *testing.T) {
	boom := fmt.Errorf("boom")
	if _, err := Flatten([]Layer{func() (io.ReadCloser, error) { return nil, boom }}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("open error: %v", err)
	}
}

// fixtureLayers is the image the ext4 tests build. Two layers; the
// second one covers every kind of change to the first.
func fixtureLayers(t testing.TB) []Layer {
	t.Helper()
	cap := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	shadow := file("etc/shadow", 0o640, "root:!:1\n")
	shadow.gid = 42
	wall := file("usr/bin/wall", 0o2755, "wall")
	wall.gid = 5
	ping := file("usr/bin/ping", 0o755, "ping")
	ping.xattrs = map[string]string{"security.capability": cap, "user.note": "hi"}
	l0 := layerOf(t,
		dir("./", 0o755),
		dir("etc/", 0o755),
		file("etc/passwd", 0o644, "root:x:0:0:root:/root:/bin/sh\n"),
		file("etc/group", 0o644, "root:x:0:\n"),
		file("etc/hosts", 0o644, "127.0.0.1 localhost\n"),
		shadow,
		dir("bin/", 0o755),
		file("bin/busybox", 0o755, "BUSYBOX-BINARY"),
		hard("bin/sh", "bin/busybox"),
		hard("bin/ls", "bin/busybox"),
		dir("usr/", 0o755), dir("usr/bin/", 0o755),
		file("usr/bin/sudo", 0o4755, "sudo"),
		wall, ping,
		dir("tmp/", 0o1777),
		dir("lib/", 0o755),
		file("lib/libfoo.so.1", 0o644, "ELF"),
		sym("lib/libfoo.so", "libfoo.so.1"),
		sym("lib/long", strings.Repeat("d/", 40)+"end"),
		dir("dev/", 0o755),
		fe{name: "dev/null", typ: tar.TypeChar, mode: 0o666, major: 1, minor: 3},
		fe{name: "dev/loop0", typ: tar.TypeBlock, mode: 0o660, gid: 6, major: 7, minor: 0},
		fe{name: "dev/fifo", typ: tar.TypeFifo, mode: 0o600},
		dir("opt/", 0o755), file("opt/README", 0o644, "upper"), file("opt/Readme", 0o644, "mixed"),
		dir("gone/", 0o755), file("gone/a", 0o644, "a"), file("gone/b", 0o644, "b"),
		dir("wh/", 0o755), file("wh/keep", 0o644, "keep"), file("wh/rm", 0o644, "rm"),
		dir("cfg/", 0o755), file("cfg/old1", 0o644, "1"), file("cfg/old2", 0o644, "2"),
		file("swap", 0o644, "swap was a file"),
		dir("dirtofile/", 0o755), file("dirtofile/child", 0o644, "c"),
		dir("data/", 0o755), file("data/orig", 0o644, "orig v1"), hard("data/link", "data/orig"),
		file("big", 0o644, strings.Repeat("0123456789abcdef", 1024)),
	)
	etc := dir("etc/", 0o750)
	etc.uid, etc.gid = 3, 4
	l1 := layerOf(t,
		etc,
		file("etc/passwd", 0o644, "root:x:0:0:root:/root:/bin/ash\nnew:x:1:1::/:/bin/false\n"),
		wh(".wh.gone"),
		wh("wh/.wh.rm"),
		dir("cfg/", 0o755), wh("cfg/.wh..wh..opq"), file("cfg/new1", 0o644, "n"),
		dir("swap/", 0o755), file("swap/inner", 0o644, "inner"),
		file("dirtofile", 0o600, "now a file"),
		file("data/orig", 0o600, "orig v2"),
		file("implicit/deep/f", 0o644, "deep"),
		wh(".wh..wh.plnk"),
	)
	return []Layer{l0, l1}
}

// A base image with lib -> usr/lib and a later layer that adds lib/foo.so
// put the file in usr/lib, as unpacking the layers onto a disk would.
func TestFlattenPlacesThroughASymlinkedParent(t *testing.T) {
	l0 := layerOf(t, dir("usr/", 0o755), dir("usr/lib/", 0o755), file("usr/lib/libc.so", 0o644, "c"),
		sym("lib", "usr/lib"), sym("lib64", "/usr/lib"))
	l1 := layerOf(t, file("lib/foo.so", 0o644, "foo"), file("lib64/bar.so", 0o644, "bar"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d usr 0755 0:0",
		"d usr/lib 0755 0:0",
		`f usr/lib/libc.so 0644 0:0 data="c"`,
		"l lib 0777 0:0 -> usr/lib",
		"l lib64 0777 0:0 -> /usr/lib",
		`f usr/lib/foo.so 0644 0:0 data="foo"`,
		`f usr/lib/bar.so 0644 0:0 data="bar"`,
	)
}

// A whiteout under a symlinked parent deletes the file the layer below made
// visible at that name.
func TestFlattenWhiteoutThroughASymlinkedParent(t *testing.T) {
	l0 := layerOf(t, dir("usr/", 0o755), dir("usr/lib/", 0o755),
		file("usr/lib/gone.so", 0o644, "g"), file("usr/lib/keep.so", 0o644, "k"), sym("lib", "usr/lib"))
	l1 := layerOf(t, wh("lib/.wh.gone.so"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d usr 0755 0:0",
		"d usr/lib 0755 0:0",
		`f usr/lib/keep.so 0644 0:0 data="k"`,
		"l lib 0777 0:0 -> usr/lib",
	)
}

// A hard link whose target is named through a symlinked parent finds it.
func TestFlattenHardLinkTargetThroughASymlinkedParent(t *testing.T) {
	l0 := layerOf(t, dir("usr/", 0o755), dir("usr/bin/", 0o755), file("usr/bin/tool", 0o755, "t"), sym("bin", "usr/bin"))
	l1 := layerOf(t, hard("alias", "bin/tool"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d usr 0755 0:0",
		"d usr/bin 0755 0:0",
		`f alias 0755 0:0 data="t" aliases=usr/bin/tool`,
		"l bin 0777 0:0 -> usr/bin",
		"h usr/bin/tool 0000 0:0 -> alias",
	)
}

// A symlink whose target climbs past the root, relative or absolute, stays
// inside the image: ".." at the root is the root, as it is for the guest.
func TestFlattenSymlinkedParentNeverLeavesTheRoot(t *testing.T) {
	l0 := layerOf(t, dir("etc/", 0o755), dir("d/", 0o755),
		sym("d/up", "../../../../etc"), sym("abs", "/../../etc"))
	l1 := layerOf(t, file("d/up/a", 0o644, "a"), file("abs/b", 0o644, "b"))
	wantLines(t, summarize(t, l0, l1),
		"d . 0755 0:0 mtime=0",
		"d d 0755 0:0",
		"d etc 0755 0:0",
		"l d/up 0777 0:0 -> ../../../../etc",
		"l abs 0777 0:0 -> /../../etc",
		`f etc/a 0644 0:0 data="a"`,
		`f etc/b 0644 0:0 data="b"`,
	)
}

// A loop of symlinks in a parent ends in an error, not a hang.
func TestFlattenSymlinkLoopInAParentFails(t *testing.T) {
	l0 := layerOf(t, sym("a", "b"), sym("b", "a"))
	l1 := layerOf(t, file("a/x", 0o644, "x"))
	_, err := Flatten([]Layer{l0, l1})
	if err == nil || !strings.Contains(err.Error(), "levels of symbolic links") {
		t.Fatalf("err = %v, want a symlink loop error", err)
	}
}
