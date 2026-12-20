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

//go:build linux

package containerd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/brig-sh/hull/internal/containerd/containerdtest"
)

// layerTar returns an uncompressed layer with entries, in order.
func layerTar(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, hdr := range entries {
		// Linkname carries a regular file's content, to keep a layer to one
		// literal.
		var data string
		if hdr.Typeflag == tar.TypeReg {
			data, hdr.Linkname = hdr.Linkname, ""
		}
		hdr.Size = int64(len(data))
		hdr.Mode = 0o644
		err := w.WriteHeader(&hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, err = w.Write([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
	}
	err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func file(name, data string) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Linkname: data}
}

// scanLayers does layerFiles' walk over layers, given from the top down.
func scanLayers(t *testing.T, name string, layers ...[]byte) (data string, found bool, err error) {
	t.Helper()
	files := make(map[string][]byte)
	names := []string{name}
	for _, layer := range layers {
		if len(names) == 0 {
			break
		}
		names, err = scanLayer(bytes.NewReader(layer), names, files)
		if err != nil {
			return "", false, err
		}
	}
	b, found := files[name]
	return string(b), found, nil
}

func TestScanLayerTakesTheFileTheImageHas(t *testing.T) {
	base := layerTar(t, tar.Header{Typeflag: tar.TypeDir, Name: "etc/"}, file("etc/passwd", "base"))
	other := layerTar(t, file("etc/passwd-", "backup"), file("usr/etc/passwd", "other"), file("etc/passwd/../group", "group"))
	for _, tc := range []struct {
		name   string
		layers [][]byte
		want   string
		found  bool
	}{
		{"in the base", [][]byte{other, base}, "base", true},
		{"the upper layer's wins", [][]byte{layerTar(t, file("etc/passwd", "upper")), base}, "upper", true},
		{"the layer's last entry wins", [][]byte{layerTar(t, file("etc/passwd", "first"), file("./etc/passwd", "last")), base}, "last", true},
		{"a rooted name", [][]byte{layerTar(t, file("/etc/passwd", "rooted")), base}, "rooted", true},
		{"removed", [][]byte{layerTar(t, file("etc/.wh.passwd", "")), base}, "", false},
		{"its directory removed", [][]byte{layerTar(t, file(".wh.etc", "")), base}, "", false},
		{"its directory emptied", [][]byte{layerTar(t, file("etc/.wh..wh..opq", "")), base}, "", false},
		{"its directory emptied and the file written again",
			[][]byte{layerTar(t, file("etc/passwd", "new"), file("etc/.wh..wh..opq", "")), base}, "new", true},
		{"another file removed", [][]byte{layerTar(t, file("etc/.wh.passwd-", ""), file("usr/.wh..wh..opq", "")), base}, "base", true},
		{"in no layer", [][]byte{other}, "", false},
	} {
		got, found, err := scanLayers(t, passwdFile, tc.layers...)
		if err != nil || got != tc.want || found != tc.found {
			t.Errorf("%s: %q, %t, %v; want %q, %t", tc.name, got, found, err, tc.want, tc.found)
		}
	}
}

// The image decides what is at etc/passwd. hull reads a regular file of a
// sane size there and refuses the rest, even when a lower layer has a good
// file that the upper one covers.
func TestScanLayerRefusesWhatItCannotRead(t *testing.T) {
	base := layerTar(t, file("etc/passwd", "agent:x:0:0::/:/bin/sh\n"))
	for name, top := range map[string][]byte{
		"a symlink":              layerTar(t, tar.Header{Typeflag: tar.TypeSymlink, Name: "etc/passwd", Linkname: "/proc/self/environ"}),
		"a hard link":            layerTar(t, tar.Header{Typeflag: tar.TypeLink, Name: "etc/passwd", Linkname: "etc/shadow"}),
		"a FIFO":                 layerTar(t, tar.Header{Typeflag: tar.TypeFifo, Name: "etc/passwd"}),
		"a linked etc":           layerTar(t, tar.Header{Typeflag: tar.TypeSymlink, Name: "etc", Linkname: "usr/etc"}),
		"a file through a link":  layerTar(t, tar.Header{Typeflag: tar.TypeSymlink, Name: "etc", Linkname: "usr/etc"}, file("etc/passwd", "x")),
		"a file too large":       layerTar(t, file("etc/passwd", strings.Repeat("x", maxUserFile+1))),
		"a layer that is no tar": []byte(strings.Repeat("not a tar ", 100)),
	} {
		got, found, err := scanLayers(t, passwdFile, top, base)
		if err == nil {
			t.Errorf("%s: read %q, %t; want an error", name, got, found)
		}
	}
}

func TestNamedUser(t *testing.T) {
	files := map[string][]byte{
		passwdFile: []byte("root:x:0:0:root:/root:/bin/sh\nagent:x:1500:2000::/home/agent:/bin/sh\r\nshort:x:7\n" +
			"words:x:abc:1::/:\nminus:x:4294967295:1::/:\nempty:x:::::\nagent:x:0:0::/:/bin/sh\n"),
		groupFile: []byte("root:x:0:\ncrew:x:2000:agent\nstaff:x:50:\nwords:x:abc:\n"),
	}
	read := func(names ...string) (map[string][]byte, error) {
		out := make(map[string][]byte)
		for _, n := range names {
			out[n] = files[n]
		}
		return out, nil
	}
	for user, want := range map[string]User{
		"agent":       {1500, 2000},
		"agent:":      {1500, 2000},
		"agent:staff": {1500, 50},
		"agent:7":     {1500, 7},
		"1000:staff":  {1000, 50},
		"root:staff":  {0, 50},
	} {
		got, err := namedUser(user, read)
		if err != nil || got != want {
			t.Errorf("namedUser(%q) = %+v, %v; want %+v", user, got, err, want)
		}
	}
	// Nothing falls back to root, the zero User: not a user or group that is
	// missing, nor an entry with no usable ID.
	for _, user := range []string{"nobody", "agent:nobody", "1000:nobody", "short", "words", "minus", "empty", "agent:words", "", ":staff"} {
		got, err := namedUser(user, read)
		if err == nil {
			t.Errorf("namedUser(%q) = %+v, want an error", user, got)
		}
	}
	_, err := namedUser("agent", func(...string) (map[string][]byte, error) { return nil, nil })
	if err == nil || !strings.Contains(err.Error(), "no /etc/passwd") {
		t.Errorf("an image with no passwd file: %v, want an error that names it", err)
	}
	failed := errors.New("blob not found")
	_, err = namedUser("agent", func(...string) (map[string][]byte, error) { return nil, failed })
	if !errors.Is(err, failed) {
		t.Errorf("a layer that cannot be read: %v, want its error", err)
	}
}

func TestParseUserLabel(t *testing.T) {
	got, ok := parseUserLabel("1500:2000")
	if !ok || got != (User{1500, 2000}) {
		t.Errorf("parseUserLabel(1500:2000) = %+v, %t", got, ok)
	}
	for _, v := range []string{"", "1500", "1500:", ":", "a:b", "1500:2000:1", "-1:0", "4294967295:0"} {
		got, ok = parseUserLabel(v)
		if ok {
			t.Errorf("parseUserLabel(%q) = %+v, want it refused", v, got)
		}
	}
}

// userImage records an image whose USER is user, with one gzipped layer
// under another that has nothing of interest, and returns its config's
// digest.
func userImage(ctx context.Context, t *testing.T, c *client.Client, name, user string, layer []byte) digest.Digest {
	t.Helper()
	cs := c.ContentStore()
	p := platforms.DefaultSpec()
	var layers []ocispec.Descriptor
	var diffs []digest.Digest
	for _, l := range [][]byte{layer, layerTar(t, file("srv/data", user))} {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, err := w.Write(l)
		if err != nil {
			t.Fatal(err)
		}
		err = w.Close()
		if err != nil {
			t.Fatal(err)
		}
		desc := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    digest.FromBytes(buf.Bytes()),
			Size:      int64(buf.Len()),
		}
		err = content.WriteBlob(ctx, cs, desc.Digest.String(), bytes.NewReader(buf.Bytes()), desc)
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, desc)
		diffs = append(diffs, digest.FromBytes(l))
	}
	config := containerdtest.WriteBlob(ctx, t, cs, ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: p,
		Config:   ocispec.ImageConfig{User: user, Cmd: []string{"true"}},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: diffs},
	})
	manifest := containerdtest.WriteBlob(ctx, t, cs, ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    layers,
	})
	manifest.Platform = &p
	containerdtest.CreateImage(ctx, t, c, name, manifest)
	return config.Digest
}

// An image that names its user runs as the uid and gid its own files give
// the name, and a second run takes them from the label the first one left.
func TestLoadRunImageResolvesANamedUser(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	const name = "example.com/hull-test/named-user:1"
	config := userImage(ctx, t, c, name, "agent:crew", layerTar(t,
		file("etc/passwd", "root:x:0:0::/root:/bin/sh\nagent:x:1500:1500::/home/agent:/bin/sh\n"),
		file("etc/group", "root:x:0:\ncrew:x:2000:\n")))
	img, err := ImageForRun(ctx, c, name, "never", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	if image.User != (User{1500, 2000}) {
		t.Fatalf("user = %+v, want 1500:2000", image.User)
	}
	ctr, err := newSnapshotterContainer(ctx, t, c, image, snapshotterRunConfig(t, "vm", ""))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Process.User.UID != 1500 || spec.Process.User.GID != 2000 {
		t.Errorf("the container runs as %+v, want 1500:2000", spec.Process.User)
	}

	cs := c.ContentStore()
	info, err := cs.Info(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	if info.Labels[labelUser] != "1500:2000" {
		t.Errorf("labels of the config = %v, want %s=1500:2000", info.Labels, labelUser)
	}
	manifest, err := images.Manifest(ctx, cs, img.Target(), img.Platform())
	if err != nil {
		t.Fatal(err)
	}
	// With the layers gone, only the label can answer.
	for _, l := range manifest.Layers {
		err = cs.Delete(ctx, l.Digest)
		if err != nil {
			t.Fatal(err)
		}
	}
	again, err := LoadRunImage(ctx, img)
	if err != nil || !reflect.DeepEqual(again.User, image.User) {
		t.Errorf("a second run's user = %+v, %v; want the first's", again.User, err)
	}
	_, err = cs.Update(ctx, content.Info{Digest: config, Labels: map[string]string{labelUser: "root"}}, "labels."+labelUser)
	if err != nil {
		t.Fatal(err)
	}
	again, err = LoadRunImage(ctx, img)
	if err == nil {
		t.Errorf("with a label hull did not write and no layers, user = %+v, want an error", again.User)
	}
}

// A name the image does not list fails the run before it creates anything.
func TestLoadRunImageRefusesAnUnknownUser(t *testing.T) {
	c := instancesClient(t)
	ctx := containerdtest.Lease(context.Background(), t, c)
	const name = "example.com/hull-test/unknown-user:1"
	config := userImage(ctx, t, c, name, "agent", layerTar(t, file("etc/passwd", "root:x:0:0::/root:/bin/sh\n")))
	img, err := ImageForRun(ctx, c, name, "never", runPlatform(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := LoadRunImage(ctx, img)
	if err == nil || !strings.Contains(err.Error(), `/etc/passwd has no "agent"`) {
		t.Fatalf("user = %+v, error = %v; want a refusal that names the missing user", image.User, err)
	}
	info, err := c.ContentStore().Info(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := info.Labels[labelUser]
	if ok {
		t.Errorf("labels of the config = %v, want no %s after a refusal", info.Labels, labelUser)
	}
}
