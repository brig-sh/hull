package ext4img

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
)

const (
	// defaultMaxDiskSize is what the lower is sized for. tar2ext4
	// reserves group descriptor blocks for it (32 bytes per 128 MiB);
	// the image itself is only as large as its contents.
	defaultMaxDiskSize = int64(1) << 40
	// defaultCaptureMax bounds one captured file. It is held in memory
	// whole, so it has a bound, but a directory-backed /etc/group or
	// /etc/passwd of an image built for a large site runs to megabytes, and
	// a pull must not fail on one.
	defaultCaptureMax = int64(16) << 20
)

// LowerOptions tunes BuildLower. The zero value is usable.
type LowerOptions struct {
	// MaxDiskSize is the largest image the writer reserves metadata
	// for. Zero means 1 TiB.
	MaxDiskSize int64
	// Capture lists guest paths (etc/passwd, /etc/group) whose final
	// contents are returned in LowerInfo.Captured when they are regular
	// files, including when they are hard links to one.
	Capture []string
	// CaptureMax is the size above which a captured file is an error.
	// Zero means 16 MiB.
	CaptureMax int64
}

// LowerInfo describes the image BuildLower wrote.
type LowerInfo struct {
	// Entries is the number of tar entries fed to the writer:
	// directories, files and extra hard-link names.
	Entries int
	// ImageSize is the length of the image in bytes.
	ImageSize int64
	// Captured maps each requested path (cleaned, no leading slash) that
	// is a regular file in the merged tree to its contents.
	Captured map[string][]byte
	// NotCaptured lists the requested paths (cleaned, sorted) that the
	// merged tree has but Captured does not: a symlink, a path under a
	// symlinked directory, or anything else that is not a regular file. A
	// path in neither is not in the image.
	NotCaptured []string
}

// BuildLower writes a read-only ext4 image of the merged layers to w.
// The layers are uncompressed tars, bottom first.
//
// w must be empty. The image is produced by the hcsshim tar2ext4 writer
// from the stream Flatten defines, so no whiteout reaches the image: the
// result is meant to be the single lower layer of an overlay.
func BuildLower(w io.ReadWriteSeeker, layers []Layer, opt LowerOptions) (LowerInfo, error) {
	var info LowerInfo
	flat, err := Flatten(layers)
	if err != nil {
		return info, err
	}
	capSet := map[string]bool{}
	for _, c := range opt.Capture {
		clean, err := archiveName(strings.TrimPrefix(c, "/"))
		if err != nil {
			return info, fmt.Errorf("capture %q: %w", c, err)
		}
		capSet[clean] = true
	}
	capMax := opt.CaptureMax
	if capMax <= 0 {
		capMax = defaultCaptureMax
	}
	maxDisk := opt.MaxDiskSize
	if maxDisk <= 0 {
		maxDisk = defaultMaxDiskSize
	}
	info.Captured = map[string][]byte{}

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- writeTar(pw, flat, capSet, capMax, info.Captured)
	}()
	convErr := tar2ext4.ConvertTarToExt4(pr, w, tar2ext4.MaximumDiskSize(maxDisk))
	if convErr != nil {
		pr.CloseWithError(convErr)
	} else {
		// The converter stops at the end-of-archive marker. Drain so
		// the producer never blocks on a reader that has gone.
		_, _ = io.Copy(io.Discard, pr)
		_ = pr.Close()
	}
	prodErr := <-done
	if prodErr != nil && !errors.Is(prodErr, io.ErrClosedPipe) {
		return info, prodErr
	}
	if convErr != nil {
		return info, fmt.Errorf("ext4 writer: %w", convErr)
	}
	if err := padInodeBitmaps(w); err != nil {
		return info, fmt.Errorf("ext4 writer: %w", err)
	}
	size, err := w.Seek(0, io.SeekEnd)
	if err != nil {
		return info, err
	}
	for name := range capSet {
		if _, ok := info.Captured[name]; !ok && flat.has(name) {
			info.NotCaptured = append(info.NotCaptured, name)
		}
	}
	sort.Strings(info.NotCaptured)
	info.Entries = flat.Len()
	info.ImageSize = size
	return info, nil
}

// writeTar feeds the flattened entries to pw as one tar stream and
// closes it with the outcome.
func writeTar(pw *io.PipeWriter, flat *Flat, capSet map[string]bool, capMax int64, captured map[string][]byte) (err error) {
	defer func() { pw.CloseWithError(err) }()
	tw := tar.NewWriter(pw)
	for e, ierr := range flat.All() {
		if ierr != nil {
			return ierr
		}
		data := e.Data
		if e.Header.Typeflag == tar.TypeReg && len(capSet) > 0 {
			var want []string
			for _, n := range append([]string{e.Header.Name}, e.Aliases...) {
				if capSet[n] {
					want = append(want, n)
				}
			}
			if len(want) > 0 {
				b, rerr := io.ReadAll(io.LimitReader(data, capMax+1))
				if rerr != nil {
					return fmt.Errorf("%s: %w", e.Header.Name, rerr)
				}
				if int64(len(b)) > capMax {
					return fmt.Errorf("%s: larger than the capture limit of %d bytes", e.Header.Name, capMax)
				}
				for _, n := range want {
					captured[n] = b
				}
				data = bytes.NewReader(b)
			}
		}
		if err := tw.WriteHeader(e.Header); err != nil {
			return fmt.Errorf("%s: %w", e.Header.Name, err)
		}
		if data != nil {
			n, err := io.Copy(tw, data)
			if err != nil {
				return fmt.Errorf("%s: %w", e.Header.Name, err)
			}
			if n != e.Header.Size {
				return fmt.Errorf("%s: read %d bytes, header says %d", e.Header.Name, n, e.Header.Size)
			}
		}
	}
	return tw.Close()
}

// padInodeBitmaps sets the bits past the last inode of each group in the
// inode bitmap block. tar2ext4 leaves them clear, which e2fsck reports as
// "Padding at end of inode bitmap is not set"; the kernel never looks at
// them. The image has no metadata checksums, so nothing else covers the
// block.
func padInodeBitmaps(w io.ReadWriteSeeker) error {
	// The reader takes the superblock at 1024 bytes from where w is.
	if _, err := w.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sb, err := tar2ext4.ReadExt4SuperBlockReadSeeker(w)
	if err != nil {
		return err
	}
	const blockSize = 4096
	if sb.LogBlockSize != 2 || sb.InodesPerGroup == 0 || sb.InodesPerGroup%8 != 0 {
		return fmt.Errorf("unexpected geometry: log block size %d, %d inodes per group", sb.LogBlockSize, sb.InodesPerGroup)
	}
	groups := sb.InodesCount / sb.InodesPerGroup
	gdt := make([]byte, groups*32)
	if _, err := w.Seek(blockSize, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.ReadFull(w, gdt); err != nil {
		return err
	}
	var blk [blockSize]byte
	for g := uint32(0); g < groups; g++ {
		bitmap := int64(binary.LittleEndian.Uint32(gdt[g*32+4:])) * blockSize
		if _, err := w.Seek(bitmap, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.ReadFull(w, blk[:]); err != nil {
			return err
		}
		for i := sb.InodesPerGroup / 8; i < blockSize; i++ {
			blk[i] = 0xff
		}
		if _, err := w.Seek(bitmap, io.SeekStart); err != nil {
			return err
		}
		if _, err := w.Write(blk[:]); err != nil {
			return err
		}
	}
	return nil
}
