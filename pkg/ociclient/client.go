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
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brig-sh/hull/internal/imageplatform"
	"github.com/brig-sh/hull/internal/pullprogress"
	"github.com/brig-sh/hull/pkg/store"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Client provides OCI image operations
type Client struct {
	store *store.Store
	// Quiet suppresses pull progress output on stderr.
	Quiet bool
	// InstanceLive says whether an instance record can still have a VMM
	// behind it, which is what keeps a pull from displacing the image that
	// VMM is running on. hull wires in the check rmi uses, which looks at
	// the process; nil falls back to the record's status alone, which reads
	// a record left at "running" by a death as live and so keeps the image
	// for it until something reconciles the record.
	InstanceLive func(*store.InstanceState) bool
	// keptAnother runs once a commit has kept the image another pull
	// published, before this pull records its metadata on it. Tests remove
	// the image there, as an rmi in another process can.
	keptAnother func(digest string)
}

// PullResult contains the result of a successful image pull
type PullResult struct {
	Digest    string
	Size      int64
	Labels    map[string]string
	Platforms []string
}

// New creates a new OCI client
func New(s *store.Store) *Client {
	return &Client{store: s}
}

// registryTransport pins registry traffic to HTTP/1.1.
//
// Large layers pulled from ghcr over HTTP/2 fail often enough to be a real
// problem, always the same way:
//
//	stream error; stream ID N; PROTOCOL_ERROR; received from peer
//
// It killed a CI boot test twice and a developer's pull of the desktop image,
// each time part-way through a multi-hundred-megabyte layer, and the pull has
// no retry so the whole image is lost. Go's HTTP/2 stack surfaces the peer's
// stream reset as a fatal read error; HTTP/1.1 carries the same bytes without
// multiplexing and does not hit it. The cost is losing request multiplexing,
// which a layer download does not benefit from anyway.
func registryTransport() crane.Option {
	t := remote.DefaultTransport.(*http.Transport).Clone()
	t.ForceAttemptHTTP2 = false
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	return crane.WithTransport(t)
}

// DefaultPlatform is the pull platform when the caller does not ask for
// one: native arm64, the right answer for everything except the Rosetta
// path (an amd64 rootfs translated under an arm64 kernel).
const DefaultPlatform = "linux/arm64"

// Pull fetches an OCI image from a registry and stores it locally,
// selecting the default (native arm64) platform.
func (c *Client) Pull(ctx context.Context, ref string) (*PullResult, error) {
	return c.PullPlatform(ctx, ref, DefaultPlatform)
}

// PullPlatform fetches an OCI image for an explicit platform. The store is
// digest-keyed, so different platform variants of the same tag coexist.
func (c *Client) PullPlatform(ctx context.Context, ref, platformStr string) (*PullResult, error) {
	p, err := imageplatform.Parse(platformStr)
	if err != nil {
		return nil, err
	}
	platform := crane.WithPlatform(&v1.Platform{OS: p.OS, Architecture: p.Architecture, Variant: p.Variant})
	// Fetch the manifest the reference names, then resolve it to the image,
	// rather than going straight to the image with crane.Pull. Same requests,
	// but this way the index in front of a multi-arch image is visible: its
	// digest is what a user pins, and crane.Pull hands back the platform
	// child with no way to ask what it was selected from.
	desc, err := crane.Get(ref, platform, registryTransport(), crane.WithContext(ctx),
		crane.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil && strings.Contains(err.Error(), "error getting credentials") {
		// Docker's credential helper needs an unlocked keychain, which
		// headless sessions (CI runners, ssh) don't have. Public images
		// must not depend on it — retry anonymously.
		log.Debugf("credential store unavailable, retrying pull anonymously: %v", err)
		desc, err = crane.Get(ref, platform, registryTransport(), crane.WithContext(ctx),
			crane.WithAuth(authn.Anonymous))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to pull image %s: %w", ref, err)
	}
	indexDigest := ""
	if desc.MediaType.IsIndex() {
		indexDigest = desc.Digest.String()
	}
	img, err := desc.Image()
	if err != nil {
		return nil, fmt.Errorf("failed to pull image %s: %w", ref, err)
	}

	// Get image digest
	digest, err := img.Digest()
	if err != nil {
		return nil, fmt.Errorf("failed to get image digest: %w", err)
	}

	// Get image config for labels
	config, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("failed to get image config: %w", err)
	}

	// Calculate total size
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("failed to get image layers: %w", err)
	}

	var totalSize int64
	layerDigests := make([]string, 0, len(layers))
	for _, layer := range layers {
		size, err := layer.Size()
		if err == nil {
			totalSize += size
		}
		d, err := layer.Digest()
		if err != nil {
			return nil, fmt.Errorf("failed to read a layer digest: %w", err)
		}
		layerDigests = append(layerDigests, d.String())
	}

	// Extract labels and convert to map
	labels := make(map[string]string)
	if config != nil {
		labels = config.Config.Labels
	}

	// Store image metadata
	digestStr := digest.String()
	metadata := &store.ImageMetadata{
		Ref:         ref,
		Digest:      digestStr,
		PulledAt:    time.Now(),
		Labels:      labels,
		Size:        totalSize,
		Platform:    platformStr,
		IndexDigest: indexDigest,
		Layers:      layerDigests,
	}
	c.keepIndexDigest(metadata)

	// Already have exactly this digest, complete on disk? Then the reference
	// resolved to what we are already holding and there is nothing to fetch.
	// This is what makes --pull=always affordable: it costs a manifest lookup
	// rather than a full re-download and re-unpack of an unchanged image.
	// The metadata is rewritten so PulledAt and Ref track this resolution.
	//
	// Complete is not the same as whole. An image can lose part of its tree
	// after it was published and look no different from here. The entry
	// count the pull recorded is checked, and fewer entries than recorded
	// falls through to a fresh unpack, which displaces the damaged image the
	// way any re-pull would.
	//
	// Unless an instance refers to it. A running one has the rootfs shared
	// into its guest, and displacing the directory would pull the root
	// filesystem out from under it; rmi and prune refuse the same way. The
	// damaged image is served as is, with the way out in the warning.
	//
	// What is published now is what this pull replaces if it unpacks. Read
	// before the check, so the commit can tell it from an image another pull
	// publishes in the meantime: see store.CommitPulledImage.
	replaces := c.store.PublishedImage(digestStr)
	if c.store.ImageComplete(digestStr) {
		damaged := c.store.VerifyImage(digestStr)
		if damaged != nil {
			holders, err := c.imageHeld(digestStr)
			if err != nil {
				return nil, err
			}
			if len(holders) > 0 {
				log.Warnf("image %s is damaged (%v) but instances %s refer to it, so it is kept as is; "+
					"stop them and use `hull rmi --force`, or remove them with `hull rm --force`, then pull again",
					digestStr, damaged, strings.Join(holders, ", "))
				damaged = nil
			} else {
				log.Warnf("image %s will be unpacked again: %v", digestStr, damaged)
			}
		}
		if damaged == nil {
			// Another process may have removed or replaced the image since
			// it was found complete. RefreshImage never recreates it; when it
			// is gone this is an ordinary miss, and the pull unpacks it.
			err := c.store.RefreshImage(digestStr, metadata)
			switch {
			case err == nil:
				log.Debugf("image %s already present, skipping unpack", digestStr)
				return &PullResult{
					Digest:    digestStr,
					Size:      totalSize,
					Labels:    labels,
					Platforms: []string{fmt.Sprintf("%s/%s", config.OS, config.Architecture)},
				}, nil
			case errors.Is(err, store.ErrImageNotFound):
				log.Debugf("image %s was removed while this pull looked at it; unpacking it", digestStr)
			default:
				return nil, fmt.Errorf("failed to refresh image metadata: %w", err)
			}
		}
	}

	// Build the image atomically: unpack into a temp sibling and rename it
	// into place only when complete. Anything interrupted mid-pull must not
	// leave a half-populated directory that later runs mistake for a cached
	// image (metadata used to be written before the layers were unpacked,
	// so an interrupted pull poisoned the store for every subsequent run).
	imagesRoot := filepath.Join(c.store.RootDir(), "images")
	if err := os.MkdirAll(imagesRoot, 0700); err != nil {
		return nil, fmt.Errorf("failed to create images dir: %w", err)
	}
	// Sweep what interrupted pulls left behind, and only that: another pull
	// may be unpacking into its own staging directory right now, or holding
	// the previous image aside while it commits, and holds a lock on it
	// either way. The sweep is best effort; a leftover it could not remove
	// is prune's to report.
	removed, sweepErr := c.store.SweepStaging()
	if len(removed) > 0 {
		log.Debugf("swept %d leftover(s) of interrupted pulls: %v", len(removed), removed)
	}
	if sweepErr != nil {
		log.Debugf("could not sweep every pull leftover: %v", sweepErr)
	}
	// The staging directory is locked for as long as this pull uses it, so
	// a sweep in another process leaves it alone; see store.CreateStaging.
	// The deferred delete runs before the deferred release, so an abandoned
	// pull takes its directory with it while still holding the lock. Once
	// the commit has published the directory the name is no longer this
	// pull's: a second pull of the same digest in this process can have
	// made a fresh one under it, and the delete must not take that.
	tmpDir := filepath.Join(imagesRoot, fmt.Sprintf("%s.tmp-%d", digestStr, os.Getpid()))
	staging, err := store.CreateStaging(tmpDir)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() { _ = staging.Close() }()
	defer func() {
		if !published {
			_ = store.RemoveTree(tmpDir)
		}
	}()

	// The compressed layers go to the store's blob directory first, the
	// missing ones several at a time. The rootfs and the lower image are
	// both built from those files.
	local, err := c.fetchBlobs(ctx, layers)
	if err != nil {
		return nil, fmt.Errorf("failed to download layers: %w", err)
	}
	lowerPath := filepath.Join(tmpDir, LowerRootfsName)
	hasTree, lowerBuilt, err := c.buildTree(local, tmpDir, labels, totalSize)
	if err != nil {
		return nil, err
	}
	if err := storeImageConfig(tmpDir, config); err != nil {
		return nil, fmt.Errorf("failed to store image config: %w", err)
	}
	// Metadata goes into the staging dir so the rename below publishes it
	// together with the rootfs. Writing it afterwards left a window where
	// image.json existed without a rootfs, which is the state that poisons
	// the store permanently.
	if err := store.WriteImageMetadata(tmpDir, metadata); err != nil {
		return nil, fmt.Errorf("failed to write image metadata: %w", err)
	}
	// Stamp the layout version alongside the metadata, so this rootfs is
	// published with the schema it was actually written by.
	if err := store.WriteUnpackSchema(tmpDir); err != nil {
		return nil, fmt.Errorf("failed to stamp the unpack schema: %w", err)
	}
	// A lower is fresh when it is not older than the unpack-schema stamp,
	// which is written after it.
	if lowerBuilt {
		now := time.Now()
		if err := os.Chtimes(lowerPath, now, now); err != nil {
			return nil, fmt.Errorf("failed to date the read-only rootfs image: %w", err)
		}
	}
	// And the size of the tree it was published with, so a later pull can tell
	// whether it is still all there.
	if hasTree {
		if err := store.WriteRootfsEntries(tmpDir); err != nil {
			return nil, fmt.Errorf("failed to record the rootfs entry count: %w", err)
		}
	}

	// An instance may have started on the image while the layers were
	// downloading, so check the holder records again before committing. A run
	// is only visible here once launchVMM records its image digest; earlier
	// bundle preparation and rootfs cloning are not covered, nor is a holder
	// recorded between this check and the swap. Keep the image a recorded
	// holder has and discard this pull's copy with the staging directory.
	holders, err := c.imageHeld(digestStr)
	if err != nil {
		return nil, err
	}
	kept := false
	if len(holders) > 0 {
		// The image on disk is theirs; the metadata only records what this
		// pull resolved, as the early skip above records it. A record can
		// name an image that is not on disk at all, removed with rmi --force
		// or never pulled here: then there is nothing of theirs to keep, and
		// this pull's copy is published.
		err := c.store.RefreshImage(digestStr, metadata)
		switch {
		case err == nil:
			kept = true
			log.Warnf("image %s is in use by instances %s, so the image they have is kept as is; "+
				"stop them and use `hull rmi --force`, or remove them with `hull rm --force`, then pull again",
				digestStr, strings.Join(holders, ", "))
		case !errors.Is(err, store.ErrImageNotFound):
			return nil, fmt.Errorf("failed to refresh image metadata: %w", err)
		}
	}
	if !kept {
		// Publish by swapping directories, under the store lock; see
		// CommitImage for why neither half is optional, and why it takes
		// the staging lock to release it itself.
		published, err = c.store.CommitPulledImage(digestStr, tmpDir, staging, replaces)
		if err != nil {
			return nil, err
		}
		if !published {
			// Another pull published this digest while this one unpacked, and a
			// run may be reading it already. This copy goes with the staging
			// directory; the metadata records what this pull resolved. An rmi
			// can remove that image before the metadata is written, and
			// SaveImage would then recreate images/<digest> holding only
			// image.json.
			log.Debugf("image %s was published by another pull, keeping it", digestStr)
			if c.keptAnother != nil {
				c.keptAnother(digestStr)
			}
			err := c.store.RefreshImage(digestStr, metadata)
			switch {
			case errors.Is(err, store.ErrImageNotFound):
				return nil, fmt.Errorf("image %s was removed while this pull published it, pull it again", digestStr)
			case err != nil:
				return nil, fmt.Errorf("failed to refresh image metadata: %w", err)
			}
		}
	}

	// Get available platforms
	platforms := []string{fmt.Sprintf("%s/%s", config.OS, config.Architecture)}

	return &PullResult{
		Digest:    digestStr,
		Size:      totalSize,
		Labels:    labels,
		Platforms: platforms,
	}, nil
}

// buildTree fills the staging directory dir from the image's layers, and
// reports whether it holds rootfs/ and whether it holds the ext4 image.
//
// It writes both at the same time, or the ext4 image alone when that is all
// the run needs; see lowerOnlyPull.
func (c *Client) buildTree(layers []v1.Layer, dir string, labels map[string]string, totalSize int64) (hasTree, hasLower bool, err error) {
	lowerErr := errSkipLower
	var building chan error
	switch {
	case lowerOnlyPull(labels):
		var line *pullprogress.Line
		if !c.Quiet {
			line = pullprogress.New(os.Stderr)
			line.Draw("pull: building "+LowerRootfsName, true)
		}
		lowerErr = buildLowerOnly(layers, dir)
		if line != nil {
			line.Done("pull: built " + LowerRootfsName)
		}
		if lowerErr == nil {
			return false, true, nil
		}
		if errors.Is(lowerErr, errNeedsRootfs) {
			log.Debugf("unpacking the rootfs as well: %v", lowerErr)
			lowerErr = nil
		}
	case buildsLowerAtPull():
		building = make(chan error, 1)
		go func() {
			_, err := buildLower(layers, filepath.Join(dir, LowerRootfsName), nil)
			building <- err
		}()
	}

	prog := newProgress(c.Quiet, len(layers), totalSize)
	unpackErr := UnpackLayers(layers, filepath.Join(dir, "rootfs"), prog)
	// The caller removes dir after a failure, so the build writing into it
	// has to finish first.
	if building != nil {
		lowerErr = <-building
	}
	if unpackErr != nil {
		return false, false, fmt.Errorf("failed to unpack layers: %w", unpackErr)
	}
	prog.done()
	// A lower that failed to build is left to the first run, which builds it
	// from the rootfs as before.
	if lowerErr != nil && !errors.Is(lowerErr, errSkipLower) {
		log.Warnf("the read-only rootfs image was not built during the pull, the first run builds it: %v", lowerErr)
	}
	return true, lowerErr == nil, nil
}

// imageHeld returns the ids of the instances the image on disk must be kept
// for, which is every live holder, and the stopped ones too when the image
// is complete.
//
// A live instance has the image's rootfs shared into its guest, whatever
// the cache thinks of that image: a rootfs stamped with an older unpack
// schema is a miss here and a perfectly good root filesystem to a guest
// already booted on it, and replacing the directory under that guest is
// not a repair. rmi refuses over the same records, with the same test of
// liveness when the caller wired one in. A stopped instance only expects
// the image back on its next start, so a complete one is kept for it and
// an incomplete one is what this pull replaces for it.
func (c *Client) imageHeld(digest string) ([]string, error) {
	holders, err := c.store.ImageHolders(digest)
	if err != nil {
		return nil, fmt.Errorf("failed to list the instances using image %s: %w", digest, err)
	}
	complete := c.store.ImageComplete(digest)
	var ids []string
	for _, h := range holders {
		if c.instanceLive(h) || complete {
			ids = append(ids, h.ID)
		}
	}
	return ids, nil
}

// instanceLive applies InstanceLive, or the status-only fallback.
func (c *Client) instanceLive(inst *store.InstanceState) bool {
	if c.InstanceLive != nil {
		return c.InstanceLive(inst)
	}
	return inst.Status == "running" || inst.Status == store.StatusStarting
}

// keepIndexDigest carries an index digest already recorded for this image over
// into metadata that has none.
//
// Every pull rewrites image.json in full, and which digests a pull learns
// depends on the reference it was given: pulling the tag of a multi-arch image
// goes through the index and learns its digest, pulling that image again by its
// manifest digest goes straight to the manifest and does not. Without this, the
// second pull erases what the first recorded, and the index digest the user
// pinned stops resolving until some later pull happens to go through the index
// again.
//
// The two digests describe the same bytes, so an older record's index digest
// stays true for a newer one -- as long as both pulls named the same
// repository. A manifest can be pushed to two of them, and an index digest
// carried across would let a pin be answered by a repository that never hosted
// that index, which is what the lookup's repository check exists to prevent.
func (c *Client) keepIndexDigest(metadata *store.ImageMetadata) {
	if metadata.IndexDigest != "" {
		return
	}
	previous, err := c.store.GetImage(metadata.Digest)
	if err != nil {
		// Not having pulled this image before is the ordinary case. Anything
		// else means the stored metadata could not be read, which silently
		// drops the recorded index digest, so say so.
		if !errors.Is(err, store.ErrImageNotFound) {
			log.Debugf("could not read the stored metadata for %s: %v", metadata.Digest, err)
		}
		return
	}
	if !store.SameRepository(previous.Ref, metadata.Ref) {
		return
	}
	metadata.IndexDigest = previous.IndexDigest
}

// ImageExists reports whether an image is cached AND usable. Metadata on its
// own does not count: see store.ImageComplete.
func (c *Client) ImageExists(digest string) bool {
	return c.store.ImageComplete(digest)
}

// storeImageConfig saves the OCI image config for reference
func storeImageConfig(imageDir string, config *v1.ConfigFile) error {
	if config == nil {
		return nil
	}

	configPath := fmt.Sprintf("%s/oci-config.json", imageDir)
	configData, err := json.Marshal(config)
	if err != nil {
		return err
	}

	return os.WriteFile(configPath, configData, 0600)
}
