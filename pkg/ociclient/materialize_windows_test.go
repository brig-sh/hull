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

//go:build windows

package ociclient

import (
	"context"
	"io"
	stdlog "log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func newTestRegistry(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	h := registry.New(registry.Logger(stdlog.New(io.Discard, "", 0)))
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func newTestClient(t *testing.T) (*Client, *store.Store) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := New(s)
	c.Quiet = true
	return c, s
}

func imageNames(t *testing.T, s *store.Store) []string {
	t.Helper()
	entries, err := os.ReadDir(s.ImagesDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestWindowsPullBuildsTheExt4Image(t *testing.T) {
	img := fixtureImage(t)
	host := newTestRegistry(t, nil)
	ref := host + "/test/fixture:1"
	if err := crane.Push(img, ref); err != nil {
		t.Fatal(err)
	}
	want, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	c, s := newTestClient(t)

	res, err := c.PullPlatform(t.Context(), ref, DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != want.String() {
		t.Fatalf("pulled %s, want %s", res.Digest, want)
	}
	dir := s.ImageDir(res.Digest)
	if filepath.Base(dir) != "sha256-"+want.Hex {
		t.Errorf("image directory %q, want sha256-%s", filepath.Base(dir), want.Hex)
	}
	for _, f := range []string{"rootfs.ext4", "image.json", "oci-config.json", `guestfiles\etc\passwd`} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("image directory lacks %s: %v", f, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "rootfs" || strings.HasSuffix(e.Name(), ".blob") {
			t.Errorf("image directory holds %s, which must not be there", e.Name())
		}
	}
	if !s.ImageComplete(res.Digest) {
		t.Error("the pulled image is not complete")
	}
	if err := s.VerifyImage(res.Digest); err != nil {
		t.Errorf("the pulled image fails verification: %v", err)
	}
	if names := imageNames(t, s); len(names) != 1 {
		t.Errorf("images/ holds %v, want only the image", names)
	}

	// A named USER resolves from the passwd and group saved from the image.
	cfg, err := c.LoadImageConfig(res.Digest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "bundle")
	if err := c.GenerateBundle(bundle, res.Digest, cfg); err != nil {
		t.Fatal(err)
	}
	spec := createOCISpec(cfg, c.userLookupDir(bundle, res.Digest))
	if spec.Process.User.UID != 1234 || spec.Process.User.GID != 2345 {
		t.Errorf("user app resolved to %d:%d, want 1234:2345", spec.Process.User.UID, spec.Process.User.GID)
	}
	if got, err := os.ReadDir(bundle); err != nil || len(got) != 1 || got[0].Name() != "config.json" {
		t.Errorf("bundle holds %v, %v; want config.json only", got, err)
	}
}

func TestWindowsSecondPullIsANoOp(t *testing.T) {
	host := newTestRegistry(t, nil)
	ref := host + "/test/fixture:1"
	if err := crane.Push(fixtureImage(t), ref); err != nil {
		t.Fatal(err)
	}
	c, s := newTestClient(t)
	res, err := c.PullPlatform(t.Context(), ref, DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	ext4 := filepath.Join(s.ImageDir(res.Digest), "rootfs.ext4")
	before, err := os.Stat(ext4)
	if err != nil {
		t.Fatal(err)
	}

	hook := logtest.NewLocal(log.Logger)
	oldLevel := log.Logger.GetLevel()
	log.Logger.SetLevel(logrus.DebugLevel)
	defer log.Logger.SetLevel(oldLevel)
	time.Sleep(20 * time.Millisecond)
	if _, err := c.PullPlatform(t.Context(), ref, DefaultPlatform); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "already present, skipping unpack") {
			found = true
		}
	}
	if !found {
		t.Error("the second pull did not log that the image was already present")
	}
	after, err := os.Stat(ext4)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Errorf("rootfs.ext4 changed on the second pull: %v %d -> %v %d",
			before.ModTime(), before.Size(), after.ModTime(), after.Size())
	}
}

// heldWriter lets limit bytes of a response through and then holds the
// connection until the request is over, as a registry that stalls part-way
// through a layer does.
type heldWriter struct {
	http.ResponseWriter
	r       *http.Request
	limit   int
	n       int
	started chan struct{}
	once    sync.Once
}

func (w *heldWriter) Write(b []byte) (int, error) {
	if w.n < w.limit {
		take := min(len(b), w.limit-w.n)
		n, err := w.ResponseWriter.Write(b[:take])
		w.n += n
		if err != nil || take == len(b) {
			return n, err
		}
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	w.once.Do(func() { close(w.started) })
	<-w.r.Context().Done()
	return 0, w.r.Context().Err()
}

func TestWindowsCancelledPullLeavesNoImage(t *testing.T) {
	big := make([]byte, 1<<20)
	rand.New(rand.NewSource(1)).Read(big)
	layer := tarLayer(t, []tarFile{{name: "big", body: string(big), mode: 0o644}})
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.ConfigFile(img, &v1.ConfigFile{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := layer.Digest()
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	host := newTestRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+d.String()) {
				rw = &heldWriter{ResponseWriter: rw, r: r, limit: 64 << 10, started: started}
			}
			h.ServeHTTP(rw, r)
		})
	})
	ref := host + "/test/big:1"
	if err := crane.Push(img, ref); err != nil {
		t.Fatal(err)
	}
	c, s := newTestClient(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.PullPlatform(ctx, ref, DefaultPlatform)
		errc <- err
	}()
	select {
	case <-started:
	case err := <-errc:
		t.Fatalf("the pull ended before it reached the stalled layer: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the pull never reached the layer")
	}
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("a cancelled pull succeeded")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled pull did not return")
	}
	if images, err := s.ListImages(); err != nil || len(images) != 0 {
		t.Errorf("ListImages = %v, %v; want none", images, err)
	}
	if names := imageNames(t, s); len(names) != 0 {
		t.Errorf("images/ holds %v after a cancelled pull", names)
	}
}

// The default platform picks the linux/amd64 child of an index.
func TestWindowsDefaultPlatformPicksAmd64(t *testing.T) {
	amd := fixtureImage(t)
	armLayer := tarLayer(t, []tarFile{{name: "arm", body: "arm", mode: 0o644}})
	arm, err := mutate.AppendLayers(empty.Image, armLayer)
	if err != nil {
		t.Fatal(err)
	}
	arm, err = mutate.ConfigFile(arm, &v1.ConfigFile{OS: "linux", Architecture: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
	)
	host := newTestRegistry(t, nil)
	ref := host + "/test/multi:1"
	parsed, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(parsed, idx); err != nil {
		t.Fatal(err)
	}
	want, err := amd.Digest()
	if err != nil {
		t.Fatal(err)
	}
	c, s := newTestClient(t)
	res, err := c.PullPlatform(t.Context(), ref, DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != want.String() {
		t.Fatalf("pulled %s, want the amd64 child %s", res.Digest, want)
	}
	meta, err := s.GetImage(res.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Platform != "linux/amd64" || meta.IndexDigest == "" {
		t.Errorf("metadata platform %q, index digest %q; want linux/amd64 and an index digest", meta.Platform, meta.IndexDigest)
	}
}

func TestWindowsRmiRemovesTheImage(t *testing.T) {
	host := newTestRegistry(t, nil)
	ref := host + "/test/fixture:1"
	if err := crane.Push(fixtureImage(t), ref); err != nil {
		t.Fatal(err)
	}
	c, s := newTestClient(t)
	res, err := c.PullPlatform(t.Context(), ref, DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteImage(res.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.ImageDir(res.Digest)); !os.IsNotExist(err) {
		t.Errorf("the image directory is still there: %v", err)
	}
	if images, err := s.ListImages(); err != nil || len(images) != 0 {
		t.Errorf("ListImages = %v, %v; want none", images, err)
	}
	if _, err := c.PullPlatform(t.Context(), ref, DefaultPlatform); err != nil {
		t.Errorf("a pull after rmi failed: %v", err)
	}
}

func TestWindowsDefaultPlatformIsTheHostArch(t *testing.T) {
	if want := "linux/" + runtime.GOARCH; DefaultPlatform != want {
		t.Fatalf("DefaultPlatform = %q, want %q", DefaultPlatform, want)
	}
}
