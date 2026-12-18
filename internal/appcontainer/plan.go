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

// Package appcontainer runs a process instance on Windows in an AppContainer:
// a profile per instance, access entries for its SID on exactly the paths the
// instance may use, and a process started with that SID and no capabilities.
//
// An AppContainer process reads what ALL APPLICATION PACKAGES may read, which
// is the system's own directories, and nothing of the user's: not the
// profile, not another drive's folders, not the store. Every path it needs
// beyond that is given to its SID by an access entry, and taken back when the
// instance is removed. It has no network but loopback to listeners in the
// same container, which is how --allow-loopback-port is relayed.
//
// The naming and the grant plan are plain Go, so they are tested on every
// OS; the calls into Windows are in the _windows.go files.
package appcontainer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// maxNameLen is the longest AppContainer profile name Windows accepts.
const maxNameLen = 64

// ProfileName is the AppContainer profile of instance id in the store at
// storeRoot: "hull.<id>.<8 hex of the store, the id and nonce>". Profiles are
// per user, not per store, so the hash keeps two stores' instances of one
// name apart. A SID is a hash of the profile name, so a run that reuses an
// instance name must pass a nonce of its own, which the recorded name then
// carries: else it would be the same principal as the earlier run and
// inherit any entry that run left behind. An id too long for the 64
// characters a name may have is cut, and the hash then covers the whole id
// as well, so two long ids never share a profile.
func ProfileName(storeRoot, id, nonce string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(Clean(storeRoot)) + "\x00" + id + "\x00" + nonce))
	tag := hex.EncodeToString(sum[:])[:8]
	name := "hull." + id + "." + tag
	if len(name) <= maxNameLen {
		return name
	}
	keep := maxNameLen - len("hull.") - len(".") - len(tag)
	return "hull." + id[:keep] + "." + tag
}

// Access is what an access entry gives the AppContainer SID.
type Access int

const (
	// Read lets the SID read, list and run what is there.
	Read Access = iota + 1
	// Modify adds writing, creating and deleting.
	Modify
)

func (a Access) String() string {
	switch a {
	case Read:
		return "read"
	case Modify:
		return "modify"
	}
	return fmt.Sprintf("access(%d)", int(a))
}

// Grant is one access entry: Access on Path, inherited by everything below
// it.
type Grant struct {
	Path   string
	Access Access
}

// Record is how an instance record keeps a grant, "modify:C:\p". The access
// comes first, since a Windows path holds a ':' of its own.
func (g Grant) Record() string { return g.Access.String() + ":" + g.Path }

// ParseGrant reads what Record wrote.
func ParseGrant(s string) (Grant, error) {
	a, p, ok := strings.Cut(s, ":")
	if !ok || p == "" {
		return Grant{}, fmt.Errorf("access entry %q: want <access>:<path>", s)
	}
	switch a {
	case "read":
		return Grant{Path: p, Access: Read}, nil
	case "modify":
		return Grant{Path: p, Access: Modify}, nil
	}
	return Grant{}, fmt.Errorf("access entry %q: unknown access %q", s, a)
}

// Volume is one -v of a process instance as the run resolved it.
type Volume struct {
	Path     string
	ReadOnly bool
}

// PlanInput is what an instance may use, in absolute, clean paths.
type PlanInput struct {
	// StoreRoot is the store. Nothing at or above it is ever granted, and
	// nothing inside it except the instance's own directories and its image.
	StoreRoot string
	// Profiles are the user profile roots, C:\Users\<name>, and any other
	// directory that must never be granted whole.
	Profiles []string
	// Image is the image's unpacked root, read only. Empty for a host binary.
	Image string
	// Home and Tmp are the instance's own directories, writable.
	Home, Tmp string
	// Bin is the directory hull copies its relay into, read only.
	Bin string
	// HostBinary is the --exec-host binary. Its directory is granted read.
	HostBinary string
	// Volumes are the -v directories.
	Volumes []Volume
}

// ErrRefused is a grant the plan will not make.
var ErrRefused = errors.New("refused")

// Plan returns the access entries of an instance, in the order to make
// them: the image and the binary's directory first, the instance's own
// directories, then the volumes. A grant on a drive root, on a user profile
// root or on anything that holds one, or on the store or anything that holds
// it, is refused: inherited by everything below, it would open what the
// AppContainer is there to close. A volume or binary inside the store is
// refused too, and so is a binary inside a writable volume, which the
// instance could swap for another before the next exec, and a read-only
// volume inside a writable one, which would inherit the write entry: entries
// for one SID add up, and a narrower one takes nothing away.
func Plan(in PlanInput) ([]Grant, error) {
	var out []Grant
	if !IsAbs(in.StoreRoot) {
		return nil, fmt.Errorf("%w: the store %q is not an absolute path", ErrRefused, in.StoreRoot)
	}
	check := func(what, p string) error {
		if !IsAbs(p) {
			return fmt.Errorf("%w: %s %q is not an absolute path", ErrRefused, what, p)
		}
		if IsDriveRoot(p) {
			return fmt.Errorf("%w: %s %s is a drive root", ErrRefused, what, p)
		}
		for _, prof := range in.Profiles {
			if SamePath(p, prof) || Under(p, prof) {
				return fmt.Errorf("%w: %s %s is or holds the user profile %s", ErrRefused, what, p, prof)
			}
		}
		if SamePath(p, in.StoreRoot) || Under(p, in.StoreRoot) {
			return fmt.Errorf("%w: %s %s is or holds the store %s", ErrRefused, what, p, in.StoreRoot)
		}
		return nil
	}
	add := func(what, p string, a Access) error {
		if err := check(what, p); err != nil {
			return err
		}
		if i := slices.IndexFunc(out, func(g Grant) bool { return SamePath(g.Path, p) }); i >= 0 {
			if out[i].Access != a {
				return fmt.Errorf("%w: %s is given both read-only and writable", ErrRefused, p)
			}
			return nil
		}
		out = append(out, Grant{Path: Clean(p), Access: a})
		return nil
	}
	if in.Image != "" {
		if err := add("the image", in.Image, Read); err != nil {
			return nil, err
		}
	}
	if in.HostBinary != "" {
		if Under(in.StoreRoot, in.HostBinary) {
			return nil, fmt.Errorf("%w: --exec-host %s is inside the store", ErrRefused, in.HostBinary)
		}
		for _, v := range in.Volumes {
			if !v.ReadOnly && (SamePath(v.Path, in.HostBinary) || Under(v.Path, in.HostBinary)) {
				return nil, fmt.Errorf("%w: --exec-host %s is inside the writable volume %s, so the instance "+
					"could change it", ErrRefused, in.HostBinary, v.Path)
			}
		}
		if err := add("the --exec-host directory", Dir(in.HostBinary), Read); err != nil {
			return nil, err
		}
	}
	for _, d := range []struct {
		what, path string
		a          Access
	}{{"the relay directory", in.Bin, Read}, {"the home", in.Home, Modify}, {"the tmp", in.Tmp, Modify}} {
		if d.path == "" {
			continue
		}
		if !Under(in.StoreRoot, d.path) {
			return nil, fmt.Errorf("%w: %s %s is not inside the store", ErrRefused, d.what, d.path)
		}
		out = append(out, Grant{Path: Clean(d.path), Access: d.a})
	}
	for _, ro := range in.Volumes {
		if !ro.ReadOnly {
			continue
		}
		for _, rw := range in.Volumes {
			if !rw.ReadOnly && (SamePath(rw.Path, ro.Path) || Under(rw.Path, ro.Path)) {
				return nil, fmt.Errorf("%w: the read-only volume %s is inside the writable volume %s, "+
					"which would let the instance write to it", ErrRefused, ro.Path, rw.Path)
			}
		}
	}
	for _, v := range in.Volumes {
		if Under(in.StoreRoot, v.Path) {
			return nil, fmt.Errorf("%w: -v %s is inside the store", ErrRefused, v.Path)
		}
		a := Modify
		if v.ReadOnly {
			a = Read
		}
		if err := add("-v", v.Path, a); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// volumeName returns the drive part of a Windows path, "C:" or
// `\\server\share`, whatever OS this runs on, so the plan is the same on
// every one.
func volumeName(p string) string {
	if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
		return p[:2]
	}
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		rest := strings.FieldsFunc(p[2:], isSep)
		if len(rest) >= 2 {
			return p[:2] + rest[0] + `\` + rest[1]
		}
	}
	return ""
}

// isDevicePath reports whether p is spelled `\\?\` or `\\.\`. Those
// spell one volume in more ways than the plan compares (a drive letter, a
// volume GUID), so a refusal of the profile or the store would miss them.
func isDevicePath(p string) bool {
	if len(p) < 4 || !isSep(rune(p[0])) || !isSep(rune(p[1])) {
		return false
	}
	return (p[2] == '?' || p[2] == '.') && isSep(rune(p[3]))
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isSep(r rune) bool { return r == '\\' || r == '/' }

// components splits a path after its volume into its names.
func components(p string) []string {
	v := volumeName(p)
	return strings.FieldsFunc(p[len(v):], isSep)
}

// IsAbs reports whether p is an absolute Windows path, with a drive or a
// share and then a separator.
func IsAbs(p string) bool {
	if isDevicePath(p) {
		return false
	}
	v := volumeName(p)
	if v == "" {
		return false
	}
	if strings.HasPrefix(v, `\\`) || strings.HasPrefix(v, "//") {
		return true
	}
	return len(p) > len(v) && isSep(rune(p[len(v)]))
}

// Clean is p with backslashes, no repeated or trailing separator, and no
// "." component. A ".." is kept: callers refuse paths that hold one.
func Clean(p string) string {
	v := volumeName(p)
	var parts []string
	for _, c := range components(p) {
		if c != "." {
			parts = append(parts, c)
		}
	}
	return v + `\` + strings.Join(parts, `\`)
}

// Dir is the directory that holds p.
func Dir(p string) string {
	c := components(p)
	if len(c) == 0 {
		return Clean(p)
	}
	return Clean(volumeName(p) + `\` + strings.Join(c[:len(c)-1], `\`))
}

// IsDriveRoot reports whether p is the root of a volume, C:\ or a share.
func IsDriveRoot(p string) bool {
	return len(components(p)) == 0
}

// SamePath compares two paths as NTFS does, without regard to case and to
// which separator is used.
func SamePath(a, b string) bool {
	return strings.EqualFold(volumeName(a), volumeName(b)) &&
		slices.EqualFunc(components(a), components(b), strings.EqualFold)
}

// Under reports whether p lies strictly below root.
func Under(root, p string) bool {
	if root == "" || !strings.EqualFold(volumeName(root), volumeName(p)) {
		return false
	}
	cr, cp := components(root), components(p)
	return len(cp) > len(cr) && slices.EqualFunc(cr, cp[:len(cr)], strings.EqualFold)
}
