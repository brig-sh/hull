// Package ext4img builds the two disks a Windows hull VM boots from, in
// pure Go and without unpacking anything onto the host file system.
//
// BuildLower turns the layers of an OCI image into one read-only ext4
// image, the lower layer of the guest's overlay root. FormatUpper writes
// an empty writable ext4 for the per-instance upper. Neither needs a
// tool outside the Go module, and neither touches NTFS beyond the one
// image file it writes, which is the point: the layer tars carry case-
// sensitive names, device nodes, setuid bits, hard links and xattrs that
// NTFS cannot hold.
//
// # Flattening
//
// Flatten reads the layers (uncompressed tars, bottom first, each
// reopenable) and works out the tree their overlay shows. Whiteouts
// (.wh.<name>) and opaque directories (.wh..wh..opq) act on the layers
// below and never on their own layer, and they are never written out. A
// path replaced by a different type drops what was below it. Directories
// come first, parents before children, with the metadata of the highest
// layer that carries them; a directory no layer has an entry for is
// root-owned 0755 with an epoch mtime. Files, symlinks, devices and
// fifos follow in layer and tar order. Hard links are grouped by the tar
// entry that holds the data, so a link whose target name was replaced by
// a higher layer keeps the old content as a file of its own, and the
// remaining names of a group come last as links to the first. Names are
// checked by the rules of archiveName in pkg/ociclient: nothing empty,
// absolute, or leaving the root. All of this is independent of ext4 and
// is what the flatten tests pin.
//
// # tar2ext4
//
// The ext4 writer is github.com/Microsoft/hcsshim/ext4/tar2ext4, fed
// from a pipe that carries the flattened stream. It was checked for what
// hull needs:
//
//   - Ownership, mode bits including setuid, setgid and sticky, mtime
//     with nanoseconds, symlinks (short ones in the inode, long ones in a
//     block), character and block devices, fifos, hard links, and PAX
//     SCHILY.xattr.* records including security.capability all reach the
//     image. The ext4 tests read them back with debugfs.
//   - Output is deterministic: xattrs are sorted, nothing random or
//     clock-based is written, so the same layers give the same bytes on
//     any OS.
//   - The image is as small as its content (a 1 TiB MaximumDiskSize only
//     reserves descriptor blocks), so it is written with ordinary
//     sequential writes and needs no sparse file.
//
// What it limits:
//
//   - The superblock carries the read-only feature flag. The kernel mounts
//     the image read-only, which is what an overlay lower needs, and
//     refuses a read-write mount. The image has no journal and no
//     metadata checksums.
//   - A regular file may be at most 128 GiB, and the image at most the
//     MaximumDiskSize passed in (1 TiB by default, 16 TiB at most).
//   - The writer keeps every inode in memory until Close, so building an
//     image costs memory in proportion to the entry count. maxEntries
//     (4 million, the cap the unpacker uses) bounds it.
//   - Flatten keeps the clean name of every entry and a cut-down header
//     for each directory, not the tar headers. maxMetaBytes (256 MiB)
//     bounds the bytes of names, link targets and directory attributes it
//     holds, over all layers.
//   - A layer may write at most maxLayerBytes (16 GiB) of file content,
//     the sum of the sizes its regular entries declare. A sparse entry
//     declares its expanded size, so the holes count, because they are
//     written as zeros.
//   - A name component longer than 255 bytes, or more extended attributes
//     than fit an inode plus one block, fail the build.
//   - It leaves the padding bits of every inode bitmap clear, which
//     e2fsck reports as "Padding at end of inode bitmap is not set". The
//     kernel never reads them. BuildLower sets them after the writer is
//     done, so e2fsck -fn is clean on the result. The image has no
//     metadata_csum, so no checksum covers the block.
//
// LowerOptions.Capture returns the final contents of named regular files
// (etc/passwd, etc/group, etc/hosts) while the stream goes by, so the
// caller can resolve a user or write /etc/hosts without a rootfs on the
// host. A file over CaptureMax is an error, because a silently missing
// passwd would give the wrong uid.
//
// # The upper
//
// FormatUpper first got a bounded look at github.com/diskfs/go-diskfs
// (v1.9.4), whose ext4 creator would save writing a formatter. Its
// output for a 256 MiB disk was rejected: e2fsck -fn reports "Resize
// inode not valid", the file system has 1 KiB blocks, and the file came
// out 77 MiB allocated for 256 MiB because it writes its inode tables
// out. Passing without patches was the bar, so the formatter is in this
// package.
//
// It writes the layout mke2fs gives a disk of this size, with fewer
// features. Compared with the mke2fs upper of the T2 spike (1 GiB, no
// reserved blocks), dumpe2fs -h shows the same block size, inode size, inodes and inode
// blocks per group, block count, zero reserved blocks, journal inode,
// journal size, half_md4 hash, signed directory hash flag, mount options
// and extra isize. The differences:
//
//   - No resize_inode and no reserved GDT blocks, no flex_bg. The disk is
//     sized once and never grown, and each group keeps its bitmaps and
//     inode table at its own start.
//   - No metadata_csum, metadata_csum_seed or orphan_file. uninit_bg
//     (group descriptor crc16) is used instead, which is what lets
//     untouched groups be left unwritten.
//   - 32-byte group descriptors instead of 64-byte ones (no 64bit), so
//     the size limit is 16 TiB; the limit is checked.
//   - Free blocks come out about 0.3 percent higher, mostly because there
//     are no reserved GDT blocks.
//
// Every group but group 0 and the last has the inode and block uninit
// flags and the inode table zeroed flag, so a 16 GiB upper is a file of
// 16 GiB that occupies 2.2 MiB on APFS and 0.8 MiB on NTFS (the test
// asserts under 64 MiB). On Windows the file is marked sparse before its
// length is set (FSCTL_SET_SPARSE), as NTFS allocates the whole length
// otherwise. A last group too small for its own metadata is left out of
// the file system. The result passes e2fsck -fn at the sizes the tests
// try, and libext2fs (debugfs -w) can allocate inodes and blocks in it,
// including in the uninitialised groups.
//
// UpperOptions carries the UUID, the hash seed and the time stamped on
// the superblock, the root and lost+found; each is random or current when
// left zero and fixed in the tests, which hash a 256 MiB upper built with
// fixed options to compare macOS and Windows byte for byte.
package ext4img
