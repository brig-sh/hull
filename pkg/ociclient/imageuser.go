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
	"fmt"
	"os"
	"strconv"
	"strings"
)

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
