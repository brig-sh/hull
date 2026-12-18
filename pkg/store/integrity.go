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

package store

import (
	"errors"
	"sort"
)

// ErrImageDamaged says a cached image is not what its pull published.
var ErrImageDamaged = errors.New("image is damaged")

// VerifyImage checks a cached image against what its pull recorded, and
// returns an error wrapping ErrImageDamaged when the rootfs has lost entries
// since.
//
// ImageComplete says the pieces are there; this says the tree is still the
// size it was published at. An image can lose entries after publication and
// look no different from here: a sweep's RemoveAll that was still running
// through the staging directory when the rename published it, or anything
// else that deletes under images/. Every later lookup found such an image
// complete and reused it, and `hull rmi` was the only way out. The pull path
// checks this before deciding a digest it already holds needs no unpack, so
// one `hull pull` repairs it instead.
//
// What the count cannot tell is a tree that was already short when it was
// counted: it is taken after the last layer is unpacked, so an unpack that
// lost entries along the way records the tree it ended up with. That is the
// sweep race, and the sweep is what was fixed; this is the check for what
// happens to an image afterwards.
//
// Only a lower count is damage. Losing part of the tree is the one failure
// this exists for, and it can only take entries away; an entry added beside
// the image's own -- a .DS_Store from a Finder window, say -- is not that,
// and re-unpacking a whole image over it would be the wrong answer.
//
// An image that recorded no count cannot be checked and passes: it was
// published by a hull from before the count existed, and refusing it would
// re-unpack every image in every existing store.
//
// The walk runs without the store lock, since it is on the `--pull=always`
// path and every other process's instance records go through that lock; a
// walk of twenty thousand entries with it held would stall a `hull ps` next
// door. What the lock is for is a commit of the same digest in another
// process: its swap happens under the lock, and a walk that saw the swap
// half-way would read a whole image as damaged, or not find the rootfs at
// all. So a shortfall, and a walk that failed, are confirmed under the lock,
// by reading the count and walking again; only what holds with nothing
// swapping is the answer.
func (s *Store) VerifyImage(digest string) error {
	if err := ValidateImageDigest(digest); err != nil {
		return err
	}
	imageDir := s.ImageDir(digest)
	short, err := s.rootfsShort(imageDir)
	if err == nil && short == nil {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()
	short, err = s.rootfsShort(imageDir)
	if err != nil {
		return err
	}
	return short
}

// ImageHolders returns the records of the instances that name the digest,
// running or stopped, sorted by id.
//
// This is what `hull rmi` and `hull prune` refuse to remove an image over,
// and what a pull that would displace an image has to check first: a live
// instance shares the image's rootfs with its guest, and a stopped one
// expects it back on the next start. Replacing the directory under either
// is not a repair. Which records are live is the caller's to decide: a
// record's status alone is not it, since a death after the pid write
// leaves one at "running" for good, and the check that tells a VMM from a
// recycled pid lives with the commands.
func (s *Store) ImageHolders(digest string) ([]*InstanceState, error) {
	instances, err := s.ListInstances()
	if err != nil {
		return nil, err
	}
	var holders []*InstanceState
	for _, inst := range instances {
		if inst.ImageDigest == digest {
			holders = append(holders, inst)
		}
	}
	sort.Slice(holders, func(i, j int) bool { return holders[i].ID < holders[j].ID })
	return holders, nil
}
