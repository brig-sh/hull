package ext4img

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
)

// fixedUpper are the options the cross-OS comparison uses.
var fixedUpper = UpperOptions{
	UUID:     [16]byte{0xde, 0xad, 0xbe, 0xef, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
	HashSeed: [16]byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
	Time:     time.Unix(1_780_000_000, 0),
}

const mib = int64(1) << 20

// bigDir is where the 16 GiB upper is made. HULL_EXT4IMG_DIR lets the
// Windows run put it on the NTFS volume the check is about.
func bigDir(t *testing.T) string {
	if d := os.Getenv("HULL_EXT4IMG_DIR"); d != "" {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	return t.TempDir()
}

func TestFormatUpperSuperblock(t *testing.T) {
	img := filepath.Join(t.TempDir(), "upper.ext4")
	if err := FormatUpper(img, 256*mib, fixedUpper); err != nil {
		t.Fatal(err)
	}
	sb, err := tar2ext4.ReadExt4SuperBlock(img)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Magic != 0xEF53 || sb.LogBlockSize != 2 {
		t.Errorf("magic %#x, log block size %d", sb.Magic, sb.LogBlockSize)
	}
	if got := int64(sb.BlocksCountLow) * 4096; got != 256*mib {
		t.Errorf("block count says %d bytes, want %d", got, 256*mib)
	}
	if sb.InodesPerGroup != 8192 || sb.InodesCount != 16384 {
		t.Errorf("inodes: %d per group, %d total", sb.InodesPerGroup, sb.InodesCount)
	}
	if sb.RootBlocksCountLow != 0 {
		t.Errorf("%d blocks reserved, want none", sb.RootBlocksCountLow)
	}
	// Journal (4096 blocks), metadata and the root: the rest is free.
	if free := sb.FreeBlocksCountLow; free < sb.BlocksCountLow*9/10 || free >= sb.BlocksCountLow {
		t.Errorf("%d of %d blocks free", free, sb.BlocksCountLow)
	}
	if sb.FreeInodesCount != sb.InodesCount-11 {
		t.Errorf("%d inodes free of %d", sb.FreeInodesCount, sb.InodesCount)
	}
	fi, err := os.Stat(img)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 256*mib {
		t.Errorf("file is %d bytes", fi.Size())
	}
	raw, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	feat := [3]uint32{le.Uint32(raw[1024+92:]), le.Uint32(raw[1024+96:]), le.Uint32(raw[1024+100:])}
	// compat: has_journal ext_attr dir_index; incompat: filetype extent;
	// ro_compat: sparse_super large_file huge_file uninit_bg dir_nlink extra_isize.
	if want := [3]uint32{0x4 | 0x8 | 0x20, 0x2 | 0x40, 0x1 | 0x2 | 0x8 | 0x10 | 0x20 | 0x40}; feat != want {
		t.Errorf("features %#x, want %#x", feat, want)
	}
	if got := string(raw[1024+104 : 1024+104+4]); got != "\xde\xad\xbe\xef" {
		t.Errorf("uuid starts %x", got)
	}
}

func TestFormatUpperDeterministic(t *testing.T) {
	dir := t.TempDir()
	var sums []string
	for i := 0; i < 2; i++ {
		img := filepath.Join(dir, fmt.Sprintf("u%d.ext4", i))
		if err := FormatUpper(img, 256*mib, fixedUpper); err != nil {
			t.Fatal(err)
		}
		sums = append(sums, sha256File(t, img))
	}
	if sums[0] != sums[1] {
		t.Fatalf("two formats with the same options differ: %v", sums)
	}
	fmt.Printf("SHA256 fixed-upper-256MiB %s\n", sums[0])
}

func TestFormatUpperDefaultsAreRandomAndCurrent(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	before := time.Now().Add(-2 * time.Second)
	if err := FormatUpper(a, 64*mib, UpperOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := FormatUpper(b, 64*mib, UpperOptions{}); err != nil {
		t.Fatal(err)
	}
	ra, _ := os.ReadFile(a)
	rb, _ := os.ReadFile(b)
	if string(ra[1024+104:1024+120]) == string(rb[1024+104:1024+120]) {
		t.Error("two default formats got the same UUID")
	}
	if string(ra[1024+236:1024+252]) == string(rb[1024+236:1024+252]) {
		t.Error("two default formats got the same hash seed")
	}
	wtime := time.Unix(int64(binary.LittleEndian.Uint32(ra[1024+48:])), 0)
	if wtime.Before(before) || wtime.After(time.Now().Add(2*time.Second)) {
		t.Errorf("superblock time %v is not now", wtime)
	}
}

func TestFormatUpperRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := FormatUpper(filepath.Join(dir, "tiny"), mib, fixedUpper); err == nil || !strings.Contains(err.Error(), "below the minimum") {
		t.Errorf("tiny: %v", err)
	}
	if err := FormatUpper(filepath.Join(dir, "huge"), 1<<50, fixedUpper); err == nil || !strings.Contains(err.Error(), "above the maximum") {
		t.Errorf("huge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tiny")); err == nil {
		t.Error("a refused format left a file")
	}
	p := filepath.Join(dir, "exists")
	if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FormatUpper(p, 64*mib, fixedUpper); err == nil {
		t.Error("an existing file was overwritten")
	}
	if b, _ := os.ReadFile(p); string(b) != "keep" {
		t.Errorf("existing file now %q", b)
	}
}

// The geometry at the largest size FormatUpper accepts covers every block:
// the group count is rounded up without wrapping, and the groups add up to
// the block count.
func TestUpperGeometryAtTheMaximumSize(t *testing.T) {
	for _, size := range []int64{maxUpperSize, maxUpperSize - 64*mib, 1 << 40} {
		u, err := newUpperGeom(size, false)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if u.groups < 2 || uint64(u.groups)*blocksPerGrp < uint64(u.blocks) {
			t.Fatalf("size %d: %d groups for %d blocks", size, u.groups, u.blocks)
		}
		var sum uint64
		for g := uint32(0); g < u.groups; g++ {
			n := u.groupBlocks(g)
			if n == 0 || n > blocksPerGrp {
				t.Fatalf("size %d: group %d has %d blocks", size, g, n)
			}
			sum += uint64(n)
		}
		if sum != uint64(u.blocks) {
			t.Fatalf("size %d: the groups hold %d blocks, the filesystem %d", size, sum, u.blocks)
		}
		if inodes := uint64(u.groups) * uint64(u.ipg); inodes > 1<<32-1 {
			t.Fatalf("size %d: %d inodes do not fit the superblock", size, inodes)
		}
	}
	if u, _ := newUpperGeom(maxUpperSize, false); u.groups != 1<<17 {
		t.Fatalf("at the maximum size: %d groups, want %d", u.groups, 1<<17)
	}
}

func TestExt4UpperChecksClean(t *testing.T) {
	tool(t, "e2fsck")
	dir := t.TempDir()
	cases := []struct {
		name string
		size int64
		opt  UpperOptions
	}{
		{"256MiB fixed", 256 * mib, fixedUpper},
		{"16MiB smallest", 16 * mib, fixedUpper},
		{"100MiB one group", 100 * mib, fixedUpper},
		{"128MiB exactly one group", 128 * mib, fixedUpper},
		{"129MiB tiny last group is dropped", 129 * mib, fixedUpper},
		{"300MiB partial last group", 300 * mib, fixedUpper},
		{"1GiB", 1 << 30, fixedUpper},
		{"1GiB and 4KiB blocks of odd size", 1<<30 + 5*mib + 4096, fixedUpper},
		{"no journal", 256 * mib, UpperOptions{UUID: fixedUpper.UUID, HashSeed: fixedUpper.HashSeed, Time: fixedUpper.Time, NoJournal: true}},
		{"random ids", 200 * mib, UpperOptions{}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img := filepath.Join(dir, fmt.Sprintf("u%d.ext4", i))
			if err := FormatUpper(img, c.size, c.opt); err != nil {
				t.Fatal(err)
			}
			fsck(t, img)
		})
	}
}

func TestExt4UpperRootAndLostFound(t *testing.T) {
	tool(t, "e2fsck")
	img := filepath.Join(t.TempDir(), "u.ext4")
	if err := FormatUpper(img, 256*mib, fixedUpper); err != nil {
		t.Fatal(err)
	}
	e := openExt(t, img)
	wantStat(t, e, "/", istat{exists: true, typ: "directory", mode: 0o755, links: 3, size: 4096, mtime: fixedUpper.Time.Unix()})
	wantStat(t, e, "/lost+found", istat{exists: true, typ: "directory", mode: 0o700, links: 2, size: 16384, mtime: fixedUpper.Time.Unix()})
	if got := e.names("/"); len(got) != 1 || got[0] != "lost+found" {
		t.Errorf("root holds %v", got)
	}
	out := e.cmd("stat <8>")
	if !strings.Contains(out, "regular") || !strings.Contains(out, "Size: 16777216") {
		t.Errorf("journal inode:\n%s", out)
	}
}

// TestExt4Upper16GiBStaysSparse formats the largest size hull uses and
// checks that it occupies almost nothing. HULL_EXT4IMG_DIR chooses the
// directory, so the Windows run puts it on NTFS, and HULL_EXT4IMG_KEEP
// leaves the file for the caller to inspect and delete.
func TestExt4Upper16GiBStaysSparse(t *testing.T) {
	dir := bigDir(t)
	img := filepath.Join(dir, fmt.Sprintf("hullwin-upper-%d.ext4", os.Getpid()))
	if os.Getenv("HULL_EXT4IMG_KEEP") == "" {
		defer func() { _ = os.Remove(img) }()
	}
	const size = int64(16) << 30
	start := time.Now()
	if err := FormatUpper(img, size, UpperOptions{}); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	fi, err := os.Stat(img)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != size {
		t.Fatalf("file is %d bytes, want %d", fi.Size(), size)
	}
	alloc, err := allocatedBytes(img)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("16GiB upper: %s length %d, allocated %d bytes (%.1f MiB), formatted in %v\n", img, fi.Size(), alloc, float64(alloc)/float64(mib), took.Round(time.Millisecond))
	if alloc >= 64*mib {
		t.Errorf("allocated %d bytes (%d MiB), want under 64 MiB", alloc, alloc/mib)
	}
	sb, err := tar2ext4.ReadExt4SuperBlock(img)
	if err != nil {
		t.Fatal(err)
	}
	if int64(sb.BlocksCountLow)*4096 != size || int64(sb.FreeBlocksCountLow)*4096 < size-size/20 {
		t.Errorf("blocks %d free %d", sb.BlocksCountLow, sb.FreeBlocksCountLow)
	}
	if findTool("e2fsck") != "" {
		fsck(t, img)
	} else {
		t.Log("e2fsck not found: the 16 GiB filesystem was not checked here")
	}
}
