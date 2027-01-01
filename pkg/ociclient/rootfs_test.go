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

package ociclient

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const testPasswd = "root:x:0:0:root:/root:/bin/sh\ndev:x:1234:2345::/home/dev:/bin/sh\n"

func tarLayer(t *testing.T, headers ...tar.Header) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range headers {
		// PAXRecords carries the contents to the writer below.
		body := h.PAXRecords["TEST.body"]
		h.PAXRecords = nil
		h.Size = int64(len(body))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return static.NewLayer(buf.Bytes(), types.OCIUncompressedLayer)
}

func tarDir(name string, mode int64) tar.Header {
	return tar.Header{Name: name, Mode: mode, Typeflag: tar.TypeDir}
}

func tarFile(name, body string) tar.Header {
	return tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, PAXRecords: map[string]string{"TEST.body": body}}
}

// userLayer has a named user and a hosts file.
func userLayer(t *testing.T) v1.Layer {
	return tarLayer(t, tarDir("etc/", 0o755),
		tarFile("etc/passwd", testPasswd), tarFile("etc/hosts", "127.0.0.1 localhost\n"), tarFile("data", "content"))
}

func pushConfig(t *testing.T, r *blobRegistry, repo string, cfg v1.Config, layers ...v1.Layer) string {
	t.Helper()
	ref, err := name.ParseReference(r.host+"/"+repo+":latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	if img, err = mutate.Config(img, cfg); err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	return ref.String()
}

func pullOverlay(t *testing.T, c *Client, ref string) string {
	t.Helper()
	t.Setenv("HULL_ROOTFS_MODE", "overlay-block")
	res, err := c.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return res.Digest
}

// A pull for an overlay-block run stores the image once, and the run still
// gets the image's user and hosts file.
func TestOverlayBlockPullLeavesTheTreeOut(t *testing.T) {
	r := newBlobRegistry(t)
	layer := userLayer(t)
	ref := pushConfig(t, r, "app/lower-only", v1.Config{User: "dev"}, layer)
	c, s := newClient(t)
	digest := pullOverlay(t, c, ref)

	if s.HasRootfs(digest) {
		t.Error("the pull unpacked rootfs/")
	}
	if !s.ImageComplete(digest) {
		t.Fatal("the image is not complete, so every run would pull it again")
	}
	cfg, err := c.LoadImageConfig(digest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "bundle")
	if err := c.GenerateBundle(bundle, digest, cfg); err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Process struct {
			User struct{ UID, GID uint32 }
			Env  []string
		}
	}
	data, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if u := spec.Process.User; u.UID != 1234 || u.GID != 2345 {
		t.Errorf("the run is user %d:%d, want 1234:2345", u.UID, u.GID)
	}
	if hosts, err := os.ReadFile(filepath.Join(bundle, "rootfs", "etc", "hosts")); err != nil || string(hosts) != "127.0.0.1 localhost\n" {
		t.Errorf("etc/hosts = %q (%v)", hosts, err)
	}

	// The same digest again is a cache hit.
	pullOverlay(t, c, ref)
	if n := r.getsOf(t, layer); n != 1 {
		t.Errorf("the layer was downloaded %d times, want 1", n)
	}
}

// The tree is only left out when the run asks for the ext4 image and the
// files hull reads from the tree could be saved without it.
func TestPullKeepsTheTreeWhenItIsNeeded(t *testing.T) {
	link := tar.Header{Name: "etc/passwd", Linkname: "../data", Mode: 0o777, Typeflag: tar.TypeSymlink}
	for _, tc := range []struct {
		name, mode string
		labels     map[string]string
		layer      v1.Layer
	}{
		{"default mode", "", nil, userLayer(t)},
		{"urunc label", "overlay-block", map[string]string{UnikernelTypeAnnotation: "linux"}, userLayer(t)},
		{"urunc.json", "overlay-block", nil, tarLayer(t, tarFile("urunc.json", "{}"))},
		{"passwd is a symlink", "overlay-block", nil, tarLayer(t, tarDir("etc/", 0o755), link, tarFile("data", testPasswd))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HULL_ROOTFS_MODE", tc.mode)
			r := newBlobRegistry(t)
			c, s := newClient(t)
			res, err := c.Pull(context.Background(), pushConfig(t, r, "app/tree", v1.Config{Labels: tc.labels}, tc.layer))
			if err != nil {
				t.Fatal(err)
			}
			if !s.HasRootfs(res.Digest) || !s.ImageComplete(res.Digest) {
				t.Error("the image has no complete rootfs/")
			}
			if _, err := os.Stat(filepath.Join(s.ImageDir(res.Digest), LowerRootfsName)); err != nil {
				t.Errorf("the ext4 image is missing: %v", err)
			}
			if err := s.VerifyImage(res.Digest); err != nil {
				t.Errorf("VerifyImage: %v", err)
			}
		})
	}
}

// A run in another mode gets the tree from the stored layers, with no
// download, and the ext4 image is not rebuilt for it.
func TestEnsureRootfsUnpacksTheStoredLayers(t *testing.T) {
	r := newBlobRegistry(t)
	layer := userLayer(t)
	c, s := newClient(t)
	digest := pullOverlay(t, c, pushConfig(t, r, "app/ensure", v1.Config{}, layer))
	imageDir := s.ImageDir(digest)
	// What a run that died here leaves behind.
	if err := os.MkdirAll(filepath.Join(imageDir, rootfsStagingName, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(imageDir, LowerRootfsName))
	if err != nil {
		t.Fatal(err)
	}

	for range 2 { // the second call finds the tree
		if err := c.EnsureRootfs(context.Background(), digest, false); err != nil {
			t.Fatal(err)
		}
	}
	rootfs := s.ImageRootfsDir(digest)
	if got, err := os.ReadFile(filepath.Join(rootfs, "data")); err != nil || string(got) != "content" {
		t.Errorf("rootfs/data = %q (%v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(rootfs, "junk")); err == nil {
		t.Error("the leftover of a dead run is in the rootfs")
	}
	if n := r.getsOf(t, layer); n != 1 {
		t.Errorf("the layer was downloaded %d times, want only the pull's", n)
	}
	after, err := os.Stat(filepath.Join(imageDir, LowerRootfsName))
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the ext4 image changed (%v)", err)
	}
	stamp, err := os.Stat(filepath.Join(imageDir, "unpack-schema"))
	if err != nil {
		t.Fatal(err)
	}
	if after.ModTime().Before(stamp.ModTime()) {
		t.Error("the ext4 image is older than the stamp, so the next run would rebuild it")
	}

	// The entry count came with the tree, so damage to it is seen.
	if err := s.VerifyImage(digest); err != nil {
		t.Fatalf("VerifyImage: %v", err)
	}
	if err := os.Remove(filepath.Join(rootfs, "data")); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyImage(digest); !errors.Is(err, store.ErrImageDamaged) {
		t.Errorf("VerifyImage after losing a file = %v, want ErrImageDamaged", err)
	}
}

// The layers are the only source of the tree, so one that is gone or damaged
// is fetched again, or named when the run may not download.
func TestEnsureRootfsReplacesALayerItCannotUse(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"missing": os.Remove,
		"damaged": func(path string) error {
			fi, err := os.Stat(path)
			if err != nil {
				return err
			}
			return os.WriteFile(path, make([]byte, fi.Size()), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBlobRegistry(t)
			layer := userLayer(t)
			c, s := newClient(t)
			digest := pullOverlay(t, c, pushConfig(t, r, "app/lost", v1.Config{}, layer))
			d, err := layer.Digest()
			if err != nil {
				t.Fatal(err)
			}
			if err := damage(filepath.Join(s.BlobDir(), d.Hex)); err != nil {
				t.Fatal(err)
			}

			if err := c.EnsureRootfs(context.Background(), digest, false); !errors.Is(err, ErrLayerNotStored) {
				t.Errorf("without a download: %v, want ErrLayerNotStored", err)
			}
			if s.HasRootfs(digest) {
				t.Fatal("a failed unpack left a rootfs/")
			}
			if err := c.EnsureRootfs(context.Background(), digest, true); err != nil {
				t.Fatal(err)
			}
			if n := r.getsOf(t, layer); n != 2 {
				t.Errorf("the layer was downloaded %d times, want 2", n)
			}
			if got, err := os.ReadFile(filepath.Join(s.ImageRootfsDir(digest), "data")); err != nil || string(got) != "content" {
				t.Errorf("rootfs/data = %q (%v)", got, err)
			}
		})
	}
}
