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

//go:build linux

package containerd

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// User is the uid and gid an instance's process runs as in its guest.
type User struct{ UID, GID uint32 }

// labelUser is the label on an image's config that keeps the uid:gid its
// USER names, once a run has found it in the image's layers. A digest names
// one config, and so one USER and one set of layers, so the answer holds for
// as long as the config does.
const labelUser = "sh.brig.hull/user"

// maxUserFile is the largest /etc/passwd or /etc/group hull reads from an
// image. The image sets the size, and hull holds the file in memory.
const maxUserFile = 1 << 20

const (
	passwdFile = "etc/passwd"
	groupFile  = "etc/group"
)

// imageUser returns the user an instance of img, whose config is config,
// runs as. A numeric USER is taken as numericUser takes it. A name is looked
// up in the image's /etc/passwd and /etc/group, and one that is not there
// fails the run: it must not fall back to root.
//
// The two files are read from the image's layers in the content store, not
// from a snapshot, for the reason LoadRunImage gives. That decompresses each
// layer from the top down to the one that holds the file, which takes
// seconds on an image with large layers, so the result is kept in labelUser.
func imageUser(ctx context.Context, img client.Image, config ocispec.ImageConfig) (User, error) {
	user, err := numericUser(config.User)
	if err == nil {
		return user, nil
	}
	if !errors.Is(err, errNamedUser) {
		return User{}, err
	}
	cs := img.ContentStore()
	desc, err := img.Config(ctx)
	if err != nil {
		return User{}, err
	}
	info, err := cs.Info(ctx, desc.Digest)
	if err != nil {
		return User{}, err
	}
	user, ok := parseUserLabel(info.Labels[labelUser])
	if ok {
		return user, nil
	}
	user, err = namedUser(config.User, func(names ...string) (map[string][]byte, error) {
		manifest, err := images.Manifest(ctx, cs, img.Target(), img.Platform())
		if err != nil {
			return nil, err
		}
		return layerFiles(ctx, cs, manifest.Layers, names...)
	})
	if err != nil {
		return User{}, fmt.Errorf("%w. Give the image a numeric USER, such as 1000:1000, to run it without the lookup", err)
	}
	// Without the label the next run looks again, so a failure to write it
	// costs time and nothing else.
	_, _ = cs.Update(ctx, content.Info{
		Digest: desc.Digest,
		Labels: map[string]string{labelUser: fmt.Sprintf("%d:%d", user.UID, user.GID)},
	}, "labels."+labelUser)
	return user, nil
}

// parseUserLabel reads a labelUser value. It takes only the uid:gid hull
// writes, so any other value has the user looked up again.
func parseUserLabel(v string) (User, bool) {
	u, g, ok := strings.Cut(v, ":")
	uid, uerr := parseID(u)
	gid, gerr := parseID(g)
	if !ok || uerr != nil || gerr != nil {
		return User{}, false
	}
	return User{UID: uid, GID: gid}, true
}

// namedUser resolves user, a USER with a name in it, from the files read
// returns: a user's name in /etc/passwd, which gives its uid and its primary
// group, and a group's in /etc/group. Either half may be numeric.
func namedUser(user string, read func(names ...string) (map[string][]byte, error)) (User, error) {
	name, group, _ := strings.Cut(user, ":")
	uid, uerr := userID(name)
	gid, gerr := uint32(0), error(nil)
	if group != "" {
		gid, gerr = userID(group)
	}
	var names []string
	if uerr != nil {
		names = append(names, passwdFile)
	}
	if gerr != nil {
		names = append(names, groupFile)
	}
	files, err := read(names...)
	if err != nil {
		return User{}, fmt.Errorf("look up %q in the image: %w", user, err)
	}
	if uerr != nil {
		ids, err := lookupIDs(files, passwdFile, name, 2)
		if err != nil {
			return User{}, err
		}
		uid = ids[0]
		if group == "" {
			gid = ids[1]
		}
	}
	if gerr != nil {
		ids, err := lookupIDs(files, groupFile, group, 1)
		if err != nil {
			return User{}, err
		}
		gid = ids[0]
	}
	return User{UID: uid, GID: gid}, nil
}

// lookupIDs returns the first n IDs of the entry name in file, a passwd or
// group file among files: they start at its third field in both.
//
// An entry whose IDs do not parse is an error. moby/sys/user, which
// containerd's own lookup uses, reads such an ID as 0, which is root.
func lookupIDs(files map[string][]byte, file, name string, n int) ([]uint32, error) {
	data, ok := files[file]
	if !ok {
		return nil, fmt.Errorf("the image has no /%s to look up %q in", file, name)
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(strings.TrimRight(line, "\r\n"), ":")
		if fields[0] != name {
			continue
		}
		if len(fields) < 2+n {
			return nil, fmt.Errorf("the entry of %q in the image's /%s is malformed", name, file)
		}
		ids := make([]uint32, n)
		for i := range ids {
			id, err := parseID(fields[2+i])
			if err != nil {
				return nil, fmt.Errorf("the entry of %q in the image's /%s is malformed: %w", name, file, err)
			}
			ids[i] = id
		}
		return ids, nil
	}
	return nil, fmt.Errorf("the image's /%s has no %q", file, name)
}

// parseID parses a uid or a gid. The kernel keeps the highest value, -1, to
// mean no ID.
func parseID(s string) (uint32, error) {
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, err
	}
	if uint32(id) == ^uint32(0) {
		return 0, fmt.Errorf("%s is no user or group ID", s)
	}
	return uint32(id), nil
}

// layerFiles returns the content of each of names, clean paths with no
// leading slash, in the root filesystem layers stack up to. A file the image
// does not have is missing from the result. layers are in a manifest's
// order, the lowest first.
func layerFiles(ctx context.Context, cs content.Provider, layers []ocispec.Descriptor, names ...string) (map[string][]byte, error) {
	files := make(map[string][]byte)
	pending := slices.Clone(names)
	for _, layer := range slices.Backward(layers) {
		if len(pending) == 0 {
			break
		}
		err := func() error {
			ra, err := cs.ReaderAt(ctx, layer)
			if err != nil {
				return err
			}
			defer func() { _ = ra.Close() }()
			r, err := compression.DecompressStream(content.NewReader(ra))
			if err != nil {
				return err
			}
			defer func() { _ = r.Close() }()
			pending, err = scanLayer(r, pending, files)
			return err
		}()
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", layer.Digest, err)
		}
	}
	return files, nil
}

// scanLayer reads one layer, an uncompressed tar, and adds to files those of
// names it holds. It returns the names still to be looked for in the layers
// below: those the layer neither holds nor removes.
//
// The whole layer is read, since a later entry of a path replaces an earlier
// one. Only a regular file is taken. A link would have to be followed
// through every layer, and the image chooses where it leads, so a name that
// is one, or that has one for a parent directory, is an error.
func scanLayer(r io.Reader, names []string, files map[string][]byte) ([]string, error) {
	// Why a name cannot be read: its own last entry, or any entry that puts
	// something else in place of a directory above it.
	blocked := make(map[string]error)
	noParent := make(map[string]error)
	hidden := make(map[string]bool)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		entry := strings.TrimPrefix(path.Clean("/"+hdr.Name), "/")
		for _, name := range names {
			switch {
			case entry == name:
				delete(files, name)
				delete(blocked, name)
				if hdr.Typeflag != tar.TypeReg {
					blocked[name] = fmt.Errorf("/%s is not a regular file", name)
					continue
				}
				if hdr.Size > maxUserFile {
					blocked[name] = fmt.Errorf("/%s is %d bytes, more than the %d hull reads", name, hdr.Size, maxUserFile)
					continue
				}
				data, err := io.ReadAll(tr)
				if err != nil {
					return nil, err
				}
				files[name] = data
			case strings.HasPrefix(name, entry+"/") && hdr.Typeflag != tar.TypeDir:
				noParent[name] = fmt.Errorf("/%s is not a directory", entry)
			case removes(entry, name):
				hidden[name] = true
			}
		}
	}
	var below []string
	for _, name := range names {
		err := errors.Join(noParent[name], blocked[name])
		if err != nil {
			return nil, err
		}
		_, found := files[name]
		if !found && !hidden[name] {
			below = append(below, name)
		}
	}
	return below, nil
}

// The whiteouts of the OCI image layer format: an empty file with the first
// prefix removes its namesake in the layers below, and one with the second
// name empties its directory of what they hold.
const (
	whiteoutPrefix = ".wh."
	whiteoutOpaque = ".wh..wh..opq"
)

// removes reports whether entry is a whiteout that removes name, or a
// directory above it, as the layers below have it.
func removes(entry, name string) bool {
	dir, base := path.Split(entry)
	if base == whiteoutOpaque {
		return strings.HasPrefix(name, dir)
	}
	target, ok := strings.CutPrefix(base, whiteoutPrefix)
	if !ok {
		return false
	}
	target = dir + target
	return name == target || strings.HasPrefix(name, target+"/")
}
