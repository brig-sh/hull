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

//go:build darwin || windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/brig-sh/hull/internal/bootassets"
)

// verifyContainerBootAssets checks the kernel and initrd this run is about to
// boot against the provenance record beside them.
//
// It takes paths, not a decision about where they came from, and that is the
// point. The content check used to live inside bootassets.Ensure, which runs
// only when hull resolves the assets itself -- and the caller that boots most
// of these sandboxes does not let it. brig finds the kernel in the same shared
// asset directory with its own stat-and-non-zero-size check and passes hull the
// result in the bootKernel/bootInitrd annotations, which it does for six of its
// eight shipped profiles. So the verification was in the tree, was tested, and
// never executed for the path real users take: the annotations were set, the
// Ensure branch was skipped, and the kernel went to the VMM unhashed.
//
// Hanging it off the files instead means there is no branch to miss. Every
// container boot has a kernel path by the time it reaches here, whoever chose
// it, and a future resolver -- another runtime, a new flag, a cache -- is
// covered without anyone remembering this exists. When hull did resolve the
// assets itself the files are hashed twice; that costs a sha256 over a file
// already in the page cache, which is a price worth paying for a check that
// cannot be routed around.
//
// A kernel with no record beside it is not refused. HULL_BOOT_ASSETS pointing
// at somebody's own build is a supported way to work and there is nothing to
// compare it against, so it is reported and allowed. A record that disagrees
// with the bytes, or one that does not cover them, stops the run.

// verifyStagedBootAsset checks a staged copy against the record beside the
// original, and decides what an absent record means.
//
// The policy differs by where the original lives, which is the distinction the
// old warn-and-boot missed. A file in hull's OWN asset directory got there
// through Fetch, which writes a record; if the record is gone, something
// removed it, and `rm provenance.json` was a one-unlink downgrade that worked
// in every mode including HULL_VERIFY=require. A file the operator pointed at
// with --boot-kernel is theirs, and hull has never claimed to vouch for it.
func verifyStagedBootAsset(storeDir, original, staged string) error {
	err := bootassets.VerifyStagedCopy(original, staged)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, bootassets.ErrNoProvenance):
		// An absent record is ambiguous, and the first version of this refused
		// outright for anything inside hull's own asset directory. That broke a
		// real boot within the hour: assets fetched before the record existed
		// -- or by brig's Linux fetcher, which still writes none -- have no
		// record through no fault of anyone, and ErrNoProvenance's own comment
		// says as much: "a cache written by an older hull is a migration, not
		// an attack". Refusing it was overriding that decision without doing
		// the migration.
		//
		// So the refusal is tied to the mode instead, which is what the finding
		// was actually about: HULL_VERIFY=require was referenced in exactly one
		// place, inside Fetch, and never covered a boot at all. Now it does.
		// Under the default it warns, and names the fix.
		inOurs, dirErr := underBootAssetDir(storeDir, original)
		if bootassets.VerifyModeFromEnv() == bootassets.VerifyRequire {
			return fmt.Errorf("refusing to boot %s: %s=require and it has no provenance "+
				"record beside it, so nothing vouches for its contents. Run "+
				"`hull assets pull --force` to fetch and record them again",
				original, bootassets.VerifyModeEnv)
		}
		if dirErr == nil && inOurs {
			log.Warnf("%s is in hull's own boot-asset directory but has no provenance "+
				"record beside it, so nothing vouches for its contents. Fetch writes one; "+
				"`hull assets pull --force` will record them. Booting as given "+
				"(%s=require refuses instead)", original, bootassets.VerifyModeEnv)
			return nil
		}
		log.Warnf("%s has no provenance record beside it, so nothing vouches for its "+
			"contents; it is being booted as given", original)
		return nil
	default:
		return fmt.Errorf("refusing to boot this kernel: %w", err)
	}
}

// underBootAssetDir reports whether a path is inside the directory hull fetches
// boot assets into.
func underBootAssetDir(storeDir, path string) (bool, error) {
	assetDir, err := bootassets.Dir(storeDir)
	if err != nil {
		return false, err
	}
	absAsset, err := filepath.Abs(assetDir)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(absAsset, path)
	if err != nil {
		return false, err
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}

// The names hull's own copies of the host-supplied boot assets take inside
// the instance directory. They are fixed, and deliberately not derived from
// anything an image says: a destination assembled from image content would
// put the attacker back on the other side of the path hull is trying to own.
// They differ from the names of the image's own boot files, so a run that
// stages both an image kernel and a host kernel cannot collide on one file.
const (
	stagedHostKernelName = "boot-kernel"
	stagedHostInitrdName = "boot-initrd"
)

// maxBootFileBytes bounds a staged kernel or initrd.
//
// 2 GiB is far past anything real -- the guest kernels hull ships are tens of
// megabytes -- and the number only has to be small enough that an image cannot
// use the staging copy to fill the host's disk once per run. The image's own
// layer cap does not help here: it is 16 GiB and it is per layer, while this
// copy happens again for every instance and every supervisor restart.
const maxBootFileBytes = 2 << 30

// errStageBootFile marks a failure to put the copy in place, as opposed to a
// failure to resolve the name. The callers that treat an absent or unusable
// image file as "no initrd, share the rootfs directory instead" must not
// silently take that branch because the disk filled up.
var errStageBootFile = errors.New("failed to stage the image's boot file")

// stageHostBootFile copies a host boot asset into the instance directory and
// returns the copy's path.
//
// The image-nominated path has done this since round 4, for a reason its own
// comment states: "a path is re-resolved by whoever opens it next". The HOST
// path -- the kernel and initrd hull fetched into its shared asset directory --
// did not, and that is the more exposed of the two. It was hashed against the
// provenance record here and then handed to the VMM as the same path string,
// with the whole of rootfs preparation in between; for a block rootfs that is
// an mke2fs over a multi-gigabyte tree. Anything that can write in the asset
// directory -- which is precisely the capability the record exists to defend
// against, and which brig's own fetcher creates 0755 -- could replace the file
// in that window and the VMM would boot the replacement.
//
// The copy is bounded and refuses anything that is not a regular file, for the
// same reasons as stageImageBootFile, and the destination is opened
// O_EXCL|O_NOFOLLOW so it cannot be redirected either.
func stageHostBootFile(hostPath, instanceDir, staged string) (string, error) {
	src, err := os.OpenFile(hostPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("%w %q: %w", errStageBootFile, hostPath, err)
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return "", fmt.Errorf("%w %q: %w", errStageBootFile, hostPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w %q: it is not a regular file (%s)",
			errStageBootFile, hostPath, info.Mode().Type())
	}

	dest := filepath.Join(instanceDir, staged)
	dst, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollow, 0o600)
	if err != nil {
		return "", fmt.Errorf("%w %q to %s: %w", errStageBootFile, hostPath, dest, err)
	}
	n, err := io.Copy(dst, io.LimitReader(src, maxBootFileBytes+1))
	if err == nil && n > maxBootFileBytes {
		err = fmt.Errorf("it is larger than the %d byte limit for a boot file", maxBootFileBytes)
	}
	if err != nil {
		_ = dst.Close()
		_ = os.Remove(dest)
		return "", fmt.Errorf("%w %q to %s: %w", errStageBootFile, hostPath, dest, err)
	}
	if err := dst.Close(); err != nil {
		return "", fmt.Errorf("%w %q to %s: %w", errStageBootFile, hostPath, dest, err)
	}
	return dest, nil
}
