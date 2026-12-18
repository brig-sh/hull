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

package ociclient

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	gtarball "github.com/google/go-containerregistry/pkg/v1/tarball"
)

const (
	fixturePasswd = "root:x:0:0:root:/root:/bin/sh\napp:x:1234:2345:app:/home/app:/bin/sh\n"
	fixtureGroup  = "root:x:0:\nstaff:x:2345:\n"
	fixtureHosts  = "127.0.0.1 localhost\n"
)

type tarFile struct {
	name string
	body string
	mode int64
	dir  bool
}

func tarLayer(t testing.TB, files []tarFile) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: f.mode, Uid: 0, Gid: 0}
		if f.dir {
			h.Typeflag = tar.TypeDir
			h.Name = strings.TrimSuffix(f.name, "/") + "/"
		} else {
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(f.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if !f.dir {
			if _, err := tw.Write([]byte(f.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	l, err := gtarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// fixtureImage is a two-layer linux/amd64 image. The second layer whites out
// removed/gone, and the image runs as the user "app", which only the image's
// own passwd and group can resolve to ids.
func fixtureImage(t testing.TB) v1.Image {
	t.Helper()
	base := tarLayer(t, []tarFile{
		{name: "etc", dir: true, mode: 0o755},
		{name: "etc/passwd", body: fixturePasswd, mode: 0o644},
		{name: "etc/group", body: fixtureGroup, mode: 0o644},
		{name: "etc/hosts", body: fixtureHosts, mode: 0o644},
		{name: "bin", dir: true, mode: 0o755},
		{name: "bin/hello", body: "hello\n", mode: 0o755},
		{name: "removed", dir: true, mode: 0o755},
		{name: "removed/gone", body: "gone\n", mode: 0o644},
		{name: "removed/stays", body: "stays\n", mode: 0o644},
	})
	top := tarLayer(t, []tarFile{
		{name: "removed/.wh.gone", mode: 0o644},
		{name: "usr", dir: true, mode: 0o755},
		{name: "usr/new", body: "new\n", mode: 0o644},
	})
	img, err := mutate.AppendLayers(empty.Image, base, top)
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.ConfigFile(img, &v1.ConfigFile{
		OS:           "linux",
		Architecture: "amd64",
		Config:       v1.Config{User: "app", Cmd: []string{"/bin/hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return img
}

var e2fsprogsDirs = []string{"/opt/homebrew/opt/e2fsprogs/sbin", "/usr/local/opt/e2fsprogs/sbin", "/usr/sbin", "/sbin"}

// findE2Tool returns an e2fsprogs binary, or "" when there is none.
func findE2Tool(name string) string {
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

func fileSHA256(t testing.TB, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fsckImage runs e2fsck -fn where e2fsprogs is found, and says so when it
// is not.
func fsckImage(t testing.TB, img string) {
	t.Helper()
	bin := findE2Tool("e2fsck")
	if bin == "" {
		t.Logf("e2fsck not found in PATH or %v: the ext4 check was not run", e2fsprogsDirs)
		return
	}
	out, err := exec.Command(bin, "-fn", img).CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	t.Logf("e2fsck -fn %s: exit %d\n%s", filepath.Base(img), code, strings.TrimSpace(string(out)))
	if code != 0 {
		t.Fatalf("e2fsck -fn exited %d", code)
	}
}

func TestBuildLowerImageFromLayers(t *testing.T) {
	img := fixtureImage(t)
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	res, err := buildLowerImage(context.Background(), layers, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ext4 := filepath.Join(dir, lowerImageName)
	fi, err := os.Stat(ext4)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != res.Size || res.Size <= 0 || res.Entries <= 0 {
		t.Fatalf("result %+v does not match the %d byte image", res, fi.Size())
	}
	t.Logf("rootfs.ext4: %d bytes, %d entries, sha256 %s", res.Size, res.Entries, fileSHA256(t, ext4))

	// What the pull keeps beside the image, and nothing else.
	var names []string
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := "guestfiles/etc/group guestfiles/etc/hosts guestfiles/etc/passwd rootfs.ext4"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("files in the staging directory = %q, want %q", got, want)
	}
	for name, body := range map[string]string{
		"passwd": fixturePasswd, "group": fixtureGroup, "hosts": fixtureHosts,
	} {
		got, err := os.ReadFile(filepath.Join(dir, guestFilesDir, "etc", name))
		if err != nil || string(got) != body {
			t.Errorf("guestfiles/etc/%s = %q, %v; want %q", name, got, err, body)
		}
	}

	fsckImage(t, ext4)
	if dbg := findE2Tool("debugfs"); dbg != "" {
		ls := func(path string) string {
			out, _ := exec.Command(dbg, "-R", "stat "+path, ext4).CombinedOutput()
			return string(out)
		}
		if out := ls("/removed/gone"); !strings.Contains(out, "not found") {
			t.Errorf("the whiteout left /removed/gone in the image:\n%s", out)
		}
		if out := ls("/removed/stays"); !strings.Contains(out, "Inode:") {
			t.Errorf("/removed/stays is missing from the image:\n%s", out)
		}
		if out := ls("/usr/new"); !strings.Contains(out, "Inode:") {
			t.Errorf("/usr/new from the second layer is missing:\n%s", out)
		}
	} else {
		t.Log("debugfs not found: the whiteout was not checked in the image")
	}
}

// The same layers give the same image, which is what lets a hash taken on
// one OS be compared with one taken on another.
func TestBuildLowerImageIsDeterministic(t *testing.T) {
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	var sums [2]string
	for i := range sums {
		dir := t.TempDir()
		if _, err := buildLowerImage(context.Background(), layers, dir, nil); err != nil {
			t.Fatal(err)
		}
		sums[i] = fileSHA256(t, filepath.Join(dir, lowerImageName))
	}
	if sums[0] != sums[1] {
		t.Fatalf("two builds differ: %s and %s", sums[0], sums[1])
	}
}

func TestBuildLowerImageStopsWhenCancelled(t *testing.T) {
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	if _, err := buildLowerImage(ctx, layers, dir, nil); err == nil {
		t.Fatal("a cancelled build succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, lowerImageName)); err == nil {
		t.Error("a cancelled build left a root filesystem image")
	}
}

// A layer that expands past the cap fails the build, as it fails an unpack.
func TestBuildLowerImageCapsALayer(t *testing.T) {
	old := layerByteCap
	layerByteCap = 1024
	defer func() { layerByteCap = old }()
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	_, err = buildLowerImage(context.Background(), layers, t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), errLayerBomb.Error()) {
		t.Fatalf("build over the cap = %v, want %q", err, errLayerBomb)
	}
}

// probeLayer overrides parts of a layer: the size the manifest declares,
// the digest, a stream of its own, and a hook that runs when the stream
// reaches its end. It records whether the stream was opened.
type probeLayer struct {
	v1.Layer
	size    int64
	digest  *v1.Hash
	stream  func() io.Reader
	atEOF   func()
	fetched bool
}

func (l *probeLayer) Size() (int64, error) {
	if l.size != 0 {
		return l.size, nil
	}
	return l.Layer.Size()
}

func (l *probeLayer) Digest() (v1.Hash, error) {
	if l.digest != nil {
		return *l.digest, nil
	}
	return l.Layer.Digest()
}

func (l *probeLayer) Compressed() (io.ReadCloser, error) {
	l.fetched = true
	var r io.Reader
	if l.stream != nil {
		r = l.stream()
	} else {
		rc, err := l.Layer.Compressed()
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	return io.NopCloser(&eofHook{r: r, f: l.atEOF}), nil
}

type eofHook struct {
	r io.Reader
	f func()
}

func (e *eofHook) Read(b []byte) (int, error) {
	n, err := e.r.Read(b)
	if errors.Is(err, io.EOF) && e.f != nil {
		e.f()
		e.f = nil
	}
	return n, err
}

// A layer whose manifest declares more than the cap is refused before a
// byte of it is fetched.
func TestFetchLayerRefusesADeclaredSizeOverTheCap(t *testing.T) {
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	l := &probeLayer{Layer: layers[0], size: compressedLayerCap() + 1}
	err = fetchLayer(context.Background(), l, filepath.Join(t.TempDir(), "blob"), 0, nil)
	if !errors.Is(err, errLayerBomb) || !strings.Contains(err.Error(), "declares") {
		t.Fatalf("fetchLayer = %v, want a refusal of the declared size", err)
	}
	if l.fetched {
		t.Fatal("the layer was fetched although its declared size is over the cap")
	}
}

// A stream longer than the cap is cut at the cap even when the declared size
// is small, because the source need not hold the stream to it.
func TestFetchLayerCutsAStreamOverTheCap(t *testing.T) {
	old := layerByteCap
	layerByteCap = 1024
	defer func() { layerByteCap = old }()
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	over := compressedLayerCap() + 4096
	l := &probeLayer{Layer: layers[0], stream: func() io.Reader {
		return io.LimitReader(zeroReader{}, over)
	}}
	err = fetchLayer(context.Background(), l, filepath.Join(t.TempDir(), "blob"), 0, nil)
	if !errors.Is(err, errLayerBomb) {
		t.Fatalf("fetchLayer of a %d-byte stream = %v, want %v", over, err, errLayerBomb)
	}
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) {
	clear(b)
	return len(b), nil
}

// A digest is checked with its own algorithm. One the hasher does not know
// is refused before the layer is fetched, with an error that names it.
func TestFetchLayerHashesWithTheDigestAlgorithm(t *testing.T) {
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	if err := fetchLayer(context.Background(), layers[0], filepath.Join(t.TempDir(), "blob"), 0, nil); err != nil {
		t.Fatalf("a sha256 layer: %v", err)
	}
	odd := v1.Hash{Algorithm: "sha512", Hex: strings.Repeat("ab", 64)}
	l := &probeLayer{Layer: layers[0], digest: &odd}
	err = fetchLayer(context.Background(), l, filepath.Join(t.TempDir(), "blob"), 0, nil)
	if err == nil || !strings.Contains(err.Error(), "sha512") {
		t.Fatalf("a sha512 digest = %v, want an error that names the algorithm", err)
	}
	if l.fetched {
		t.Fatal("the layer was fetched although its digest cannot be checked")
	}
	bad := v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("0", 64)}
	l = &probeLayer{Layer: layers[0], digest: &bad}
	err = fetchLayer(context.Background(), l, filepath.Join(t.TempDir(), "blob"), 0, nil)
	if err == nil || !strings.Contains(err.Error(), "the manifest names") {
		t.Fatalf("a wrong sha256 digest = %v", err)
	}
}

// An interrupt that lands after the download stops the ext4 build itself:
// the error comes from the build, not from the check after it.
func TestBuildLowerImageStopsTheBuildWhenCancelled(t *testing.T) {
	layers, err := fixtureImage(t).Layers()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := len(layers) - 1
	probed := append([]v1.Layer(nil), layers...)
	probed[last] = &probeLayer{Layer: layers[last], atEOF: cancel}
	_, err = buildLowerImage(ctx, probed, t.TempDir(), nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "failed to build the root filesystem image") {
		t.Fatalf("build after an interrupt = %v, want the build itself to stop with %v", err, context.Canceled)
	}
}

// HULL_TEST_IMAGE names a real image by digest, for example
// docker.io/library/alpine@sha256:... It is built and checked the way the
// fixture is, and its hash is printed, so the same digest built on another
// OS can be compared.
func TestBuildLowerImageOfARealImage(t *testing.T) {
	ref := os.Getenv("HULL_TEST_IMAGE")
	if ref == "" {
		t.Skip("HULL_TEST_IMAGE is not set; it names a real image by digest, e.g. registry/repo@sha256:<hex>")
	}
	if !strings.Contains(ref, "@sha256:") {
		t.Fatalf("HULL_TEST_IMAGE=%q must pin a digest", ref)
	}
	img, err := crane.Pull(ref, crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		t.Fatal(err)
	}
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	res, err := buildLowerImage(context.Background(), layers, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ext4 := filepath.Join(dir, lowerImageName)
	t.Logf("HULL_TEST_IMAGE %s: %d layers, %d entries, %d bytes", ref, len(layers), res.Entries, res.Size)
	t.Logf("rootfs.ext4 sha256 %s", fileSHA256(t, ext4))
	fsckImage(t, ext4)
	if _, err := os.Stat(filepath.Join(dir, guestFilesDir, "etc", "passwd")); err != nil {
		t.Errorf("the image's etc/passwd was not saved: %v", err)
	}
}
