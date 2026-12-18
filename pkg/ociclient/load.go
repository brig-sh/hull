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
	"fmt"
	"io"
	"os"

	"github.com/google/go-containerregistry/pkg/name"
	dockerarchive "github.com/google/go-containerregistry/pkg/v1/tarball"
)

// LoadTarball stores the image in a `docker save` archive under ref, the
// reference later runs look it up by. An empty ref takes the archive's tag,
// which it must then have exactly one of.
func (c *Client) LoadTarball(path, ref string) (*PullResult, error) {
	manifest, err := dockerarchive.LoadManifest(func() (io.ReadCloser, error) { return os.Open(path) })
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(manifest) == 0 {
		return nil, fmt.Errorf("%s holds no images", path)
	}
	if ref == "" {
		var tags []string
		for _, d := range manifest {
			tags = append(tags, d.RepoTags...)
		}
		if len(tags) != 1 {
			return nil, fmt.Errorf("%s has %d tags, so name the reference to store it under with --tag", path, len(tags))
		}
		ref = tags[0]
	}

	// With one image in the archive, ref is free to retag it. With several,
	// it has to be one of the archive's tags, which is how the image is picked.
	var tag *name.Tag
	if len(manifest) > 1 {
		t, err := name.NewTag(ref)
		if err != nil {
			return nil, fmt.Errorf("invalid tag %q: %w", ref, err)
		}
		tag = &t
	}
	img, err := dockerarchive.ImageFromPath(path, tag)
	if err != nil {
		return nil, fmt.Errorf("failed to load image from %s: %w", path, err)
	}
	config, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("failed to get image config: %w", err)
	}

	// Recorded the way a pull records it, so `run --platform` matches it the
	// same way: arm64's v8 variant is implied, as in DefaultPlatform.
	platform := config.OS + "/" + config.Architecture
	if config.Variant != "" && config.Architecture != "arm64" {
		platform += "/" + config.Variant
	}
	return c.storeImage(img, ref, platform, "", "load")
}
