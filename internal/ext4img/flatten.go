package ext4img

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"iter"
	"path"
	"sort"
	"strings"
	"time"
)

// Layer opens one uncompressed layer tar. It is called once for the
// scan that decides what survives and once more for every layer that
// contributes content, so each call must return a fresh stream over the
// same bytes.
type Layer = func() (io.ReadCloser, error)

// maxEntries bounds the tar entries read across all layers. It matches
// the cap the unpacker in pkg/ociclient puts on a single layer.
const maxEntries = 4_000_000

// maxLayerBytes bounds the content one layer may write, which is the sum of
// the sizes its regular entries declare. It matches the cap on the
// decompressed stream of a layer in pkg/ociclient. The two differ for a
// sparse entry: the stream carries only its data, and reading it returns
// every hole as zeros, so the stream cap alone does not bound what is
// written.
const maxLayerBytes int64 = 16 << 30

// maxMetaBytes bounds the bytes Flatten holds for names, link targets and
// directory attributes, summed over every entry of every layer. The layers
// are read once for their headers and the result is kept for the build, so
// without it a layer of entries with very long names could use as much
// memory as the stream is long.
const maxMetaBytes int64 = 256 << 20

// limits are the bounds Flatten enforces. The tests lower them.
type limits struct {
	entries    int
	layerBytes int64
	metaBytes  int64
}

var defaultLimits = limits{entries: maxEntries, layerBytes: maxLayerBytes, metaBytes: maxMetaBytes}

const (
	whiteoutPrefix = ".wh."
	whiteoutMeta   = ".wh..wh."
	opaqueMarker   = ".wh..wh..opq"
	xattrPrefix    = "SCHILY.xattr."
)

// Entry is one element of the flattened tree.
type Entry struct {
	// Header names the entry. Name is a clean relative path with no
	// trailing slash, "." for the root directory. Only the fields an
	// ext4 writer uses are set: type, mode (permission, setuid, setgid
	// and sticky bits only), owner, size, link name, device numbers,
	// mtime and the SCHILY.xattr.* PAX records. For a hard link the type
	// is tar.TypeLink and Linkname names the entry that holds the data.
	Header *tar.Header
	// Data holds the content of a regular file. It is valid until the
	// iterator advances. Nil for everything else.
	Data io.Reader
	// Aliases lists the names that follow as hard links to this entry,
	// in the order they follow.
	Aliases []string
}

// Flat is the result of the scan over all layers: what the merged tree
// holds, ready to be streamed.
type Flat struct {
	layers  []Layer
	lim     limits
	dirs    []flatDir
	sources []*source // in (layer, tar index) order, only live ones
	count   int
	root    *node
}

type flatDir struct {
	name string
	hdr  *tar.Header // nil for a directory no layer carries an entry for
}

// source is one tar entry of one layer that is part of the merged tree.
// More than one name can point at it, as hard links do.
type source struct {
	layer int
	idx   int
	names []string
}

type node struct {
	typ    byte
	hdr    *tar.Header // directories only
	src    *source     // everything else
	target string      // symlinks only: the link target as the layer gave it
	kids   map[string]*node
}

func newDir(h *tar.Header) *node {
	return &node{typ: tar.TypeDir, hdr: h, kids: map[string]*node{}}
}

// Len is the number of entries All yields.
func (f *Flat) Len() int { return f.count }

// archiveName cleans a tar entry name. The rules are those of
// pkg/ociclient: no empty names, no absolute paths, nothing that leaves
// the root. "." is the root itself.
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
	return clean, nil
}

func splitName(clean string) []string {
	if clean == "." {
		return nil
	}
	return strings.Split(clean, "/")
}

// layerEntry is what Flatten keeps of one tar entry while it places the
// layer: the clean path, the clean link target of a hard link, the target of
// a symlink as written, and the type. Only a directory keeps a header, cut
// down to the fields fsHeader reads.
type layerEntry struct {
	idx    int
	name   string
	link   string
	target string
	hdr    *tar.Header
	typ    byte
}

func (it layerEntry) parts() []string { return splitName(it.name) }

// dirHeader copies the fields of h that fsHeader reads, and only the
// extended attributes among its PAX records, so a directory entry does not
// keep the rest of its extended header alive. It returns the copy and the
// bytes of strings it holds.
func dirHeader(h *tar.Header) (*tar.Header, int64) {
	out := &tar.Header{
		Typeflag: h.Typeflag,
		Mode:     h.Mode,
		Uid:      h.Uid,
		Gid:      h.Gid,
		ModTime:  h.ModTime,
	}
	var held int64
	for k, v := range h.PAXRecords {
		if strings.HasPrefix(k, xattrPrefix) {
			if out.PAXRecords == nil {
				out.PAXRecords = map[string]string{}
			}
			out.PAXRecords[k] = v
			held += int64(len(k) + len(v))
		}
	}
	return out, held
}

// Flatten reads the layers, bottom first, and works out the tree an
// overlay of them shows: whiteouts and opaque directories applied,
// replaced paths dropped, hard links grouped by the entry that holds the
// data. It reads every layer once for the headers. The content is read
// by All.
func Flatten(layers []Layer) (*Flat, error) {
	return flatten(layers, defaultLimits)
}

func flatten(layers []Layer, lim limits) (*Flat, error) {
	root := newDir(nil)
	f := &Flat{layers: layers, lim: lim}
	var all []*source
	total := 0
	var meta int64
	for li, open := range layers {
		items, err := readLayer(open, lim, &total, &meta)
		if err != nil {
			return nil, fmt.Errorf("layer %d: %w", li, err)
		}
		// Whiteouts act on what the layers below left, never on the
		// entries of their own layer, so they go first.
		for _, it := range items {
			if it.typ != whiteoutType {
				continue
			}
			applyWhiteout(root, it.parts())
		}
		for _, it := range items {
			if it.typ == whiteoutType {
				continue
			}
			if err := place(root, li, it, &all); err != nil {
				return nil, fmt.Errorf("layer %d: %s: %w", li, it.name, err)
			}
		}
	}
	f.dirs = append(f.dirs, flatDir{name: ".", hdr: root.hdr})
	collect(root, "", f)
	for _, s := range all {
		if len(s.names) > 0 {
			f.sources = append(f.sources, s)
			f.count += len(s.names)
		}
	}
	f.count += len(f.dirs)
	f.root = root
	return f, nil
}

// has reports whether the merged tree holds an entry at the cleaned name,
// reached through symlinked directories if need be. A symlink counts as an
// entry itself, wherever it leads.
func (f *Flat) has(name string) bool {
	_, err := lookup(f.root, splitName(name))
	return !errors.Is(err, errNotFound)
}

// whiteoutType marks a layer entry that only deletes.
const whiteoutType = 0xff

// readLayer lists the entries of one layer. total counts the entries and
// meta the bytes held for names and attributes across all layers read so
// far. The sizes the regular entries declare are added up and checked
// against the limit before any content is written.
func readLayer(open Layer, lim limits, total *int, meta *int64) ([]layerEntry, error) {
	rc, err := open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	var items []layerEntry
	var data int64
	for idx := 0; ; idx++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return items, nil
		}
		if err != nil {
			return nil, err
		}
		*total++
		if *total > lim.entries {
			return nil, fmt.Errorf("more than %d entries", lim.entries)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		clean, err := archiveName(hdr.Name)
		if err != nil {
			return nil, fmt.Errorf("entry %q: %w", hdr.Name, err)
		}
		if err := addMeta(meta, int64(len(clean)), lim); err != nil {
			return nil, err
		}
		it := layerEntry{idx: idx, name: clean, typ: hdr.Typeflag}
		if strings.HasPrefix(path.Base(clean), whiteoutPrefix) {
			it.typ = whiteoutType
			items = append(items, it)
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeGNUSparse, tar.TypeReg:
			it.typ = tar.TypeReg
			data += hdr.Size
			if hdr.Size < 0 || data > lim.layerBytes {
				return nil, fmt.Errorf("entry %q: the layer holds more than %d bytes of file content, counting the holes of sparse files",
					hdr.Name, lim.layerBytes)
			}
		case tar.TypeSymlink:
			// The target is kept because a later name may pass through the
			// link as a parent directory.
			if err := addMeta(meta, int64(len(hdr.Linkname)), lim); err != nil {
				return nil, err
			}
			it.target = hdr.Linkname
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		case tar.TypeDir:
			h, held := dirHeader(hdr)
			if err := addMeta(meta, held, lim); err != nil {
				return nil, err
			}
			it.hdr = h
		case tar.TypeLink:
			target, err := archiveName(hdr.Linkname)
			if err != nil {
				return nil, fmt.Errorf("entry %q: link target %q: %w", hdr.Name, hdr.Linkname, err)
			}
			if err := addMeta(meta, int64(len(target)), lim); err != nil {
				return nil, err
			}
			it.link = target
		default:
			return nil, fmt.Errorf("entry %q: unsupported type %q", hdr.Name, string(hdr.Typeflag))
		}
		items = append(items, it)
	}
}

// addMeta counts n more bytes of retained names or attributes.
func addMeta(meta *int64, n int64, lim limits) error {
	*meta += n
	if *meta > lim.metaBytes {
		return fmt.Errorf("the entry names and attributes hold more than %d bytes", lim.metaBytes)
	}
	return nil
}

// maxSymlinkHops bounds the symlinks one walk follows, as MAXSYMLINKS does
// in Linux path lookup, so a loop of links ends in an error.
const maxSymlinkHops = 40

// errNotFound reports a name walkDir found no entry for.
var errNotFound = errors.New("not found")

// walkDir returns the directory that parts name, following the symlinks
// met on the way as the kernel would inside the guest: a relative
// target from the directory the link is in, an absolute one from the root
// of the image, and ".." at the root staying at the root, so no target
// leads out of the image. Layers rely on this: a base image with
// lib -> usr/lib and a later layer that adds lib/foo.so mean
// usr/lib/foo.so. With create set, missing directories are made, with no
// header, as the parents of a tar entry are; without it a missing name is
// errNotFound.
func walkDir(root *node, parts []string, create bool) (*node, error) {
	stack := []*node{root}
	queue := append([]string(nil), parts...)
	hops := 0
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		switch p {
		case "", ".":
			continue
		case "..":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		cur := stack[len(stack)-1]
		c := cur.kids[p]
		if c == nil {
			if !create {
				return nil, fmt.Errorf("%s: %w", p, errNotFound)
			}
			c = newDir(nil)
			cur.kids[p] = c
		}
		switch c.typ {
		case tar.TypeDir:
			stack = append(stack, c)
		case tar.TypeSymlink:
			hops++
			if hops > maxSymlinkHops {
				return nil, fmt.Errorf("%s: more than %d levels of symbolic links", p, maxSymlinkHops)
			}
			if strings.HasPrefix(c.target, "/") {
				stack = stack[:1]
			}
			queue = append(strings.Split(c.target, "/"), queue...)
		default:
			return nil, fmt.Errorf("%s is not a directory", p)
		}
	}
	return stack[len(stack)-1], nil
}

// lookup returns the entry parts name, or nil. The parent directories are
// resolved by walkDir; the last name is not followed, because a whiteout or
// a hard link acts on a symlink itself, not on what it points at.
func lookup(root *node, parts []string) (*node, error) {
	if len(parts) == 0 {
		return root, nil
	}
	dir, err := walkDir(root, parts[:len(parts)-1], false)
	if err != nil {
		return nil, err
	}
	n := dir.kids[parts[len(parts)-1]]
	if n == nil {
		return nil, fmt.Errorf("%s: %w", parts[len(parts)-1], errNotFound)
	}
	return n, nil
}

// applyWhiteout deletes what a whiteout names. Its parent is resolved
// through symlinks, so a whiteout of lib/foo.so under lib -> usr/lib deletes
// usr/lib/foo.so, the file the layer below made visible at that name.
func applyWhiteout(root *node, parts []string) {
	base := parts[len(parts)-1]
	dir, err := walkDir(root, parts[:len(parts)-1], false)
	if err != nil {
		return
	}
	switch {
	case base == opaqueMarker:
		clear(dir.kids)
	case strings.HasPrefix(base, whiteoutMeta):
		// Other .wh..wh.* names are bookkeeping of aufs-style
		// tooling. They are not files.
	default:
		delete(dir.kids, base[len(whiteoutPrefix):])
	}
}

func place(root *node, layer int, it layerEntry, all *[]*source) error {
	parts := it.parts()
	if len(parts) == 0 {
		if it.typ != tar.TypeDir {
			return errors.New("the root must be a directory")
		}
		root.hdr = it.hdr
		return nil
	}
	parent, err := walkDir(root, parts[:len(parts)-1], true)
	if err != nil {
		return err
	}
	name := parts[len(parts)-1]
	old := parent.kids[name]
	switch it.typ {
	case tar.TypeDir:
		if old != nil && old.typ == tar.TypeDir {
			old.hdr = it.hdr
		} else {
			parent.kids[name] = newDir(it.hdr)
		}
	case tar.TypeLink:
		t, err := lookup(root, splitName(it.link))
		if errors.Is(err, errNotFound) {
			return fmt.Errorf("hard link target %s not found", it.link)
		}
		if err != nil {
			return fmt.Errorf("hard link target %s: %w", it.link, err)
		}
		if t.typ == tar.TypeDir {
			return fmt.Errorf("hard link target %s is a directory", it.link)
		}
		parent.kids[name] = &node{typ: t.typ, src: t.src, target: t.target}
	default:
		s := &source{layer: layer, idx: it.idx}
		*all = append(*all, s)
		parent.kids[name] = &node{typ: it.typ, src: s, target: it.target}
	}
	return nil
}

func sortedKeys(m map[string]*node) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// collect walks the tree in name order, parents before children.
func collect(n *node, prefix string, f *Flat) {
	for _, k := range sortedKeys(n.kids) {
		c := n.kids[k]
		p := prefix + k
		if c.typ == tar.TypeDir {
			f.dirs = append(f.dirs, flatDir{name: p, hdr: c.hdr})
			collect(c, p+"/", f)
			continue
		}
		c.src.names = append(c.src.names, p)
	}
}

func fsHeader(h *tar.Header, name string) *tar.Header {
	out := &tar.Header{
		Typeflag: h.Typeflag,
		Name:     name,
		Linkname: h.Linkname,
		Size:     h.Size,
		Mode:     h.Mode & 0o7777,
		Uid:      h.Uid,
		Gid:      h.Gid,
		ModTime:  h.ModTime,
		Format:   tar.FormatPAX,
	}
	if h.Typeflag == tar.TypeGNUSparse {
		out.Typeflag = tar.TypeReg
	}
	if h.Typeflag == tar.TypeChar || h.Typeflag == tar.TypeBlock {
		out.Devmajor, out.Devminor = h.Devmajor, h.Devminor
	}
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse {
		out.Size = 0
	}
	for k, v := range h.PAXRecords {
		if strings.HasPrefix(k, xattrPrefix) {
			if out.PAXRecords == nil {
				out.PAXRecords = map[string]string{}
			}
			out.PAXRecords[k] = v
		}
	}
	return out
}

// All yields the entries of the merged tree: every directory first,
// parents before children, then every file, symlink, device and fifo in
// the order of the layers and of the tar streams, then the hard links.
// A directory no layer has an entry for is yielded as root-owned 0755.
// The names under one directory are in byte order, so a given set of
// layers always gives the same sequence.
func (f *Flat) All() iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		for _, d := range f.dirs {
			var h *tar.Header
			if d.hdr == nil {
				h = &tar.Header{Typeflag: tar.TypeDir, Name: d.name, Mode: 0o755, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
			} else {
				h = fsHeader(d.hdr, d.name)
			}
			h.Typeflag = tar.TypeDir
			if !yield(Entry{Header: h}, nil) {
				return
			}
		}
		next := 0
		for li, open := range f.layers {
			if next >= len(f.sources) || f.sources[next].layer != li {
				continue
			}
			if !f.streamLayer(li, open, &next, yield) {
				return
			}
		}
		for _, s := range f.sources {
			for _, n := range s.names[1:] {
				h := &tar.Header{Typeflag: tar.TypeLink, Name: n, Linkname: s.names[0], Format: tar.FormatPAX}
				if !yield(Entry{Header: h}, nil) {
					return
				}
			}
		}
	}
}

// streamLayer yields the live sources of layer li, which start at
// f.sources[*next]. It returns false when the consumer stopped.
func (f *Flat) streamLayer(li int, open Layer, next *int, yield func(Entry, error) bool) bool {
	rc, err := open()
	if err != nil {
		yield(Entry{}, fmt.Errorf("layer %d: %w", li, err))
		return false
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	budget := f.lim.layerBytes
	for idx := 0; *next < len(f.sources) && f.sources[*next].layer == li; idx++ {
		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			yield(Entry{}, fmt.Errorf("layer %d: %w", li, err))
			return false
		}
		s := f.sources[*next]
		if s.idx != idx {
			continue
		}
		*next++
		e := Entry{Header: fsHeader(hdr, s.names[0]), Aliases: s.names[1:]}
		if e.Header.Typeflag == tar.TypeReg {
			e.Data = &budgetReader{r: tr, left: &budget, name: s.names[0], limit: f.lim.layerBytes}
		}
		if !yield(e, nil) {
			return false
		}
	}
	return true
}

// budgetReader passes on the content of one entry and fails once the
// entries of its layer have yielded more than the layer may write. The
// budget is shared by the entries of the layer.
type budgetReader struct {
	r     io.Reader
	left  *int64
	name  string
	limit int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	*b.left -= int64(n)
	if *b.left < 0 {
		return n, fmt.Errorf("entry %q: the layer holds more than %d bytes of file content", b.name, b.limit)
	}
	return n, err
}
