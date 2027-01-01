package ext4img

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
)

func buildLowerFile(t testing.TB, dest string, layers []Layer, opt LowerOptions) LowerInfo {
	t.Helper()
	f, err := os.Create(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, err := BuildLower(f, layers, opt)
	if err != nil {
		t.Fatalf("BuildLower: %v", err)
	}
	return info
}

func sha256File(t testing.TB, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestBuildLowerSuperblock(t *testing.T) {
	img := filepath.Join(t.TempDir(), "lower.ext4")
	info := buildLowerFile(t, img, fixtureLayers(t), LowerOptions{})
	sb, err := tar2ext4.ReadExt4SuperBlock(img)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Magic != 0xEF53 {
		t.Errorf("magic %#x", sb.Magic)
	}
	if sb.LogBlockSize != 2 {
		t.Errorf("block size 1024<<%d, want 4096", sb.LogBlockSize)
	}
	fi, err := os.Stat(img)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != info.ImageSize {
		t.Errorf("ImageSize %d, file is %d", info.ImageSize, fi.Size())
	}
	if want := int64(sb.BlocksCountLow) * 4096; fi.Size() != want {
		t.Errorf("file is %d bytes, superblock says %d", fi.Size(), want)
	}
	flat, err := Flatten(fixtureLayers(t))
	if err != nil {
		t.Fatal(err)
	}
	if info.Entries != flat.Len() {
		t.Errorf("Entries %d, Flatten says %d", info.Entries, flat.Len())
	}
	if sb.InodesCount-sb.FreeInodesCount < uint32(info.Entries) {
		t.Errorf("%d inodes used for %d entries", sb.InodesCount-sb.FreeInodesCount, info.Entries)
	}
	// 4 MiB of metadata and a few KiB of data: the image is small and
	// not sized for the 1 TiB it reserved descriptors for.
	if fi.Size() > 16<<20 {
		t.Errorf("image is %d bytes", fi.Size())
	}
	t.Logf("lower: %d entries, %d bytes, %d blocks, %d inodes per group", info.Entries, info.ImageSize, sb.BlocksCountLow, sb.InodesPerGroup)
}

func TestBuildLowerInodeBitmapPadding(t *testing.T) {
	img := filepath.Join(t.TempDir(), "lower.ext4")
	buildLowerFile(t, img, fixtureLayers(t), LowerOptions{})
	sb, err := tar2ext4.ReadExt4SuperBlock(img)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	groups := sb.InodesCount / sb.InodesPerGroup
	for g := uint32(0); g < groups; g++ {
		gd := b[4096+g*32:]
		bm := uint32(gd[4]) | uint32(gd[5])<<8 | uint32(gd[6])<<16 | uint32(gd[7])<<24
		blk := b[bm*4096 : (bm+1)*4096]
		for i := sb.InodesPerGroup / 8; i < 4096; i++ {
			if blk[i] != 0xff {
				t.Fatalf("group %d: inode bitmap byte %d is %#x", g, i, blk[i])
			}
		}
	}
}

func TestBuildLowerCapture(t *testing.T) {
	img := filepath.Join(t.TempDir(), "lower.ext4")
	info := buildLowerFile(t, img, fixtureLayers(t), LowerOptions{
		Capture: []string{"/etc/passwd", "etc/group", "etc/hosts", "etc/missing", "bin/sh", "lib/libfoo.so", "etc"},
	})
	want := map[string]string{
		"etc/passwd": "root:x:0:0:root:/root:/bin/ash\nnew:x:1:1::/:/bin/false\n", // the top layer's copy
		"etc/group":  "root:x:0:\n",
		"etc/hosts":  "127.0.0.1 localhost\n",
		"bin/sh":     "BUSYBOX-BINARY", // a hard link name
	}
	for k, v := range want {
		if got := string(info.Captured[k]); got != v {
			t.Errorf("Captured[%q] = %q, want %q", k, got, v)
		}
	}
	for _, k := range []string{"etc/missing", "lib/libfoo.so", "etc"} {
		if _, ok := info.Captured[k]; ok {
			t.Errorf("Captured has %q, which is not a regular file in the image", k)
		}
	}
	// What the image has but could not be captured is named; what it does not
	// have is in neither.
	if got := strings.Join(info.NotCaptured, " "); got != "etc lib/libfoo.so" {
		t.Errorf("NotCaptured = %q, want etc and lib/libfoo.so", got)
	}
	if len(info.Captured) != len(want) {
		t.Errorf("Captured has %d keys, want %d", len(info.Captured), len(want))
	}
}

func TestBuildLowerCaptureLimit(t *testing.T) {
	l := layerOf(t, file("etc/passwd", 0o644, strings.Repeat("x", 100)))
	_, err := BuildLower(&memFile{}, []Layer{l}, LowerOptions{Capture: []string{"etc/passwd"}, CaptureMax: 99})
	if err == nil || !strings.Contains(err.Error(), "capture limit") {
		t.Fatalf("err = %v", err)
	}
	if _, err := BuildLower(&memFile{}, []Layer{l}, LowerOptions{Capture: []string{"../x"}}); err == nil {
		t.Fatal("a capture path that leaves the root was accepted")
	}
}

// An /etc/group of a few megabytes is captured with the default limit.
func TestBuildLowerCapturesAMultiMegabyteFileByDefault(t *testing.T) {
	big := strings.Repeat("group:x:1000:user\n", (2<<20)/18+1)
	l := layerOf(t, file("etc/group", 0o644, big))
	info, err := BuildLower(&memFile{}, []Layer{l}, LowerOptions{Capture: []string{"/etc/group"}})
	if err != nil {
		t.Fatalf("a %d-byte /etc/group: %v", len(big), err)
	}
	if got := info.Captured["etc/group"]; string(got) != big {
		t.Fatalf("captured %d bytes, want %d", len(got), len(big))
	}
}

func TestBuildLowerReportsLayerErrors(t *testing.T) {
	good := layerOf(t, file("f", 0o644, "0123456789"))
	rc, _ := good()
	b, _ := io.ReadAll(rc)
	// Cut inside the data of the only entry, after the header.
	cut := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b[:520])), nil }
	_, err := BuildLower(&memFile{}, []Layer{cut}, LowerOptions{})
	if err == nil {
		t.Fatal("a truncated layer built an image")
	}
	boom := errors.New("layer vanished")
	n := 0
	flaky := func() (io.ReadCloser, error) {
		if n++; n > 1 {
			return nil, boom
		}
		return good()
	}
	_, err = BuildLower(&memFile{}, []Layer{flaky}, LowerOptions{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the open error", err)
	}
}

func TestBuildLowerDeterministic(t *testing.T) {
	dir := t.TempDir()
	var sums []string
	for i := 0; i < 3; i++ {
		img := filepath.Join(dir, fmt.Sprintf("lower%d.ext4", i))
		buildLowerFile(t, img, fixtureLayers(t), LowerOptions{Capture: []string{"etc/passwd"}})
		sums = append(sums, sha256File(t, img))
	}
	if sums[0] != sums[1] || sums[1] != sums[2] {
		t.Fatalf("lower images differ between builds: %v", sums)
	}
	fmt.Printf("SHA256 fixture-lower %s\n", sums[0])
}

func TestBuildLowerEmptyLayers(t *testing.T) {
	img := filepath.Join(t.TempDir(), "empty.ext4")
	info := buildLowerFile(t, img, nil, LowerOptions{})
	if info.Entries != 1 {
		t.Errorf("Entries = %d, want only the root", info.Entries)
	}
	if _, err := tar2ext4.ReadExt4SuperBlock(img); err != nil {
		t.Fatal(err)
	}
}

func TestBuildLowerFileSizes(t *testing.T) {
	body := strings.Repeat("0123456789abcdef", 1<<14) // 256 KiB, many blocks
	l := layerOf(t, file("data/big", 0o644, body), file("data/empty", 0o644, ""))
	img := filepath.Join(t.TempDir(), "sz.ext4")
	buildLowerFile(t, img, []Layer{l}, LowerOptions{})
	raw, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(body)) {
		t.Error("the file content is not in the image contiguously")
	}
}

// memFile is an in-memory io.ReadWriteSeeker.
type memFile struct {
	b   []byte
	pos int64
}

func (m *memFile) Write(p []byte) (int, error) {
	if end := m.pos + int64(len(p)); end > int64(len(m.b)) {
		m.b = append(m.b, make([]byte, end-int64(len(m.b)))...)
	}
	copy(m.b[m.pos:], p)
	m.pos += int64(len(p))
	return len(p), nil
}

func (m *memFile) Read(p []byte) (int, error) {
	if m.pos >= int64(len(m.b)) {
		return 0, io.EOF
	}
	n := copy(p, m.b[m.pos:])
	m.pos += int64(n)
	return n, nil
}

func (m *memFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		m.pos = off
	case io.SeekCurrent:
		m.pos += off
	case io.SeekEnd:
		m.pos = int64(len(m.b)) + off
	}
	return m.pos, nil
}
