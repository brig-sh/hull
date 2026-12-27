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
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	gcrtarball "github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// blobRegistry serves images from an in-memory registry and counts the GETs
// of each blob. tamper, when set, replaces a blob's bytes on the way out.
type blobRegistry struct {
	host   string
	mu     sync.Mutex
	gets   map[string]int
	tamper func(path string, b []byte) []byte
}

func newBlobRegistry(t *testing.T) *blobRegistry {
	t.Helper()
	r := &blobRegistry{gets: map[string]int{}}
	backend := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/blobs/") {
			d := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			r.mu.Lock()
			r.gets[d]++
			tamper := r.tamper
			r.mu.Unlock()
			if tamper != nil {
				rec := httptest.NewRecorder()
				backend.ServeHTTP(rec, req)
				for k, v := range rec.Header() {
					w.Header()[k] = v
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(tamper(req.URL.Path, rec.Body.Bytes()))
				return
			}
		}
		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	r.host = u.Host
	return r
}

func (r *blobRegistry) push(t *testing.T, repo string, layers ...v1.Layer) string {
	t.Helper()
	ref, err := name.ParseReference(r.host+"/"+repo+":latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	return ref.String()
}

func (r *blobRegistry) getsOf(t *testing.T, l v1.Layer) int {
	t.Helper()
	d, err := l.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gets[d.String()]
}

// An image update shares most of its layers with the image before it. Those
// are read from the blob store, and only the new layer is downloaded.
func TestPullDownloadsOnlyTheLayersTheStoreLacks(t *testing.T) {
	r := newBlobRegistry(t)
	base, top := testLayer(t, "base"), bytesLayer(t, twoFileLayer(t))
	first := r.push(t, "app/v1", base)
	second := r.push(t, "app/v2", base, top)
	c, s := newClient(t)

	if _, err := c.Pull(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	res, err := c.Pull(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.getsOf(t, base); n != 1 {
		t.Errorf("the shared layer was downloaded %d times, want 1", n)
	}
	if n := r.getsOf(t, top); n != 1 {
		t.Errorf("the new layer was downloaded %d times, want 1", n)
	}
	img, err := s.GetImage(res.Digest)
	if err != nil {
		t.Fatal(err)
	}
	bd, _ := base.Digest()
	td, _ := top.Digest()
	if strings.Join(img.Layers, ",") != bd.String()+","+td.String() {
		t.Errorf("the image records layers %v, want the base and then the top", img.Layers)
	}
	for _, f := range []string{testFileName, "first", "second"} {
		if _, err := os.Stat(filepath.Join(s.RootDir(), "images", res.Digest, "rootfs", f)); err != nil {
			t.Errorf("%s is missing from the updated image: %v", f, err)
		}
	}
}

// A registry that serves other bytes than the manifest names fails the pull,
// and nothing under that digest is kept for a later pull to trust.
func TestPullRefusesALayerThatDoesNotMatchItsDigest(t *testing.T) {
	r := newBlobRegistry(t)
	layer := testLayer(t, "the real content")
	ref := r.push(t, "app/bad", layer)
	d, _ := layer.Digest()
	r.tamper = func(path string, b []byte) []byte {
		if strings.HasSuffix(path, d.String()) && len(b) > 0 {
			b = append([]byte{}, b...)
			b[len(b)-1] ^= 0xff
		}
		return b
	}
	c, s := newClient(t)

	_, err := c.Pull(context.Background(), ref)
	if err == nil {
		t.Fatal("a pull of a tampered layer succeeded")
	}
	// go-containerregistry checks the digest of what it reads as well, and
	// whichever check sees the end of the stream first reports it.
	if !errors.Is(err, errBlobMismatch) && !strings.Contains(err.Error(), "checksum") {
		t.Errorf("the error does not say the layer did not match: %v", err)
	}
	left, _ := os.ReadDir(filepath.Join(s.RootDir(), "blobs", "sha256"))
	if len(left) != 0 {
		t.Errorf("the blob store kept %d files after a refused layer", len(left))
	}
}

// A blob file of the wrong size, left by something other than a pull, is
// not the layer. The pull downloads it again.
func TestPullReplacesAStoredBlobOfTheWrongSize(t *testing.T) {
	r := newBlobRegistry(t)
	layer := testLayer(t, "content")
	ref := r.push(t, "app/short", layer)
	c, s := newClient(t)
	d, _ := layer.Digest()
	dir := filepath.Join(s.RootDir(), "blobs", "sha256")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, d.Hex), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := c.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.getsOf(t, layer); n != 1 {
		t.Errorf("the layer was downloaded %d times, want 1", n)
	}
	if got, err := os.ReadFile(filepath.Join(s.RootDir(), "images", res.Digest, "rootfs", testFileName)); err != nil || string(got) != "content" {
		t.Errorf("rootfs holds %q (%v)", got, err)
	}
}

// A stored blob of the right size with other contents is not the layer
// either. A zeroed gzip layer fails to unpack; an uncompressed one with a
// changed byte unpacks without an error, into the wrong file.
func TestPullReplacesAStoredBlobWithTheWrongContents(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: testFileName, Mode: 0o644, Size: 7, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, "content"); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		layer  v1.Layer
		damage func([]byte) []byte
	}{
		{"zeroed gzip", testLayer(t, "content"), func(b []byte) []byte { return make([]byte, len(b)) }},
		{"changed tar", static.NewLayer(raw.Bytes(), types.OCIUncompressedLayer), func(b []byte) []byte {
			return bytes.Replace(b, []byte("content"), []byte("c0ntent"), 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBlobRegistry(t)
			ref := r.push(t, "app/damaged", tc.layer)
			c, s := newClient(t)
			d, err := tc.layer.Digest()
			if err != nil {
				t.Fatal(err)
			}
			rc, err := tc.layer.Compressed()
			if err != nil {
				t.Fatal(err)
			}
			good, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			bad := tc.damage(good)
			if len(bad) != len(good) || bytes.Equal(bad, good) {
				t.Fatal("the damaged blob must differ from the layer and have its size")
			}
			if err := os.MkdirAll(s.BlobDir(), 0o700); err != nil {
				t.Fatal(err)
			}
			blob := filepath.Join(s.BlobDir(), d.Hex)
			if err := os.WriteFile(blob, bad, 0o600); err != nil {
				t.Fatal(err)
			}

			res, err := c.Pull(context.Background(), ref)
			if err != nil {
				t.Fatal(err)
			}
			if n := r.getsOf(t, tc.layer); n != 1 {
				t.Errorf("the layer was downloaded %d times, want 1", n)
			}
			if got, err := os.ReadFile(blob); err != nil || !bytes.Equal(got, good) {
				t.Errorf("the store still holds the damaged layer (%v)", err)
			}
			if got, err := os.ReadFile(filepath.Join(s.RootDir(), "images", res.Digest, "rootfs", testFileName)); err != nil || string(got) != "content" {
				t.Errorf("rootfs holds %q (%v)", got, err)
			}
		})
	}
}

// On macOS the pull writes the lower image the run boots, from the layers,
// and it is fresh by the rule the run checks.
func TestPullWritesTheLowerImage(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the lower is built at pull time on macOS")
	}
	r := newBlobRegistry(t)
	ref := r.push(t, "app/lower", testLayer(t, "hello"), bytesLayer(t, twoFileLayer(t)))

	for _, env := range []string{"", "0"} {
		t.Run("HULL_PULL_LOWER="+env, func(t *testing.T) {
			t.Setenv("HULL_PULL_LOWER", env)
			c, s := newClient(t)
			res, err := c.Pull(context.Background(), ref)
			if err != nil {
				t.Fatal(err)
			}
			imageDir := filepath.Join(s.RootDir(), "images", res.Digest)
			lower := filepath.Join(imageDir, LowerRootfsName)
			fi, err := os.Stat(lower)
			if env == "0" {
				if err == nil {
					t.Fatal("HULL_PULL_LOWER=0 still built the lower")
				}
				return
			}
			if err != nil {
				t.Fatalf("the pull built no lower: %v", err)
			}
			if fi.Mode().Perm() != 0o400 {
				t.Errorf("the lower is %v, want read-only", fi.Mode().Perm())
			}
			stamp, err := os.Stat(filepath.Join(imageDir, "unpack-schema"))
			if err != nil {
				t.Fatal(err)
			}
			if fi.ModTime().Before(stamp.ModTime()) {
				t.Error("the lower is older than the unpack-schema stamp, so the run would rebuild it")
			}
			f, err := os.Open(lower)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			var magic [2]byte
			if _, err := f.ReadAt(magic[:], 1024+0x38); err != nil {
				t.Fatal(err)
			}
			if binary.LittleEndian.Uint16(magic[:]) != 0xEF53 {
				t.Errorf("the lower has no ext4 superblock")
			}
		})
	}
}

// twoFileLayer is a gzip layer holding the files "first" and "second".
func twoFileLayer(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range []struct{ name, body string }{{"first", "1"}, {"second", "2"}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f.body); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []io.Closer{tw, zw} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func bytesLayer(t *testing.T, data []byte) v1.Layer {
	t.Helper()
	l, err := gcrtarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}
