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

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

// cachedDigest looks up a locally cached image by tag, by store digest or by a
// reference that pins a digest. See store.ImageMetadata.Answers for how each
// is matched.
//
// A metadata hit only counts if the unpacked rootfs is there too. An
// interrupted pull can leave image.json without one, and trusting the record
// alone made every later run fail on a missing rootfs with no way out but
// deleting the store by hand. Reporting an incomplete image as a miss lets the
// caller re-pull and heal it.
// A tag can match several stored images: pulling a republished tag adds a new
// digest without retiring the old one. Directory order is meaningless there, so
// take the most recently pulled match, which is the one the user last asked for.
func cachedDigest(s *store.Store, ref, platform string) (string, bool) {
	images, err := s.ListImages()
	if err != nil {
		return "", false
	}
	want := store.ParseReference(ref)
	var best *store.ImageMetadata
	for _, img := range images {
		if !img.Answers(want) {
			continue
		}
		// The store is digest-keyed so platform variants of a tag coexist;
		// the lookup must honor that or an arm64 pull satisfies a later
		// --platform linux/amd64 run. Entries from before the field existed
		// were all pulled as the default platform, so they keep matching it.
		entryPlatform := img.Platform
		if entryPlatform == "" {
			entryPlatform = ociclient.DefaultPlatform
		}
		if entryPlatform != platform {
			continue
		}
		if !s.ImageComplete(img.Digest) {
			// The rootfs is checked first because an interrupted pull leaves
			// no layout stamp either, and reading the stamp first reported
			// every half-written image as one an older hull had unpacked.
			// Both are misses; only the diagnosis was wrong.
			imageDir := filepath.Join(s.RootDir(), "images", img.Digest)
			if fi, err := os.Stat(filepath.Join(imageDir, "rootfs")); err != nil || !fi.IsDir() {
				log.Warnf("cached image %s is incomplete (no rootfs); re-pulling", img.Digest)
			} else {
				log.Warnf("cached image %s was unpacked by an older hull (layout %d, current %d), "+
					"so it is missing the file ownership and setuid bits the guest needs; re-pulling",
					img.Digest, store.ReadUnpackSchema(imageDir), store.UnpackSchema)
			}
			continue
		}
		if best == nil || img.PulledAt.After(best.PulledAt) {
			best = img
		}
	}
	if best == nil {
		return "", false
	}
	return best.Digest, true
}

// resolveImageDigest gets the image digest, pulling according to policy.
//
// Note what "missing" means for a tag: a tag is a moving target, and a cached
// entry for it is whatever that tag pointed at when it was first pulled. We do
// not re-resolve it, so a republished tag is never picked up. That is docker's
// behaviour too, and --pull=always is the way out of it. Anything that must
// track a tag (CI, a wrapper that should follow releases) should say so.
func resolveImageDigest(ctx context.Context, client *ociclient.Client, s *store.Store, ref, policy, platform string) (string, error) {
	if policy != pullAlways {
		if digest, ok := cachedDigest(s, ref, platform); ok {
			return digest, nil
		}
		if policy == pullNever {
			return "", fmt.Errorf("image %s is not cached and --pull=never was given", ref)
		}
	}

	// Pull the image
	result, err := client.PullPlatform(ctx, ref, platform)
	if err != nil {
		// Go 1.26.4's signal cancellation cause, returned by net/http, does
		// not match context.Canceled. Preserve both the context error and
		// the underlying pull error for callers on every supported version.
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		return "", fmt.Errorf("failed to pull image %s: %w", ref, err)
	}

	return result.Digest, nil
}
