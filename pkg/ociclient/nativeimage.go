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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// A process instance on Windows runs an image built for Windows itself, on
// the host's kernel, so its layers are unpacked as they are into a
// directory of the store, rootfs\. A Linux image never is: on Windows it is
// built into rootfs.ext4 for a microVM and never touches NTFS.
//
// A Windows container layer names its files under Files/ and keeps registry
// hives under Hives/, which mean nothing to a process on the host and are
// skipped. A layer with no Files/ entry, as a plain tar a build tool makes,
// is taken as it is.

// nativeMaxEntries bounds the entries of one layer, as the unix unpack does.
const nativeMaxEntries = 4_000_000

// nativeName maps a layer entry to its path in the tree, or "" for an entry
// that is skipped: a hive, the utility VM, or the root itself.
func nativeName(name string, windowsLayer bool) string {
	name = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
	if windowsLayer {
		rest, ok := strings.CutPrefix(name, "Files/")
		if !ok {
			return ""
		}
		name = rest
	}
	return name
}

// applyNativeLayer applies one decompressed layer to root.
func applyNativeLayer(root *os.Root, r io.Reader) error {
	tr := tar.NewReader(r)
	first := true
	windowsLayer := false
	entries := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if entries++; entries > nativeMaxEntries {
			return fmt.Errorf("layer has more than %d entries", nativeMaxEntries)
		}
		raw := strings.TrimPrefix(strings.ReplaceAll(h.Name, `\`, "/"), "./")
		if first {
			first = false
			windowsLayer = raw == "Files" || raw == "Files/" || strings.HasPrefix(raw, "Files/") ||
				raw == "Hives" || raw == "Hives/" || strings.HasPrefix(raw, "Hives/")
		}
		name := nativeName(raw, windowsLayer)
		if name == "" || name == "." {
			continue
		}
		dir, base := path.Split(name)
		dir = strings.TrimSuffix(dir, "/")
		if base == ".wh..wh..opq" {
			if err := clearNativeDir(root, dir); err != nil {
				return err
			}
			continue
		}
		if victim, ok := strings.CutPrefix(base, ".wh."); ok {
			if err := root.RemoveAll(path.Join(dir, victim)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if dir != "" {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		case tar.TypeReg:
			if err := root.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		case tar.TypeLink:
			target := nativeName(strings.TrimPrefix(strings.ReplaceAll(h.Linkname, `\`, "/"), "./"), windowsLayer)
			if target == "" {
				continue
			}
			if err := root.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := root.Link(target, name); err != nil {
				return fmt.Errorf("hard link %s to %s: %w", name, target, err)
			}
		default:
			log.Warnf("image entry %s is a %s, which a native image on Windows does not keep; skipping it",
				sanitizeEntryName(name), tarTypeName(h.Typeflag))
		}
	}
}

// clearNativeDir empties dir, for an opaque whiteout.
func clearNativeDir(root *os.Root, dir string) error {
	if dir == "" {
		dir = "."
	}
	d, err := root.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := root.RemoveAll(path.Join(dir, n)); err != nil {
			return err
		}
	}
	return nil
}

// sanitizeEntryName quotes an entry name for a log line.
func sanitizeEntryName(s string) string { return fmt.Sprintf("%q", s) }

func tarTypeName(t byte) string {
	switch t {
	case tar.TypeSymlink:
		return "symbolic link"
	case tar.TypeChar, tar.TypeBlock:
		return "device"
	case tar.TypeFifo:
		return "FIFO"
	}
	return fmt.Sprintf("tar type %q", t)
}
