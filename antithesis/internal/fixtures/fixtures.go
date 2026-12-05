// Package fixtures builds the OCI images the store workload pulls, and the
// tree each one must unpack to.
//
// Every image is generated from a fixed seed, so the registry and the driver
// build byte-identical images independently and agree on every digest. The
// expected tree is derived from the layer operations themselves, never from
// an unpack by hull, so the oracle does not inherit hull's bugs.
package fixtures

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"path"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// Kind is the type of a tree entry.
type Kind byte

const (
	Dir     Kind = 'd'
	File    Kind = 'f'
	Symlink Kind = 'l'
)

// Entry is what one path in an unpacked rootfs must be. Ownership and mode
// are not compared: an unprivileged unpack cannot reproduce them, and hull
// records them in an xattr only on macOS.
type Entry struct {
	Kind   Kind
	Size   int64
	SHA256 string
	Target string
}

func (e Entry) String() string {
	switch e.Kind {
	case File:
		return fmt.Sprintf("file size=%d sha256=%.12s", e.Size, e.SHA256)
	case Symlink:
		return "symlink -> " + e.Target
	case Dir:
		return "dir"
	default:
		return fmt.Sprintf("unexpected file type %q", byte(e.Kind))
	}
}

// Tree maps a slash-separated path relative to the rootfs to its entry.
type Tree map[string]Entry

// opKind is one operation in a layer.
type opKind byte

const (
	opDir      opKind = 'd'
	opFile     opKind = 'f'
	opSymlink  opKind = 'l'
	opHardlink opKind = 'h'
	opWhiteout opKind = 'w'
	opOpaque   opKind = 'o'
)

type op struct {
	kind   opKind
	path   string
	data   []byte
	target string
	mode   int64
	uid    int
}

type layerSpec []op

// Image is one generated fixture image.
type Image struct {
	Name     string
	Platform string // os/arch
	Image    v1.Image
	Digest   string
	Tree     Tree
}

// Set is every fixture image, plus the index that fronts the multi-arch one.
type Set struct {
	Alpha, Beta, GammaArm, GammaAmd *Image
	Gamma                           v1.ImageIndex
	GammaIndexDigest                string
}

// Images lists the images in the set.
func (s *Set) Images() []*Image {
	return []*Image{s.Alpha, s.Beta, s.GammaArm, s.GammaAmd}
}

// ByDigest returns the image with digest d, or nil.
func (s *Set) ByDigest(d string) *Image {
	for _, im := range s.Images() {
		if im.Digest == d {
			return im
		}
	}
	return nil
}

// Repositories and tags the registry serves. Alpha is pushed to two
// repositories, so one manifest is reachable under two references. The
// moving tag points at alpha or beta and the driver flips it.
const (
	RepoAlpha  = "fx/alpha:v1"
	RepoMirror = "mirror/alpha:v1"
	RepoBeta   = "fx/beta:v1"
	RepoGamma  = "fx/gamma:v1"
	RepoMoving = "fx/moving:latest"
)

// Pull is one reference and platform the driver may ask hull to pull, with
// the digests the result may have.
type Pull struct {
	Ref      string // without the registry host
	Platform string
	Digests  []string
}

// Pulls returns every pull the workload makes. Digest references go
// straight to a manifest; the tag of gamma goes through its index.
func (s *Set) Pulls() []Pull {
	return []Pull{
		{RepoAlpha, "linux/arm64", []string{s.Alpha.Digest}},
		{RepoMirror, "linux/arm64", []string{s.Alpha.Digest}},
		{"fx/alpha@" + s.Alpha.Digest, "linux/arm64", []string{s.Alpha.Digest}},
		{RepoBeta, "linux/arm64", []string{s.Beta.Digest}},
		{RepoGamma, "linux/arm64", []string{s.GammaArm.Digest}},
		{RepoGamma, "linux/amd64", []string{s.GammaAmd.Digest}},
		{"fx/gamma@" + s.GammaArm.Digest, "linux/arm64", []string{s.GammaArm.Digest}},
		{RepoMoving, "linux/arm64", []string{s.Alpha.Digest, s.Beta.Digest}},
	}
}

var created = v1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}

// Build generates the fixture set. It is deterministic.
func Build() (*Set, error) {
	s := &Set{}
	var err error
	if s.Alpha, err = buildImage("alpha", "linux/arm64", alphaLayers()); err != nil {
		return nil, err
	}
	if s.Beta, err = buildImage("beta", "linux/arm64", betaLayers()); err != nil {
		return nil, err
	}
	if s.GammaArm, err = buildImage("gamma-arm64", "linux/arm64", gammaLayers(1)); err != nil {
		return nil, err
	}
	if s.GammaAmd, err = buildImage("gamma-amd64", "linux/amd64", gammaLayers(2)); err != nil {
		return nil, err
	}
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, im := range []*Image{s.GammaArm, s.GammaAmd} {
		os, arch, _ := strings.Cut(im.Platform, "/")
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:        im.Image,
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: os, Architecture: arch}},
		})
	}
	s.Gamma = idx
	d, err := idx.Digest()
	if err != nil {
		return nil, err
	}
	s.GammaIndexDigest = d.String()
	return s, nil
}

func buildImage(name, platform string, specs []layerSpec) (*Image, error) {
	var layers []v1.Layer
	tree := Tree{}
	for i, spec := range specs {
		data, err := encodeLayer(spec)
		if err != nil {
			return nil, fmt.Errorf("%s layer %d: %w", name, i, err)
		}
		l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		})
		if err != nil {
			return nil, err
		}
		layers = append(layers, l)
		apply(tree, spec)
	}
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		return nil, err
	}
	os, arch, _ := strings.Cut(platform, "/")
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture, cf.Created = os, arch, created
	cf.Config.Labels = map[string]string{"fixture": name}
	cf.Config.Cmd = []string{"/bin/true"}
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		return nil, err
	}
	img = mutate.MediaType(img, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
	d, err := img.Digest()
	if err != nil {
		return nil, err
	}
	return &Image{Name: name, Platform: platform, Image: img, Digest: d.String(), Tree: tree}, nil
}

func encodeLayer(spec layerSpec) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, o := range spec {
		h := &tar.Header{Name: o.path, Mode: o.mode, Uid: o.uid, Gid: o.uid, ModTime: created.Time, Format: tar.FormatPAX}
		switch o.kind {
		case opDir:
			h.Typeflag, h.Name = tar.TypeDir, o.path+"/"
		case opFile:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(o.data))
		case opSymlink:
			h.Typeflag, h.Linkname = tar.TypeSymlink, o.target
		case opHardlink:
			h.Typeflag, h.Linkname = tar.TypeLink, o.target
		case opWhiteout:
			dir, base := path.Split(o.path)
			h.Typeflag, h.Name, h.Mode = tar.TypeReg, dir+".wh."+base, 0o644
		case opOpaque:
			h.Typeflag, h.Name, h.Mode = tar.TypeReg, o.path+"/.wh..wh..opq", 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if o.kind == opFile {
			if _, err := tw.Write(o.data); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// apply applies one layer to the expected tree, with OCI whiteout rules.
func apply(t Tree, spec layerSpec) {
	for _, o := range spec {
		switch o.kind {
		case opDir:
			t[o.path] = Entry{Kind: Dir}
		case opFile:
			sum := sha256.Sum256(o.data)
			t[o.path] = Entry{Kind: File, Size: int64(len(o.data)), SHA256: hex.EncodeToString(sum[:])}
		case opSymlink:
			t[o.path] = Entry{Kind: Symlink, Target: o.target}
		case opHardlink:
			t[o.path] = t[o.target]
		case opWhiteout:
			removeTree(t, o.path, true)
		case opOpaque:
			removeTree(t, o.path, false)
		}
	}
}

func removeTree(t Tree, p string, self bool) {
	if self {
		delete(t, p)
	}
	prefix := p + "/"
	for k := range t {
		if strings.HasPrefix(k, prefix) {
			delete(t, k)
		}
	}
}

// gen produces deterministic layer content.
type gen struct {
	r   *rand.Rand
	ops layerSpec
}

func newGen(seed uint64) *gen {
	return &gen{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func (g *gen) dir(p string, mode int64) { g.ops = append(g.ops, op{kind: opDir, path: p, mode: mode}) }

func (g *gen) file(p string, uid int) {
	n := g.r.IntN(1500)
	if g.r.IntN(10) == 0 {
		n = 0
	}
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(g.r.UintN(256))
	}
	g.ops = append(g.ops, op{kind: opFile, path: p, data: data, mode: 0o644, uid: uid})
}

func (g *gen) symlink(p, target string) {
	g.ops = append(g.ops, op{kind: opSymlink, path: p, target: target, mode: 0o777})
}
func (g *gen) hardlink(p, target string) {
	g.ops = append(g.ops, op{kind: opHardlink, path: p, target: target, mode: 0o644})
}
func (g *gen) whiteout(p string) { g.ops = append(g.ops, op{kind: opWhiteout, path: p}) }
func (g *gen) opaque(p string)   { g.ops = append(g.ops, op{kind: opOpaque, path: p}) }

// base writes a populated tree: dirs of files, some root-owned and some
// owned by uid 1000, symlinks, names that differ only in case, and an empty
// read-only directory.
//
// The read-only directory is empty on purpose. With children in it, an
// unprivileged hull cannot remove the image again, nor apply a whiteout under
// it: see antithesis/FINDINGS.md. Both fail deterministically and would mask
// every other property, so the fixtures avoid them.
func base(seed uint64, dirs, files int) layerSpec {
	g := newGen(seed)
	for _, d := range []string{"bin", "etc", "usr", "usr/lib", "var", "data", "ro"} {
		mode := int64(0o755)
		if d == "ro" {
			mode = 0o555
		}
		g.dir(d, mode)
	}
	g.file("data/README", 0)
	g.file("data/Readme", 1000)
	g.file("data/name with spaces", 0)
	g.file("data/ünïcödé", 0)
	for i := range dirs {
		d := fmt.Sprintf("usr/lib/pkg%02d", i)
		g.dir(d, 0o755)
		for j := range files {
			g.file(fmt.Sprintf("%s/f%03d", d, j), (i+j)%2*1000)
		}
		g.symlink(d+"/link", "f000")
	}
	g.symlink("bin/sh", "/usr/lib/pkg00/f001")
	g.file("etc/hostname", 0)
	return g.ops
}

// alphaLayers: a base, then a layer that rewrites, deletes, hides a whole
// directory and hardlinks, then a small top layer.
func alphaLayers() []layerSpec {
	l1 := base(1, 24, 30)
	g := newGen(11)
	g.file("etc/hostname", 0) // rewrite
	g.whiteout("usr/lib/pkg03/f004")
	g.whiteout("usr/lib/pkg05")   // a whole directory
	g.dir("usr/lib/pkg07", 0o755) // opaque: lower children hidden
	g.opaque("usr/lib/pkg07")
	g.file("usr/lib/pkg07/only", 0)
	g.hardlink("etc/hard", "usr/lib/pkg00/f002")
	g.symlink("etc/dangling", "/does/not/exist")
	l2 := g.ops
	g = newGen(12)
	g.dir("var/top", 0o755)
	for j := range 20 {
		g.file(fmt.Sprintf("var/top/t%02d", j), 1000)
	}
	g.whiteout("data/Readme")
	return []layerSpec{l1, l2, g.ops}
}

func betaLayers() []layerSpec {
	l1 := base(2, 16, 25)
	g := newGen(21)
	g.whiteout("etc/hostname")
	g.file("etc/new", 0)
	g.whiteout("bin/sh")
	g.symlink("bin/sh", "/usr/lib/pkg01/f000")
	return []layerSpec{l1, g.ops}
}

func gammaLayers(seed uint64) []layerSpec {
	return []layerSpec{base(100+seed, 8, 20)}
}
