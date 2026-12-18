package ext4img

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"time"
)

// UpperOptions tunes FormatUpper. The zero value gives a random UUID and
// directory hash seed, the current time, and a journal.
type UpperOptions struct {
	// UUID is the filesystem UUID. All zero means random.
	UUID [16]byte
	// HashSeed seeds directory name hashing. All zero means random.
	HashSeed [16]byte
	// Time stamps the superblock, the root and lost+found inodes and
	// the journal. Zero means now.
	Time time.Time
	// NoJournal leaves the journal out.
	NoJournal bool
}

// Geometry. These are the values mke2fs picks for a disk of this size
// with 4 KiB blocks and the default inode ratio.
const (
	blockSize     = 4096
	blocksPerGrp  = 8 * blockSize
	inodeSize     = 256
	gdSize        = 32
	firstIno      = 11
	lostFoundBlks = 4

	minUpperSize = 16 << 20
	maxUpperSize = int64(1)<<32*blockSize - blockSize

	// Feature flags.
	compatExtAttr  = 0x8
	compatDirIndex = 0x20
	compatJournal  = 0x4
	incompatFType  = 0x2
	incompatExtent = 0x40
	roSparseSuper  = 0x1
	roLargeFile    = 0x2
	roHugeFile     = 0x8
	roGdtCsum      = 0x10
	roDirNlink     = 0x20
	roExtraIsize   = 0x40

	bgInodeUninit = 0x1
	bgBlockUninit = 0x2
	bgInodeZeroed = 0x4

	inodeFlagExtents = 0x80000
)

type upperGeom struct {
	blocks   uint32 // total blocks
	groups   uint32
	ipg      uint32 // inodes per group
	itBlocks uint32 // inode table blocks per group
	gdtBlks  uint32
	journal  uint32 // journal blocks, 0 for none
}

func hasSuper(g uint32) bool {
	if g <= 1 {
		return true
	}
	for _, b := range []uint32{3, 5, 7} {
		n := b
		for n < g {
			n *= b
		}
		if n == g {
			return true
		}
	}
	return false
}

func (u *upperGeom) groupBlocks(g uint32) uint32 {
	if g == u.groups-1 {
		return u.blocks - g*blocksPerGrp
	}
	return blocksPerGrp
}

// overhead is what a group spends on metadata: backups, bitmaps and the
// inode table.
func (u *upperGeom) overhead(g uint32) uint32 {
	n := 2 + u.itBlocks
	if hasSuper(g) {
		n += 1 + u.gdtBlks
	}
	return n
}

func newUpperGeom(size int64, noJournal bool) (upperGeom, error) {
	if size < minUpperSize {
		return upperGeom{}, fmt.Errorf("size %d is below the minimum of %d bytes", size, minUpperSize)
	}
	if size > maxUpperSize {
		return upperGeom{}, fmt.Errorf("size %d is above the maximum of %d bytes", size, maxUpperSize)
	}
	var u upperGeom
	u.blocks = uint32(size / blockSize)
	// The rounding is done in 64 bits: at maxUpperSize the block count is
	// 2^32-1, and adding a group's worth of blocks to it in 32 bits wraps to
	// a handful of groups.
	u.groups = uint32((uint64(u.blocks) + blocksPerGrp - 1) / blocksPerGrp)
	u.gdtBlks = (u.groups*gdSize + blockSize - 1) / blockSize
	u.ipg = 8192
	if u.groups == 1 {
		// One inode per 16 KiB, as mke2fs does for a small disk.
		u.ipg = (u.blocks/4 + 15) &^ 15
		if u.ipg < 128 {
			u.ipg = 128
		}
	}
	u.itBlocks = u.ipg * inodeSize / blockSize
	// A last group too small to hold its own metadata and some data is
	// left out of the filesystem.
	if last := u.groupBlocks(u.groups - 1); u.groups > 1 && last < u.overhead(u.groups-1)+50 {
		u.blocks -= last
		u.groups--
		u.gdtBlks = (u.groups*gdSize + blockSize - 1) / blockSize
	}
	if !noJournal {
		switch {
		case size >= 1<<30:
			u.journal = 8192
		case size >= 128<<20:
			u.journal = 4096
		default:
			u.journal = 1024
		}
	}
	return u, nil
}

func crc16(crc uint16, p []byte) uint16 {
	for _, b := range p {
		crc ^= uint16(b)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = crc>>1 ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

func isZero(b [16]byte) bool { return b == [16]byte{} }

// FormatUpper creates an empty ext4 filesystem of the given size at path
// and returns once it is written. The file must not exist. It is sparse:
// only the metadata that has to be there is written, the rest of the
// inode tables and the data area read as zeros. Groups the kernel has not
// touched yet carry the uninit_bg flags, so the file stays small for any
// size.
//
// The filesystem has 4 KiB blocks, extents, filetype, dir_index,
// sparse_super, large_file, uninit_bg, no reserved blocks, a root
// directory owned by 0:0 with mode 0755, lost+found, and (unless
// disabled) a journal.
func FormatUpper(path string, size int64, opt UpperOptions) (err error) {
	size &^= blockSize - 1
	g, err := newUpperGeom(size, opt.NoJournal)
	if err != nil {
		return err
	}
	if isZero(opt.UUID) {
		if _, err := rand.Read(opt.UUID[:]); err != nil {
			return err
		}
	}
	if isZero(opt.HashSeed) {
		if _, err := rand.Read(opt.HashSeed[:]); err != nil {
			return err
		}
	}
	now := opt.Time
	if now.IsZero() {
		now = time.Now()
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if err := setSparse(f); err != nil {
		return fmt.Errorf("mark %s sparse: %w", path, err)
	}
	if err := f.Truncate(int64(g.blocks) * blockSize); err != nil {
		return err
	}
	img := newUpperImage(g, opt, uint32(now.Unix()))
	if err := img.write(f); err != nil {
		return err
	}
	// Flushed here so the file's allocation is settled when the caller
	// looks at it, and so a crash cannot leave a half-written image
	// behind a name the caller then trusts.
	return f.Sync()
}

type upperImage struct {
	g   upperGeom
	opt UpperOptions
	t   uint32
	// Group 0 layout.
	rootBlk, lfBlk, jBlk, usedEnd uint32
}

func newUpperImage(g upperGeom, opt UpperOptions, t uint32) *upperImage {
	u := &upperImage{g: g, opt: opt, t: t}
	u.rootBlk = g.overhead(0)
	u.lfBlk = u.rootBlk + 1
	u.jBlk = u.lfBlk + lostFoundBlks
	u.usedEnd = u.jBlk + g.journal
	return u
}

type writerAt interface {
	WriteAt(p []byte, off int64) (int, error)
}

func (u *upperImage) write(f writerAt) error {
	g := u.g
	if u.usedEnd > g.groupBlocks(0) {
		return errors.New("filesystem too small for its own metadata")
	}
	put := func(off int64, b []byte) error {
		_, err := f.WriteAt(b, off)
		return err
	}

	// Group descriptors and free counts.
	gds := make([]byte, g.gdtBlks*blockSize)
	var freeBlocks uint32
	for gi := uint32(0); gi < g.groups; gi++ {
		d := gds[gi*gdSize : (gi+1)*gdSize]
		base := gi * blocksPerGrp
		meta := base
		if hasSuper(gi) {
			meta += 1 + g.gdtBlks
		}
		free := g.groupBlocks(gi) - g.overhead(gi)
		flags := uint16(bgInodeUninit | bgInodeZeroed)
		unused := g.ipg
		var dirs uint16
		var freeIno = g.ipg
		if gi == 0 {
			flags = bgInodeZeroed
			free -= u.usedEnd - g.overhead(0)
			unused = g.ipg - firstIno
			freeIno = g.ipg - firstIno
			dirs = 2
		} else if gi != g.groups-1 {
			flags |= bgBlockUninit
		}
		binary.LittleEndian.PutUint32(d[0:], meta)
		binary.LittleEndian.PutUint32(d[4:], meta+1)
		binary.LittleEndian.PutUint32(d[8:], meta+2)
		binary.LittleEndian.PutUint16(d[12:], uint16(free))
		binary.LittleEndian.PutUint16(d[14:], uint16(freeIno))
		binary.LittleEndian.PutUint16(d[16:], dirs)
		binary.LittleEndian.PutUint16(d[18:], flags)
		binary.LittleEndian.PutUint16(d[28:], uint16(unused))
		var gn [4]byte
		binary.LittleEndian.PutUint32(gn[:], gi)
		c := crc16(0xffff, u.opt.UUID[:])
		c = crc16(c, gn[:])
		c = crc16(c, d[:30])
		binary.LittleEndian.PutUint16(d[30:], c)
		freeBlocks += free
	}
	freeInodes := g.groups*g.ipg - firstIno

	sb := u.superblock(freeBlocks, freeInodes)
	// Primary superblock, descriptor table, backups.
	if err := put(1024, sb); err != nil {
		return err
	}
	if err := put(blockSize, gds); err != nil {
		return err
	}
	for gi := uint32(1); gi < g.groups; gi++ {
		if !hasSuper(gi) {
			continue
		}
		bk := append([]byte(nil), sb...)
		binary.LittleEndian.PutUint16(bk[90:], uint16(gi))
		base := int64(gi) * blocksPerGrp * blockSize
		if err := put(base, bk); err != nil {
			return err
		}
		if err := put(base+blockSize, gds); err != nil {
			return err
		}
	}

	// Group 0 bitmaps.
	var bb, ib [blockSize]byte
	for i := uint32(0); i < u.usedEnd; i++ {
		bb[i/8] |= 1 << (i % 8)
	}
	for i := g.groupBlocks(0); i < blocksPerGrp; i++ {
		bb[i/8] |= 1 << (i % 8)
	}
	for i := uint32(0); i < firstIno; i++ {
		ib[i/8] |= 1 << (i % 8)
	}
	for i := g.ipg; i < blockSize*8; i++ {
		ib[i/8] |= 1 << (i % 8)
	}
	meta0 := int64(1 + g.gdtBlks)
	if err := put(meta0*blockSize, bb[:]); err != nil {
		return err
	}
	if err := put((meta0+1)*blockSize, ib[:]); err != nil {
		return err
	}

	// The last group, if it is not the first, is written out: it is
	// partial, so the bits for blocks past the end of the disk must be
	// in a bitmap on disk.
	if last := g.groups - 1; last > 0 {
		var lb [blockSize]byte
		for i := uint32(0); i < g.overhead(last); i++ {
			lb[i/8] |= 1 << (i % 8)
		}
		for i := g.groupBlocks(last); i < blocksPerGrp; i++ {
			lb[i/8] |= 1 << (i % 8)
		}
		m := int64(last)*blocksPerGrp + 0
		if hasSuper(last) {
			m += int64(1 + g.gdtBlks)
		}
		if err := put(m*blockSize, lb[:]); err != nil {
			return err
		}
	}

	// Inodes 1 to 11: root, the journal, lost+found.
	table := make([]byte, firstIno*inodeSize)
	inode := func(n int) []byte { return table[(n-1)*inodeSize : n*inodeSize] }
	extInode(inode(2), 0o40755, 3, blockSize, 1, u.rootBlk, 1, u.t)
	extInode(inode(firstIno), 0o40700, 2, lostFoundBlks*blockSize, lostFoundBlks, u.lfBlk, lostFoundBlks, u.t)
	if g.journal > 0 {
		extInode(inode(8), 0o100600, 1, int64(g.journal)*blockSize, g.journal, u.jBlk, g.journal, u.t)
	}
	if err := put(int64(meta0+2)*blockSize, table); err != nil {
		return err
	}

	// Directories.
	root := make([]byte, blockSize)
	dirent(root[0:], 2, 12, ".", 2)
	dirent(root[12:], 2, 12, "..", 2)
	dirent(root[24:], firstIno, blockSize-24, "lost+found", 2)
	if err := put(int64(u.rootBlk)*blockSize, root); err != nil {
		return err
	}
	for i := uint32(0); i < lostFoundBlks; i++ {
		b := make([]byte, blockSize)
		if i == 0 {
			dirent(b[0:], firstIno, 12, ".", 2)
			dirent(b[12:], 2, blockSize-12, "..", 2)
		} else {
			dirent(b[0:], 0, blockSize, "", 0)
		}
		if err := put(int64(u.lfBlk+i)*blockSize, b); err != nil {
			return err
		}
	}

	// Journal superblock; the rest of the journal reads as zeros.
	if g.journal > 0 {
		j := make([]byte, 1024)
		be := binary.BigEndian
		be.PutUint32(j[0:], 0xC03B3998)
		be.PutUint32(j[4:], 4) // version 2 superblock
		be.PutUint32(j[12:], blockSize)
		be.PutUint32(j[16:], g.journal)
		be.PutUint32(j[20:], 1) // first log block
		be.PutUint32(j[24:], 1) // sequence
		copy(j[48:], u.opt.UUID[:])
		if err := put(int64(u.jBlk)*blockSize, j); err != nil {
			return err
		}
	}
	return nil
}

// dirent writes one ext4_dir_entry_2 at the start of b.
func dirent(b []byte, ino uint32, recLen int, name string, ftype byte) {
	binary.LittleEndian.PutUint32(b[0:], ino)
	binary.LittleEndian.PutUint16(b[4:], uint16(recLen))
	b[6] = byte(len(name))
	b[7] = ftype
	copy(b[8:], name)
}

// extInode fills one 256-byte inode that maps `length` blocks starting at
// `start` with a single extent.
func extInode(b []byte, mode uint16, links uint16, size int64, blocks, start, length uint32, t uint32) {
	le := binary.LittleEndian
	le.PutUint16(b[0:], mode)
	le.PutUint32(b[4:], uint32(size))
	le.PutUint32(b[8:], t)
	le.PutUint32(b[12:], t)
	le.PutUint32(b[16:], t)
	le.PutUint16(b[26:], links)
	le.PutUint32(b[28:], blocks*blockSize/512)
	le.PutUint32(b[32:], inodeFlagExtents)
	// Extent header in i_block, then the one extent.
	le.PutUint16(b[40:], 0xF30A)
	le.PutUint16(b[42:], 1)
	le.PutUint16(b[44:], 4)
	le.PutUint32(b[52:], 0)
	le.PutUint16(b[56:], uint16(length))
	le.PutUint32(b[60:], start)
	le.PutUint32(b[108:], uint32(size>>32))
	le.PutUint16(b[128:], 32) // extra isize
	le.PutUint32(b[144:], t)  // crtime
}

func (u *upperImage) superblock(freeBlocks, freeInodes uint32) []byte {
	g := u.g
	b := make([]byte, 1024)
	le := binary.LittleEndian
	le.PutUint32(b[0:], g.groups*g.ipg)
	le.PutUint32(b[4:], g.blocks)
	le.PutUint32(b[12:], freeBlocks)
	le.PutUint32(b[16:], freeInodes)
	le.PutUint32(b[24:], 2) // log block size
	le.PutUint32(b[28:], 2) // log cluster size
	le.PutUint32(b[32:], blocksPerGrp)
	le.PutUint32(b[36:], blocksPerGrp)
	le.PutUint32(b[40:], g.ipg)
	le.PutUint32(b[48:], u.t) // write time
	le.PutUint16(b[54:], 0xffff)
	le.PutUint16(b[56:], 0xEF53)
	le.PutUint16(b[58:], 1) // clean
	le.PutUint16(b[60:], 1) // continue on errors
	le.PutUint32(b[64:], u.t)
	le.PutUint32(b[76:], 1) // dynamic revision
	le.PutUint32(b[84:], firstIno)
	le.PutUint16(b[88:], inodeSize)
	compat := uint32(compatExtAttr | compatDirIndex)
	if g.journal > 0 {
		compat |= compatJournal
	}
	le.PutUint32(b[92:], compat)
	le.PutUint32(b[96:], incompatFType|incompatExtent)
	le.PutUint32(b[100:], roSparseSuper|roLargeFile|roHugeFile|roGdtCsum|roDirNlink|roExtraIsize)
	copy(b[104:], u.opt.UUID[:])
	if g.journal > 0 {
		le.PutUint32(b[224:], 8)
	}
	copy(b[236:], u.opt.HashSeed[:])
	b[252] = 1 // half_md4
	if g.journal > 0 {
		b[253] = 1 // journal inode blocks are backed up below
		// s_jnl_blocks: a copy of the journal inode's i_block, then the
		// high and low halves of its size.
		ino := make([]byte, inodeSize)
		extInode(ino, 0o100600, 1, int64(g.journal)*blockSize, g.journal, u.jBlk, g.journal, u.t)
		copy(b[256+12:], ino[40:100])
		le.PutUint32(b[256+12+60:], uint32(int64(g.journal)*blockSize>>32))
		le.PutUint32(b[256+12+64:], uint32(int64(g.journal)*blockSize))
	}
	le.PutUint32(b[256:], 0xC) // user_xattr, acl
	le.PutUint32(b[264:], u.t) // mkfs time
	le.PutUint16(b[348:], 32)
	le.PutUint16(b[350:], 32)
	le.PutUint32(b[352:], 1) // signed directory hash
	return b
}
