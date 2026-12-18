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

//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"
)

// Windows has no mode bits; what 0700 means on unix is a protected DACL
// that grants full control to three principals and nobody else:
//
//   - the user of the process token (TokenUser, not TokenOwner: an
//     elevated administrator's default owner is the Administrators group,
//     which would put the group in the user's place),
//   - NT AUTHORITY\SYSTEM,
//   - BUILTIN\Administrators.
//
// The entries inherit to files and subdirectories, and the DACL is
// protected so the parent's entries do not. It is passed to the call that
// creates the directory, so there is no moment when the directory exists
// with the parent's wider ACL.
//
// The descriptor names the token user as the owner as well. Left out, the
// owner is the token's default owner, which for an elevated administrator
// is the Administrators group; a store made by one elevated run would then
// be refused by every later run that is not elevated, since verifyOwner
// accepts Administrators only from an elevated token.

// ownerOnlyDescriptor builds the owner and the DACL described above.
func ownerOnlyDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("failed to read the process token user: %w", err)
	}
	sid := user.User.Sid.String()
	sddl := fmt.Sprintf("O:%sD:PAI(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", sid, sid)
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("failed to build the owner-only security descriptor: %w", err)
	}
	return sd, nil
}

// createOwnerOnly creates one directory with the owner-only DACL. The
// parent has to exist. An existing directory is ERROR_ALREADY_EXISTS.
func createOwnerOnly(path string) error {
	sd, err := ownerOnlyDescriptor()
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.CreateDirectory(p, &sa)
}

// mkdirOwnerOnlyAll creates path with the owner-only DACL, and any missing
// parents with the default one. It reports whether it created path.
func mkdirOwnerOnlyAll(path string) (created bool, err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	err = createOwnerOnly(path)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return false, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return true, nil
}

// ensureRoot creates the store root with the owner-only DACL. An existing
// root is checked by checkExistingStoreDir.
func ensureRoot(root string) error {
	created, err := mkdirOwnerOnlyAll(root)
	if err != nil {
		return err
	}
	if created {
		return nil
	}
	return checkExistingStoreDir(root)
}

// ensureStoreDir creates one of the directories directly under the store
// root, images and instances, with the owner-only DACL of its own rather
// than the list it would inherit from the root. An existing root is used
// even when it grants others access, with only a warning, and everything
// below images and instances inherits from them: inheriting a wide root
// would make every image and every upper disk replaceable by whoever the
// root admits. An existing directory is checked by checkExistingStoreDir.
func ensureStoreDir(dir string) error {
	err := createOwnerOnly(dir)
	if err == nil {
		return nil
	}
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return &os.PathError{Op: "mkdir", Path: dir, Err: err}
	}
	return checkExistingStoreDir(dir)
}

// checkExistingStoreDir decides whether a store directory that was already
// there may be used. It is refused when another user owns it, because its
// owner can rewrite its access list whatever the list says now, and when
// its owner and list cannot be read at all: a list that cannot be read
// cannot be shown to keep other users out, and a missing (NULL) list lets
// everyone in. Otherwise it is used as it is, with a warning when it grants
// access, by any kind of allow entry, to anyone but the process user,
// SYSTEM and Administrators.
func checkExistingStoreDir(dir string) error {
	if fi, err := os.Stat(dir); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	acl, err := readDACL(dir)
	if err != nil {
		return fmt.Errorf("the store directory %s cannot be checked for its owner and access list, so it is not used: %w", dir, err)
	}
	if err := verifyOwner(dir, acl.owner); err != nil {
		return err
	}
	if others := foreignGrants(acl); len(others) > 0 {
		logrus.Warnf("the store directory %s grants access to %v; instance state and the images in it are readable and writable by them. "+
			"Restrict it with: icacls %q /inheritance:r /grant:r \"%%USERNAME%%:(OI)(CI)F\" \"SYSTEM:(OI)(CI)F\" \"Administrators:(OI)(CI)F\"",
			dir, others, dir)
	}
	return nil
}

// MkdirOwnerOnly creates path, and the parents it is missing, with a DACL
// that grants the process user, SYSTEM and Administrators and nobody else.
// If path already exists it must already have such a DACL, or this fails:
// a directory somebody else made may have been given to somebody else.
func MkdirOwnerOnly(path string) error {
	if _, err := mkdirOwnerOnlyAll(path); err != nil {
		return err
	}
	return VerifyOwnerOnly(path)
}

// VerifyOwnerOnly reports an error unless path is a directory owned by the
// process user (see verifyOwner), with a protected DACL whose only allow
// entries, of any ACE type, are for the process user, SYSTEM and
// Administrators.
func VerifyOwnerOnly(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	acl, err := readDACL(path)
	if err != nil {
		return err
	}
	return checkOwnerOnly(path, acl)
}

// VerifyOwner reports an error unless the owner of path, a file or a
// directory, is one verifyOwner accepts. The owner of an object can rewrite
// its access list, so a socket file the process user did not create is not
// one to connect to on the strength of its list.
func VerifyOwner(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("failed to read the owner of %s: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("%s has no owner", path)
	}
	return verifyOwner(path, owner)
}

// checkOwnerOnly applies the owner-only rule to a DACL read back from disk.
func checkOwnerOnly(path string, acl *daclInfo) error {
	if err := verifyOwner(path, acl.owner); err != nil {
		return err
	}
	if !acl.protected {
		return fmt.Errorf("%s inherits its access list from its parent; it must be protected", path)
	}
	allowed, err := ownerOnlySIDs()
	if err != nil {
		return err
	}
	for _, e := range acl.entries {
		if !e.allow {
			continue
		}
		if e.sid == nil {
			return fmt.Errorf("%s has an access entry of type %d whose principal cannot be read; only the owner, SYSTEM and Administrators may have access",
				path, e.aceType)
		}
		if !sidIn(e.sid, allowed) {
			return fmt.Errorf("%s grants access to %s; only the owner, SYSTEM and Administrators may have it",
				path, sidName(e.sid))
		}
	}
	return nil
}

// verifyOwner accepts an owner that is the process user. Administrators
// and SYSTEM are accepted as well when the process token is elevated,
// because an elevated administrator's objects are owned by Administrators
// by default. Any other owner is refused.
func verifyOwner(path string, owner *windows.SID) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if ownerAccepted(owner, user.User.Sid, windows.GetCurrentProcessToken().IsElevated()) {
		return nil
	}
	return fmt.Errorf("%s is owned by %s, not by the current user; its owner can change its access list at any time: %w",
		path, sidName(owner), ErrForeignOwner)
}

// ErrForeignOwner is wrapped by the errors that report an owner other than
// the ones verifyOwner accepts.
var ErrForeignOwner = errors.New("owned by another user")

// ownerAccepted is the owner rule: the user, or Administrators and SYSTEM
// when elevated.
func ownerAccepted(owner, user *windows.SID, elevated bool) bool {
	if owner == nil {
		return false
	}
	if windows.EqualSid(owner, user) {
		return true
	}
	if !elevated {
		return false
	}
	for _, kind := range []windows.WELL_KNOWN_SID_TYPE{windows.WinBuiltinAdministratorsSid, windows.WinLocalSystemSid} {
		if sid, err := windows.CreateWellKnownSid(kind); err == nil && windows.EqualSid(owner, sid) {
			return true
		}
	}
	return false
}

// ownerOnlySIDs is the three principals an owner-only directory names.
func ownerOnlySIDs() ([]*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	return []*windows.SID{user.User.Sid, system, admins}, nil
}

func sidIn(sid *windows.SID, set []*windows.SID) bool {
	for _, s := range set {
		if windows.EqualSid(sid, s) {
			return true
		}
	}
	return false
}

// sidName is an account name for a SID, or its string form.
func sidName(sid *windows.SID) string {
	if sid == nil {
		return "an unknown principal"
	}
	account, domain, _, err := sid.LookupAccount("")
	if err != nil {
		return sid.String()
	}
	if domain == "" {
		return account
	}
	return domain + `\` + account
}

// wideGrants names the broad groups path grants access to.
func wideGrants(path string) ([]string, error) {
	acl, err := readDACL(path)
	if err != nil {
		return nil, err
	}
	broad := map[string]string{
		"S-1-1-0":      "Everyone",
		"S-1-5-32-545": "BUILTIN\\Users",
		"S-1-5-11":     "NT AUTHORITY\\Authenticated Users",
	}
	var found []string
	for _, e := range acl.entries {
		if !e.allow || e.sid == nil {
			continue
		}
		if name, ok := broad[e.sid.String()]; ok {
			found = append(found, name)
		}
	}
	return found, nil
}

// foreignGrants names every principal outside the process user, SYSTEM and
// Administrators that acl grants access to, by an allow entry of any type.
func foreignGrants(acl *daclInfo) []string {
	allowed, err := ownerOnlySIDs()
	if err != nil {
		return []string{"principals that could not be determined"}
	}
	var found []string
	for _, e := range acl.entries {
		if !e.allow {
			continue
		}
		if e.sid == nil {
			found = append(found, fmt.Sprintf("an entry of type %d", e.aceType))
		} else if !sidIn(e.sid, allowed) {
			found = append(found, sidName(e.sid))
		}
	}
	return found
}

// aclEntry is one access control entry of a DACL. allow is true for every
// ACE type that grants access: the plain, object, callback and compound
// allow types, and any type this code does not know. sid is nil when the
// principal of the entry cannot be read.
type aclEntry struct {
	sid     *windows.SID
	aceType uint8
	allow   bool
	flags   uint8
	mask    uint32
}

// daclInfo is a DACL read back from disk.
type daclInfo struct {
	owner     *windows.SID
	protected bool // SE_DACL_PROTECTED: the parent's entries are not inherited
	entries   []aclEntry
}

// readDACL reads the owner and the DACL of a file or directory. A missing
// DACL, which grants everyone everything, is an error.
func readDACL(path string) (*daclInfo, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, fmt.Errorf("failed to read the access list of %s: %w", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return nil, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return nil, fmt.Errorf("failed to read the owner of %s: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return nil, fmt.Errorf("%s has no access list, which grants access to everyone", path)
	}
	info := &daclInfo{owner: owner, protected: control&windows.SE_DACL_PROTECTED != 0}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, err
		}
		info.entries = append(info.entries, parseACE(ace))
	}
	return info, nil
}

// ACE types from winnt.h that deny access. Every other type is read as a
// grant, so a type this code does not know fails closed.
const (
	aceTypeDenied            = 1
	aceTypeAllowedCompound   = 4
	aceTypeAllowedObject     = 5
	aceTypeDeniedObject      = 6
	aceTypeDeniedCallback    = 10
	aceTypeAllowedCallbackOb = 11
	aceTypeDeniedCallbackObj = 12
)

// parseACE reads the type, flags, mask and principal of one ACE. Plain and
// callback ACEs carry the SID right after the mask. Object ACEs carry a flags
// word and up to two GUIDs first. Compound ACEs carry two SIDs and are
// returned with no principal, so they never pass as owner-only.
func parseACE(ace *windows.ACCESS_ALLOWED_ACE) aclEntry {
	t := ace.Header.AceType
	e := aclEntry{aceType: t, flags: ace.Header.AceFlags, mask: uint32(ace.Mask)}
	switch t {
	case aceTypeDenied, aceTypeDeniedObject, aceTypeDeniedCallback, aceTypeDeniedCallbackObj:
	default:
		e.allow = true
	}
	switch t {
	case aceTypeAllowedCompound:
	case aceTypeAllowedObject, aceTypeDeniedObject, aceTypeAllowedCallbackOb, aceTypeDeniedCallbackObj:
		const guidSize = 16
		const objectTypePresent, inheritedObjectTypePresent = 0x1, 0x2
		flags := *(*uint32)(unsafe.Pointer(&ace.SidStart))
		off := uintptr(4)
		if flags&objectTypePresent != 0 {
			off += guidSize
		}
		if flags&inheritedObjectTypePresent != 0 {
			off += guidSize
		}
		// The header and mask take 8 bytes, and the SID starts at SidStart.
		if uintptr(ace.Header.AceSize) > 8+off {
			e.sid = (*windows.SID)(unsafe.Add(unsafe.Pointer(&ace.SidStart), off))
		}
	default:
		e.sid = (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	}
	return e
}
