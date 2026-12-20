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
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/pkg/archive"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/sirupsen/logrus"
)

var log = logrus.WithField("subsystem", "ociclient")

// UnpackLayers extracts all OCI image layers to the rootfs directory. p may be
// nil, in which case nothing is reported.
func UnpackLayers(layers []v1.Layer, rootfsDir string, p *Progress) error {
	// Create rootfs directory
	if err := os.MkdirAll(rootfsDir, 0755); err != nil {
		return fmt.Errorf("failed to create rootfs directory: %w", err)
	}

	// Apply each layer in order
	for i, layer := range layers {
		p.startLayer(i + 1)
		if err := unpackLayerWithRetry(layer, rootfsDir, i, p); err != nil {
			return fmt.Errorf("failed to unpack layer %d: %w", i, err)
		}
	}

	return nil
}

// layerAttempts is how many times a single layer is re-fetched before the pull
// gives up.
const layerAttempts = 4

// unpackLayerWithRetry re-fetches a layer whose stream broke part-way through.
//
// Layers arrive as one long-lived HTTP stream, and the big ones are exposed:
// the desktop image has a single 552MB layer, and losing its stream at any
// point discarded the entire ~0.7GB pull with no way to resume. Re-applying a
// layer over its own partial extraction is safe -- tar overwrites what it
// already wrote -- so a retry costs bandwidth, not correctness.
//
// Only transport failures are retried. A permission problem fails the same way
// every time, and retrying it just hides the real error. Truncation is the
// ambiguous case: a cut-short download and a malformed archive both surface as
// io.ErrUnexpectedEOF and cannot be told apart here, so those are retried and
// then reported -- costing one wasted fetch on genuinely bad content.
func unpackLayerWithRetry(layer v1.Layer, rootfsDir string, index int, p *Progress) error {
	var err error
	for attempt := 1; attempt <= layerAttempts; attempt++ {
		err = unpackLayer(layer, rootfsDir, index, p)
		if err == nil {
			return nil
		}
		if !isTransientTransportErr(err) || attempt == layerAttempts {
			return err
		}
		backoff := time.Duration(attempt) * time.Second
		log.Warnf("layer %d: %v; retrying in %s (attempt %d/%d)",
			index, err, backoff, attempt+1, layerAttempts)
		p.retryLayer()
		time.Sleep(backoff)
	}
	return err
}

// isTransientTransportErr reports whether an error is a stream or connection
// failure worth retrying rather than a problem with the content itself.
func isTransientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	for _, sub := range []string{
		"PROTOCOL_ERROR",
		"stream error",
		"unexpected EOF",
		"connection reset",
		"broken pipe",
		"INTERNAL_ERROR",
		"http2:",
		"TLS handshake timeout",
		"i/o timeout",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// errLayerBomb is what a capped reader hands back once a layer has produced
// more than the budget. It exists as a value rather than a message so the
// classification below can tell it apart from everything else with errors.Is
// -- a bomb must never be mistaken for the expected chown refusal and quietly
// carried on from.
var errLayerBomb = errors.New("layer exceeds the decompression limit")

// cappedReader stops a stream once it has produced more than limit bytes.
//
// It is what bounds containerd's archive.Apply, which has no limit of its own
// and is the pass that actually runs first: an adversarial layer measured
// 1,048,576 bytes on disk against a 16-byte budget before the manual
// extractor's own cap was ever reached, because that cap only governs the
// second pass. Truncating the stream mid-entry is fine here precisely because
// tripping the cap fails the whole pull -- the half-written rootfs is thrown
// away, never handed to a guest.
//
// tripped is read after archive.Apply returns rather than relying on the
// returned error: containerd is free to wrap, replace or swallow a read error
// on its way out, and the fact that we cut the stream is ours to remember.
type cappedReader struct {
	r       io.Reader
	limit   int64
	n       int64
	tripped bool
}

func (c *cappedReader) Read(b []byte) (int, error) {
	if c.tripped {
		return 0, errLayerBomb
	}
	n, err := c.r.Read(b)
	c.n += int64(n)
	if c.n > c.limit {
		c.tripped = true
		return n, errLayerBomb
	}
	return n, err
}

// refuseUnroutedTypes drops the tar entry types containerd's pass must never
// be allowed to create.
//
// The hard link is the one that matters. containerd resolves a link target's
// parent through fs.RootPath but leaves the base component alone on purpose --
// "Allow hardlink to the softlink, not the real one" -- which is right on
// Linux, where link(2) does not dereference. On darwin link(2) follows the
// symlink, so a layer that plants a symlink to a host file and then hard-links
// through it gets a name inside the rootfs that IS the host file's inode.
// containerd then applies the header to it: lchown, the PAX xattrs, lchmod,
// chtimes. That is an arbitrary chmod -- setuid included -- on any file the
// user owns, and the pull reports success.
//
// os.Root cannot see this. It guards path resolution, and a hard link is not a
// resolution; every containment fix in this file sits downstream of the pass
// that already did the work. The evasion is that we resolve a link source
// lexically (path.Clean) while containerd resolves it for real, so the Lstat
// guard below inspects a different file than the one containerd linked.
//
// Filtering costs nothing: our own extractor handles hard links (with a copy
// fallback) and refuses FIFOs and device nodes, so containerd contributes
// nothing here that we do not do ourselves, more carefully. FIFOs are included
// because mkfifo needs no privilege and one left at a path we later read --
// /etc/passwd, urunc.json, a kernel -- blocks in open(2) forever, which no
// amount of path containment prevents.
func refuseUnroutedTypes(h *tar.Header) (bool, error) {
	switch h.Typeflag {
	case tar.TypeLink, tar.TypeFifo, tar.TypeChar, tar.TypeBlock:
		return false, nil
	}
	return true, nil
}

// unpackLayer extracts a single OCI layer to the rootfs directory.
//
// containerd's archive.Apply runs first. It chowns as it extracts, so it fails
// with "operation not permitted" on root-owned entries when we are not root,
// which on macOS is the normal case -- but it does apply everything up to that
// point, and dropping it in favour of the manual extractor alone broke
// checkpoint/restore in e2e. Whatever it contributes is load-bearing, so it
// stays until that is understood -- but it stays filtered.
func unpackLayer(layer v1.Layer, rootfsDir string, index int, p *Progress) error {
	rc, err := uncompressedLayer(layer)
	if err != nil {
		return fmt.Errorf("failed to get layer content: %w", err)
	}
	defer func() { _ = rc.Close() }()
	// Counting here covers both the network fetch and the extraction: the
	// reader is lazy, so bytes only move as we consume them.
	//
	// The cap wraps the counter rather than the other way round so that the
	// bytes reported are the bytes we actually let through.
	capped := &cappedReader{r: &progressReader{r: rc, p: p}, limit: layerByteCap}
	var src io.Reader = capped

	log.Debugf("Unpacking layer %d to %s", index, rootfsDir)

	ctx := context.Background()
	// Whether the filter dropped an entry, which only the manual pass applies.
	var refused bool
	_, err = archive.Apply(ctx, rootfsDir, src, archive.WithFilter(func(h *tar.Header) (bool, error) {
		keep, ferr := refuseUnroutedTypes(h)
		if !keep {
			refused = true
		}
		return keep, ferr
	}))

	// Checked before the taxonomy below, and on its own terms: a bomb that
	// happens to surface through a chown failure must not be classified as the
	// expected permission error and carried on from.
	if capped.tripped {
		return fmt.Errorf("layer expands past the %d byte limit: %w", layerByteCap, errLayerBomb)
	}

	// Permission errors are expected as a non-root user; finish with the
	// manual extractor, which skips chown. The test is on the error value:
	// matching the string "operation not permitted" also swallowed containerd's
	// own containment refusals and every other EPERM, discarding the error
	// entirely rather than reporting it. containerd wraps the failing os.Lchown
	// with %w, so errors.Is reaches the syscall errno.
	//
	// The substring backstop that used to sit alongside these is gone. It read
	// the formatted message, and containerd puts the failing entry's name in
	// nearly every error it returns -- so an image shipping a file literally
	// named "operation not permitted" made any containerd failure, including
	// its own containment refusals, classify as the expected EPERM and be
	// discarded. The image chose whether we noticed. errors.Is is the whole
	// test now: containerd wraps the failing os.Lchown with %w, so it reaches
	// the syscall errno, and an EPERM formatted with %v somewhere in a
	// dependency now fails the pull loudly rather than passing quietly.
	permissionErr := err != nil &&
		(errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EPERM))
	if err != nil && !permissionErr {
		return fmt.Errorf("failed to apply layer: %w", err)
	}
	if permissionErr {
		log.Debugf("layer %d: archive.Apply stopped on a permission error, "+
			"continuing with the manual extractor: %v", index, err)
	}

	// The manual pass is not only a fallback. It is the one that holds the tar
	// header, so it is the only place the image's ownership can be recorded --
	// see recordGuestAttr -- and on macOS nothing else can express it. It
	// therefore runs even when archive.Apply got all the way through, rather
	// than only when it tripped over a chown it was never going to be allowed
	// to make.
	//
	// Elsewhere, a complete apply still leaves out the hard links the filter
	// dropped. A Linux pull as root never trips over a chown, and neither does
	// a layer whose only entries were filtered, so the links would be lost.
	// The manual pass then applies only the filtered entries. Re-extracting
	// the files would replace what archive.Apply chowned with files owned by
	// whoever ran hull.
	var only func(*tar.Header) bool
	if !permissionErr && !recordsOwnership {
		if !refused {
			log.Debugf("Layer %d unpacked successfully", index)
			return nil
		}
		only = func(h *tar.Header) bool {
			keep, _ := refuseUnroutedTypes(h)
			return !keep
		}
	}

	rc2, rerr := uncompressedLayer(layer)
	if rerr != nil {
		return fmt.Errorf("failed to reopen layer: %w", rerr)
	}
	defer func() { _ = rc2.Close() }()

	// Only count the bytes once: on the permission path this is the extraction
	// the caller is watching, but when it follows a successful apply the layer
	// has already been reported in full and counting it twice would take the
	// progress past 100%.
	var second io.Reader = rc2
	if permissionErr {
		second = &progressReader{r: rc2, p: p}
	}
	if err := extractTar(second, rootfsDir, only); err != nil {
		return fmt.Errorf("failed to extract layer with fallback: %w", err)
	}

	log.Debugf("Layer %d unpacked successfully (manual pass)", index)
	return nil
}

// resolveImageUser resolves an OCI image config User string ("name",
// "uid", "name:group", "uid:gid", and mixtures) against the extracted
// rootfs's /etc/passwd and /etc/group. It returns the numeric ids and the
// user's home directory ("" when unknown).
func resolveImageUser(rootfsDir, spec string) (uint32, uint32, string, error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")

	var uid, gid uint32
	home := ""

	if n, err := strconv.ParseUint(userPart, 10, 32); err == nil {
		uid = uint32(n)
		gid = uint32(n)
		// Best effort: pick up gid/home when the uid has a passwd entry.
		if fields := passwdLookup(rootfsDir, 2, userPart); fields != nil {
			if g, gerr := strconv.ParseUint(fields[3], 10, 32); gerr == nil {
				gid = uint32(g)
			}
			home = fields[5]
		}
	} else {
		fields := passwdLookup(rootfsDir, 0, userPart)
		if fields == nil {
			return 0, 0, "", fmt.Errorf("user %q not found in image /etc/passwd", userPart)
		}
		u, uerr := strconv.ParseUint(fields[2], 10, 32)
		g, gerr := strconv.ParseUint(fields[3], 10, 32)
		if uerr != nil || gerr != nil {
			return 0, 0, "", fmt.Errorf("malformed passwd entry for %q", userPart)
		}
		uid, gid = uint32(u), uint32(g)
		home = fields[5]
	}

	if hasGroup {
		if n, err := strconv.ParseUint(groupPart, 10, 32); err == nil {
			gid = uint32(n)
		} else {
			fields := fileLookup(rootfsDir, "etc/group", 0, groupPart, 4)
			if fields == nil {
				return 0, 0, "", fmt.Errorf("group %q not found in image /etc/group", groupPart)
			}
			g, gerr := strconv.ParseUint(fields[2], 10, 32)
			if gerr != nil {
				return 0, 0, "", fmt.Errorf("malformed group entry for %q", groupPart)
			}
			gid = uint32(g)
		}
	}

	return uid, gid, home, nil
}

// passwdLookup returns the fields of the /etc/passwd line whose field
// `keyIdx` equals `key`, or nil.
func passwdLookup(rootfsDir string, keyIdx int, key string) []string {
	return fileLookup(rootfsDir, "etc/passwd", keyIdx, key, 7)
}

// fileLookup scans a colon-separated database inside the image rootfs for a
// line whose field `keyIdx` equals `key` and has at least minFields fields.
//
// Read through an os.Root, like every other reader of unpacked image content.
// This one was a plain os.ReadFile on a joined path, which is the whole escape:
// the image plants etc/passwd as a symlink to a host file, and field 6 of
// whatever that file happens to contain lands in the OCI spec's HOME= and is
// handed to the guest. The user part is image-controlled too, so the image
// chooses both the file and the line.
//
// The regular-file check is separate from containment and not covered by it. A
// FIFO here is opened, not resolved, so os.Root admits it and the read blocks
// forever; refusing anything that is not a regular file is what actually stops
// that.
func fileLookup(rootfsDir, rel string, keyIdx int, key string, minFields int) []string {
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	if fi, lerr := root.Lstat(rel); lerr != nil || !fi.Mode().IsRegular() {
		if lerr == nil {
			log.Debugf("ociclient: refusing to read %s: not a regular file (%v)", rel, fi.Mode().Type())
		}
		return nil
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) >= minFields && fields[keyIdx] == key {
			return fields
		}
	}
	return nil
}

const dirModeMask = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// errDirModeRestore marks a failure to put a widened directory's mode back.
// The operation has run by then and may well have succeeded, so a caller that
// falls back to something else on error has to tell the two apart.
var errDirModeRestore = errors.New("failed to restore directory mode")

// withWritableDir temporarily adds owner write and search (0300) to a
// directory that lacks either (such as 0555, 0500, 0644 or 0444) when op hits
// a permission error. Write alone is not enough: unlinking or creating an
// entry also resolves the name through the directory, which a 0644 or 0444
// directory refuses. On macOS, ownership alone does not bypass directory
// write bits for unprivileged processes (including directory setxattr), and
// going through root keeps chmod contained within the rootfs.
func withWritableDir(root *os.Root, dir string, op func() error) (err error) {
	err = op()
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if dir == "" || dir == "." {
		return err
	}
	fi, statErr := root.Stat(dir)
	if statErr != nil || !fi.IsDir() {
		return err
	}
	restore := fi.Mode() & dirModeMask
	if restore&0o300 == 0o300 {
		return err
	}
	if chErr := root.Chmod(dir, restore|0o300); chErr != nil {
		return err
	}
	defer func() {
		if chErr := root.Chmod(dir, restore); chErr != nil {
			err = errors.Join(err, fmt.Errorf("%w %s: %w", errDirModeRestore, dir, chErr))
		}
	}()
	return op()
}

// openInWritableDir runs open under withWritableDir and returns either a file
// or an error, never both. The retried open can succeed and the restore still
// fail; the file is closed then rather than handed to a caller that only
// looks at the error.
func openInWritableDir(root *os.Root, dir string, open func() (*os.File, error)) (*os.File, error) {
	var file *os.File
	err := withWritableDir(root, dir, func() error {
		var oErr error
		file, oErr = open()
		return oErr
	})
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return nil, err
	}
	return file, nil
}

// removeAllInRoot deletes name inside root without following or chmodding
// symlinks, preserving the surviving parent directory's mode bits.
func removeAllInRoot(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return withWritableDir(root, filepath.Dir(name), func() error {
		if rerr := relaxDirsForRemovalInRoot(root, name); rerr != nil {
			return rerr
		}
		rmErr := root.RemoveAll(name)
		if os.IsNotExist(rmErr) {
			return nil
		}
		return rmErr
	})
}

func relaxDirsForRemovalInRoot(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !fi.Mode().IsDir() {
		return nil
	}
	mode := fi.Mode() & dirModeMask
	if mode|0o700 != mode {
		if err := root.Chmod(name, mode|0o700); err != nil {
			return err
		}
	}
	d, err := root.Open(name)
	if err != nil {
		return err
	}
	children, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := relaxDirsForRemovalInRoot(root, filepath.Join(name, child)); err != nil {
			return err
		}
	}
	return nil
}

func mkdirAllInRoot(root *os.Root, dir string, perm os.FileMode) error {
	err := root.MkdirAll(dir, perm)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	var cur string
	for _, part := range strings.Split(filepath.Clean(dir), string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		parent := cur
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := withWritableDir(root, parent, func() error {
			fi, sErr := root.Stat(cur)
			if sErr == nil {
				if !fi.IsDir() {
					return &os.PathError{Op: "mkdir", Path: cur, Err: syscall.ENOTDIR}
				}
				return nil
			}
			if !os.IsNotExist(sErr) {
				return sErr
			}
			return root.Mkdir(cur, perm)
		}); err != nil {
			return err
		}
	}
	return nil
}

// removeForReplace deletes a path so it can be rewritten, coping with the
// read-only modes that appear inside container layers. Deleting a file depends
// on the parent directory being writable, not the file, so a read-only parent
// is relaxed first, and put straight back afterwards.
//
// The restore is not optional, for the same reason createForWrite restores:
// nothing else is guaranteed to. applyDirModes only corrects a directory some
// later layer re-states, so an image whose 0500 /usr/lib is widened here and
// never mentioned again ships that widening into the guest rootfs as 0700 --
// a permission the image never asked for, on the one rootfs whose modes the
// guest reads straight through. Restoring the full mode rather than the
// permission bits alone also keeps setuid, setgid and the sticky bit: widening
// a 1777 /tmp and writing back only 0777 would leave every user able to delete
// every other user's files there.
//
// Both the removal and the relaxing go through root, so a layer cannot point
// either of them at a host file by planting a symlink first.
func removeForReplace(root *os.Root, name string) error {
	return withWritableDir(root, filepath.Dir(name), func() error {
		err := root.Remove(name)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

// archiveName turns a tar entry name into a path relative to the rootfs root,
// rejecting the names that are trying to leave it.
//
// This is the cheap first gate, not the containment check. An entry naming an
// absolute path or ".." is malformed by any reading of the OCI spec and costs
// nothing to refuse before the kernel is involved -- but a name alone can
// never establish containment, because the dangerous case is a name that looks
// perfectly ordinary until you resolve it through a symlink the same archive
// planted a few entries earlier. What actually holds the extraction inside the
// rootfs is the os.Root in extractTarIgnoreChown.
func archiveName(name string) (string, error) {
	if name == "" {
		return "", errors.New("empty entry name")
	}
	if path.IsAbs(name) {
		return "", errors.New("absolute path")
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("path leaves the rootfs")
	}
	return filepath.FromSlash(clean), nil
}

// Bounds on what one layer is allowed to expand into, so that a decompression
// bomb fails the pull instead of filling the disk (gosec G110: the io.Copy
// below has no other limit on it, and neither the tar size field nor the
// compressed layer size is anything but a claim by the image).
//
// Both passes are bounded, and they count different things. The manual
// extractor below counts the bytes it writes into files. The archive.Apply
// pass that runs before it -- see cappedReader -- counts bytes off the
// uncompressed stream, headers included, because that is all it can see from
// outside containerd. The stream is the larger of the two, so a layer that is
// within the cap by one measure is within it by the other; what matters is
// that neither pass is unbounded. It used to be that only the second one was,
// which is the same as none of them: on darwin archive.Apply always runs and
// always runs first.
//
// The numbers are deliberately far above anything a real image reaches. The
// largest single layer this repo has had to unpack is the desktop image's
// 552MB one (see unpackLayerWithRetry); an ubuntu-based agent rootfs is a few
// GB across a few hundred thousand files. 16GiB and 4M entries leave better
// than an order of magnitude of headroom on both, while still bounding what a
// hostile layer can do to the host before anyone notices.
const (
	maxLayerBytes   int64 = 16 << 30
	maxLayerEntries       = 4_000_000
)

// The extractor reads the caps through these rather than the constants
// directly, only so that a test can shrink them to a size it can actually
// reach. Nothing at run time assigns to them.
var (
	layerByteCap  = maxLayerBytes
	layerEntryCap = maxLayerEntries
)

// extractTarIgnoreChown extracts a tar archive, ignoring chown errors (for macOS compatibility)
//
// Every path it touches is resolved through an os.Root opened on rootfsDir
// rather than joined onto rootfsDir by hand. Joining and then checking the
// result lexically proves nothing: filepath.Join folds ".." away before the
// check sees it, and no check on a name can see the symlinks. Two ordinary
// looking entries -- "escape" as a symlink to /somewhere, then "escape/pwned"
// as a regular file -- are enough to make os.Create, os.MkdirAll and
// os.RemoveAll write, truncate and delete host files as whoever ran hull,
// with the pull still reporting success. os.Root re-resolves each component
// with the root as its ceiling and refuses to cross it, which holds whether
// the link came from this layer or from the archive.Apply pass that ran
// before it.
//
// A refused entry fails the whole pull. Skipping it and carrying on would
// leave a rootfs that is missing exactly the files an attacker chose, and say
// nothing about it.
func extractTarIgnoreChown(r io.Reader, rootfsDir string) error {
	return extractTar(r, rootfsDir, nil)
}

// extractTar is extractTarIgnoreChown limited to the entries only accepts, or
// every entry when only is nil.
func extractTar(r io.Reader, rootfsDir string, only func(*tar.Header) bool) error {
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return fmt.Errorf("failed to open rootfs %s: %w", rootfsDir, err)
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(r)
	var (
		totalBytes int64
		entries    int
		// The mode each directory entry asked for, applied once the layer is
		// through rather than as the entry is read: see applyDirModes.
		dirModes = map[string]int64{}
		// The directories this layer has made sure of, so a directory with
		// many files is created once. An entry that can turn a directory
		// into something else empties it: see forgetDirs.
		ensured = map[string]bool{}
	)
	ensureDir := func(dir string) error {
		if ensured[dir] {
			return nil
		}
		if err := mkdirAllInRoot(root, dir, 0755); err != nil {
			return err
		}
		for d := dir; d != "." && d != string(os.PathSeparator) && !ensured[d]; d = filepath.Dir(d) {
			ensured[d] = true
		}
		return nil
	}
	// forgetDirs is called before an entry that removes or links a path. It
	// may replace a directory this layer made sure of, and every entry after
	// it then checks again.
	forgetDirs := func() { clear(ensured) }

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read tar entry: %w", err)
		}

		entries++
		if entries > layerEntryCap {
			return fmt.Errorf("layer has more than %d entries: refusing to extract %s",
				layerEntryCap, header.Name)
		}
		if only != nil && !only(header) {
			continue
		}

		// The entry's path relative to the rootfs root. Every os.Root call
		// below takes this; nothing below joins a path onto rootfsDir in
		// order to operate on it.
		name, err := archiveName(header.Name)
		if err != nil {
			return fmt.Errorf("refusing tar entry %q: %w", header.Name, err)
		}
		if name == "." {
			// The archive's own root entry ("./"), which is the rootfs we
			// already have.
			continue
		}

		// What the entry is at, on the host. Only recordGuestAttr and
		// chmodPOSIX use it, because setting an xattr on a symlink has no
		// path-free form on macOS. It is safe to re-resolve because it is
		// only ever used after the matching os.Root call on the same name has
		// already succeeded, and that call resolving without escaping is the
		// kernel saying this name lands inside the rootfs.
		target := filepath.Join(rootfsDir, name)

		// OCI whiteouts mark deletions from lower layers and must be
		// applied, not materialized: a ".wh.<name>" entry deletes
		// <name>, and a ".wh..wh..opq" entry empties the directory it
		// appears in (the layer then re-populates it).
		if base := filepath.Base(name); strings.HasPrefix(base, ".wh.") {
			forgetDirs()
			dir := filepath.Dir(name)
			if base == ".wh..wh..opq" {
				names, rerr := rootDirNames(root, dir)
				if rerr != nil {
					return fmt.Errorf("failed to apply opaque whiteout in %s: %w", dir, rerr)
				}
				for _, n := range names {
					if err := removeAllInRoot(root, filepath.Join(dir, n)); err != nil {
						return fmt.Errorf("failed to apply opaque whiteout in %s: %w", dir, err)
					}
				}
			} else {
				// What is left after the prefix has to name something. A bare
				// ".wh." trims to "" and ".wh..." trims to "..", both of which
				// filepath.Join folds into the containing directory -- so the
				// entry would delete the directory it sits in, or that
				// directory's parent, instead of a file. Contained by root
				// either way, but a whiteout is a delete and a delete of the
				// wrong thing is not something to do quietly.
				trimmed := strings.TrimPrefix(base, ".wh.")
				if trimmed == "" || trimmed == "." || trimmed == ".." {
					return fmt.Errorf("refusing whiteout entry %q: names no target", header.Name)
				}
				victim := filepath.Join(dir, trimmed)
				if err := removeAllInRoot(root, victim); err != nil {
					return fmt.Errorf("failed to apply whiteout for %s: %w", victim, err)
				}
			}
			continue
		}

		// Create parent directories. root.MkdirAll is happy for a component to
		// already be a symlink to a directory inside the rootfs -- images rely
		// on that, /lib -> /usr/lib being the obvious one -- and refuses only
		// when following it would leave, which is where a layer that planted
		// its own "escape" link stops. The entry is named in the error either
		// way: what comes back from the kernel there is a bare "file exists",
		// which says nothing about which entry asked or why it was refused.
		if parent := filepath.Dir(name); parent != "." {
			if err := ensureDir(parent); err != nil {
				return fmt.Errorf("failed to create parent directory %s for %s: %w",
					parent, header.Name, err)
			}
		}

		// What the entry is in the image, which the host filesystem cannot
		// hold: an unprivileged unpack cannot chown to root, so every path
		// below lands owned by whoever ran hull. Recorded per entry, right
		// where the tar header is still in hand.
		keepAttr := func(symlink bool) {
			record := func() error {
				return recordGuestAttr(target, uint32(header.Mode),
					uint32(header.Uid), uint32(header.Gid), symlink)
			}
			var err error
			if header.Typeflag == tar.TypeDir {
				err = withWritableDir(root, name, record)
			} else {
				err = record()
			}
			if err != nil {
				log.Debugf("could not record image ownership for %s: %v", target, err)
			}
		}

		switch header.Typeflag {
		case tar.TypeDir:
			// Created traversable and writable regardless of what the image
			// asked for; the real mode goes on at the end of the layer.
			//
			// Regular files were being chmodded and directories were not, so
			// every directory in every image landed 0755: /tmp came out
			// without its sticky bit and world-write, which breaks most of the
			// tooling an agent image ships, and /root came out 0755 instead of
			// 0700. hvi reads the mode back from the xattr recorded below,
			// which is why this went unnoticed until vz and qemu -- which
			// report the host mode straight through -- were the backends in
			// use.
			if err := ensureDir(name); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", name, err)
			}
			dirModes[name] = header.Mode
			keepAttr(false)

		case tar.TypeReg:
			// Drop any existing file first, as the symlink and hardlink cases
			// below already do. A later layer routinely replaces a file an
			// earlier one wrote read-only (/usr/lib/udev/hwdb.bin is one), and
			// macOS enforces the mode bits against the owner too, so opening
			// it for write fails with EACCES and loses the whole pull.
			//
			// Most entries name nothing yet, and an exclusive create is then
			// one walk where removing and creating are two. Anything already
			// there, or a parent that refuses the create, takes the full path.
			file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
			if err != nil {
				forgetDirs()
				if err := removeForReplace(root, name); err != nil {
					return fmt.Errorf("failed to replace file %s: %w", name, err)
				}
				file, err = createForWrite(root, name)
				if err != nil {
					return fmt.Errorf("failed to create file %s: %w", name, err)
				}
			}

			// Bounded rather than a straight io.Copy: see layerByteCap. The
			// reader is given one byte more than the budget so that going
			// over it is visible here rather than as a silent truncation.
			remaining := layerByteCap - totalBytes
			written, err := io.Copy(file, io.LimitReader(tr, remaining+1))
			totalBytes += written
			if err == nil && written > remaining {
				// Wrapping errLayerBomb, same as the cap on the first pass, so
				// that a caller asking "was this a decompression bomb?" gets
				// the same answer whichever pass caught it.
				err = fmt.Errorf("layer expands past the %d byte limit: %w",
					layerByteCap, errLayerBomb)
			}
			if err != nil {
				_ = file.Close()
				return fmt.Errorf("failed to write file %s: %w", name, err)
			}

			_ = file.Close()
			// Before the chmod, not after: setxattr needs write permission on
			// the file, and an image is full of files that do not have it --
			// /etc/sudoers is 0440, and sudo refuses to run when it cannot see
			// it as root-owned. Recording first means the mode the image asked
			// for, setuid bit included, is already stored by the time the file
			// stops being writable.
			keepAttr(false)

			// Set file permissions
			if err := chmodPOSIX(target, header.Mode); err != nil {
				log.Warnf("failed to chmod %s: %v", target, err)
			}

		case tar.TypeSymlink:
			// Create symlink.
			//
			// Linkname is deliberately not checked, and root.Symlink does not
			// check it either: images are full of absolute links -- /lib ->
			// /usr/lib, every /etc/alternatives entry -- and refusing those
			// would refuse most real images. Creating a link is not following
			// one. The containment is on the other side: any later entry that
			// tries to walk through this link is resolved by root, and stops
			// at the rootfs boundary whatever the link says.
			forgetDirs()
			if err := removeAllInRoot(root, name); err != nil {
				return fmt.Errorf("failed to remove existing symlink %s: %w", name, err)
			}
			if err := withWritableDir(root, filepath.Dir(name), func() error {
				return root.Symlink(header.Linkname, name)
			}); err != nil {
				return fmt.Errorf("failed to create symlink %s -> %s: %w", name, header.Linkname, err)
			}
			keepAttr(true)

		case tar.TypeLink:
			// Hard link to a file extracted earlier in this rootfs.
			// Fall back to copying the content when linking fails
			// (silently skipping would lose the file entirely).
			//
			// Linkname gets the same treatment as the entry's own name, and
			// root.Link resolves it inside the rootfs. "/etc/shadow" here
			// would hand the guest the host's copy, with no symlink left
			// behind to notice.
			//
			// That is not enough on its own, though, and the reason is that a
			// hard link is *not* dereferenced when it is made. os.Root.Link
			// says so itself: "If oldname is a symbolic link, Link creates new
			// link to oldname and not its target." Two entries are all it
			// takes -- a symlink "ln" -> "/etc/shadow", then a hard link
			// "stolen" -> "ln" -- and root.Link returns nil while "stolen"
			// comes out a second symlink to the host path, from a name no
			// lexical check had any reason to object to.
			// root.ReadFile("ln") refuses the very same name, so the two
			// sibling operations disagreed about what the rootfs contains.
			// Lstat through root closes that: it reports the link itself
			// rather than what it points at, and a hard link to a symlink is
			// vanishingly rare in a real image, so refusing it costs nothing.
			forgetDirs()
			source, err := archiveName(header.Linkname)
			if err != nil {
				return fmt.Errorf("refusing hard link %s -> %q: %w", name, header.Linkname, err)
			}
			if fi, lerr := root.Lstat(source); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing hard link %s -> %s: source is a symlink", name, source)
			}
			if err := removeAllInRoot(root, name); err != nil {
				return fmt.Errorf("failed to remove existing file %s: %w", name, err)
			}
			if err := withWritableDir(root, filepath.Dir(name), func() error {
				return root.Link(source, name)
			}); err != nil {
				if errors.Is(err, errDirModeRestore) {
					// The link may well be in place, and the copy below
					// would then truncate and rewrite the inode it shares.
					return fmt.Errorf("failed to hard link %s -> %s: %w", name, source, err)
				}
				data, rerr := root.ReadFile(source)
				if rerr != nil {
					if os.IsNotExist(rerr) {
						// A name the archive references but never carried.
						// That file is already lost; warning is all there is
						// to do about it.
						log.Warnf("failed to hard link %s -> %s: %v", name, source, err)
						continue
					}
					// Anything else -- a source root refused to resolve, most
					// of all -- is a refusal, and refusals fail the pull.
					return fmt.Errorf("failed to hard link %s -> %s: %w", name, source, rerr)
				}
				// Written permissively so the record below can be made, then
				// restricted -- same ordering, and for the same reason, as
				// the regular-file case above.
				if werr := withWritableDir(root, filepath.Dir(name), func() error {
					return root.WriteFile(name, data, 0o644)
				}); werr != nil {
					return fmt.Errorf("failed to copy hard link target %s: %w", name, werr)
				}
				keepAttr(false)
				if cerr := chmodPOSIX(target, header.Mode); cerr != nil {
					log.Warnf("failed to chmod %s: %v", target, cerr)
				}
				continue
			}
			// A hard link shares its inode with the entry it points at, and an
			// xattr belongs to the inode rather than to the name, so the
			// source's record already covers this name. Re-stating it would
			// only fail on the modes that made the ordering above necessary.

		default:
			// Other types (devices, fifos, etc.) are not supported
			log.Debugf("Skipping unsupported tar entry type %v: %s", header.Typeflag, header.Name)
		}
	}

	applyDirModes(root, dirModes)
	return nil
}

// applyDirModes puts the image's own mode on every directory the layer
// carried, once the layer is finished.
//
// It cannot be done as the entry is read. A directory has to stay writable and
// traversable while the entries underneath it are still being extracted, and
// an image is full of directories that are neither: /var/spool/cron/crontabs
// is 01730, /etc/ssl/private is 0700, and creating a file in a directory the
// same layer just made unwritable would lose the file.
//
// Deepest first, so tightening a directory can never make the one below it
// unreachable: the path to a child is resolved through its parents, and a
// parent that has just lost its execute bit would refuse the walk.
//
// root.Chmod rather than the chmodPOSIX used for regular files, because this
// runs long after the entry was read and a later entry in the same layer is
// free to have replaced the name with a symlink pointing at the host. A file
// is chmodded in the same breath as it is created, so there is no such window
// there; here there is, and only os.Root closes it. os.FileMode carries
// setuid, setgid and sticky as high bits, so the conversion has to go through
// posixFileMode -- handing it a raw 01777 would set neither the sticky bit nor
// anything else recognisable.
func applyDirModes(root *os.Root, modes map[string]int64) {
	names := make([]string, 0, len(modes))
	for name := range modes {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		di := strings.Count(names[i], string(os.PathSeparator))
		dj := strings.Count(names[j], string(os.PathSeparator))
		if di != dj {
			return di > dj
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		if err := root.Chmod(name, posixFileMode(modes[name])); err != nil {
			// Not fatal: the directory is there with the content in it, and a
			// filesystem that will not take the mode (or an entry a later one
			// replaced) costs the guest a permission bit, not the pull.
			log.Warnf("failed to chmod directory %s: %v", name, err)
		}
	}
}

// posixFileMode converts a tar header's raw POSIX mode into the os.FileMode
// that os.Chmod expects, which keeps setuid, setgid and sticky in high bits of
// its own (os.ModeSticky is 1<<24) rather than at 04000/02000/01000. Handing
// os.FileMode a raw 01777 loses all three -- the same trap chmodPOSIX
// documents from the other direction.
func posixFileMode(mode int64) os.FileMode {
	m := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		m |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= os.ModeSticky
	}
	return m
}

// createForWrite creates a file through root, widening the containing
// directory for exactly as long as it takes when the directory's own mode does
// not allow it.
//
// Directories only started carrying their image mode when applyDirModes went
// in, and that made this reachable: a base layer that ships /sys or
// /usr/lib/foo at 0555 followed by a later layer writing into it used to work
// because every directory was 0755. The old mode goes straight back on, so the
// widening is not visible in the result and does not depend on the later layer
// re-stating the directory.
func createForWrite(root *os.Root, name string) (*os.File, error) {
	return openInWritableDir(root, filepath.Dir(name), func() (*os.File, error) {
		return root.Create(name)
	})
}

// rootDirNames lists a directory's entries through root, which os.ReadDir
// cannot do: it takes a path, and an opaque whiteout naming a directory the
// layer symlinked out of the rootfs would have it enumerate -- and then the
// caller delete -- whatever is on the host at the other end.
//
// A directory that is not there yet is not an error. A whiteout is free to
// name something no lower layer created, and there is then nothing to remove.
func rootDirNames(root *os.Root, dir string) ([]string, error) {
	d, err := root.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return d.Readdirnames(-1)
}

// chmodPOSIX applies a tar header's mode, setuid bit and all.
//
// os.Chmod does not: it takes an os.FileMode, which carries setuid, setgid and
// sticky as high bits (os.ModeSetuid is 1<<23) rather than at their POSIX
// values. Converting a header's raw 04755 with os.FileMode(...) therefore
// yields a mode whose 04000 sits in a bit position Go ignores, and the file
// quietly comes out 0755.
//
// Nothing noticed while hvi was the only backend that mattered -- it reads the
// mode from the record beside the file, not from the file. vz reports the host
// mode straight through, so there the missing bit is the difference between
// sudo working and "must be owned by uid 0 and have the setuid bit set".
func chmodPOSIX(target string, mode int64) error {
	// Permission bits plus setuid/setgid/sticky, which is everything a tar
	// header carries and all that chmod accepts.
	return syscall.Chmod(target, uint32(mode&0o7777))
}
