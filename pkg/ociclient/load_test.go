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
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	gcrtarball "github.com/google/go-containerregistry/pkg/v1/tarball"
)

// writeArchive writes a one-layer linux/arm64 image as a `docker save`
// archive tagged tag, and returns its path and image digest.
func writeArchive(t *testing.T, tag, content string) (string, string) {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, testLayer(t, content))
	if err != nil {
		t.Fatalf("AppendLayers: %v", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("ConfigFile: %v", err)
	}
	cfg = cfg.DeepCopy()
	cfg.OS, cfg.Architecture, cfg.Variant = "linux", "arm64", "v8"
	if img, err = mutate.ConfigFile(img, cfg); err != nil {
		t.Fatalf("mutate.ConfigFile: %v", err)
	}
	digest, err := img.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	ref, err := name.NewTag(tag)
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}
	path := filepath.Join(t.TempDir(), "image.tar")
	if err := gcrtarball.WriteToFile(path, ref, img); err != nil {
		t.Fatalf("WriteToFile: %v", err)
	}
	return path, digest.String()
}

func TestLoadTarball(t *testing.T) {
	path, want := writeArchive(t, "example.com/ops-bot:dev", "loaded")

	for _, tc := range []struct{ name, tag, wantRef string }{
		{"archive tag", "", "example.com/ops-bot:dev"},
		{"retagged", "ops-bot:local", "ops-bot:local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := newClient(t)
			c.Quiet = true
			res, err := c.LoadTarball(path, tc.tag)
			if err != nil {
				t.Fatalf("LoadTarball: %v", err)
			}
			if res.Digest != want {
				t.Fatalf("digest = %s, want %s", res.Digest, want)
			}
			if !s.ImageComplete(want) {
				t.Fatal("loaded image is not complete in the store")
			}
			meta, err := s.GetImage(want)
			if err != nil {
				t.Fatalf("GetImage: %v", err)
			}
			// run finds a cached image by Ref and Platform, so both must match a pull's.
			if meta.Ref != tc.wantRef || meta.Platform != DefaultPlatform {
				t.Fatalf("metadata ref/platform = %q/%q, want %q/%q", meta.Ref, meta.Platform, tc.wantRef, DefaultPlatform)
			}
			got, err := os.ReadFile(filepath.Join(s.RootDir(), "images", want, "rootfs", testFileName))
			if err != nil || string(got) != "loaded" {
				t.Fatalf("rootfs file = %q, %v; want %q", got, err, "loaded")
			}
		})
	}
}
