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

package appcontainer

import (
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	userenv = windows.NewLazySystemDLL("userenv.dll")

	procCreateProfile = userenv.NewProc("CreateAppContainerProfile")
	procDeriveSid     = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	procDeleteProfile = userenv.NewProc("DeleteAppContainerProfile")
)

// hresultAlreadyExists is HRESULT_FROM_WIN32(ERROR_ALREADY_EXISTS).
const hresultAlreadyExists = 0x800700b7

// Available reports whether this Windows has AppContainers, which arrived
// with Windows 8 and Server 2012.
func Available() error {
	if err := procCreateProfile.Find(); err != nil {
		return fmt.Errorf("this Windows has no AppContainer support: %w", err)
	}
	return nil
}

// CreateProfile creates the AppContainer profile name, or finds the one that
// is there, and returns its SID.
func CreateProfile(name, display string) (*windows.SID, error) {
	if err := Available(); err != nil {
		return nil, err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	d, err := windows.UTF16PtrFromString(display)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	r, _, _ := procCreateProfile.Call(uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(d)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	if r == 0 {
		return ownSID(sid)
	}
	if uint32(r) != hresultAlreadyExists {
		return nil, fmt.Errorf("create the AppContainer profile %s: HRESULT 0x%08x", name, uint32(r))
	}
	return DeriveSID(name)
}

// DeriveSID returns the SID of the AppContainer profile name, whether the
// profile exists or not: it is a hash of the name.
func DeriveSID(name string) (*windows.SID, error) {
	if err := Available(); err != nil {
		return nil, err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	r, _, _ := procDeriveSid.Call(uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(&sid)))
	if r != 0 {
		return nil, fmt.Errorf("derive the SID of the AppContainer profile %s: HRESULT 0x%08x", name, uint32(r))
	}
	return ownSID(sid)
}

// ownSID copies a SID Windows allocated into Go memory and frees Windows'.
func ownSID(sid *windows.SID) (*windows.SID, error) {
	if sid == nil {
		return nil, errors.New("no SID returned")
	}
	defer func() { _ = windows.FreeSid(sid) }()
	return sid.Copy()
}

// DeleteProfile removes the AppContainer profile name. A profile that is not
// there is not an error.
func DeleteProfile(name string) error {
	if err := Available(); err != nil {
		return err
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	r, _, _ := procDeleteProfile.Call(uintptr(unsafe.Pointer(n)))
	if r != 0 && uint32(r) != 0x80070002 { // HRESULT_FROM_WIN32(ERROR_FILE_NOT_FOUND)
		return fmt.Errorf("delete the AppContainer profile %s: HRESULT 0x%08x", name, uint32(r))
	}
	return nil
}

// fileDeleteChild is FILE_DELETE_CHILD.
const fileDeleteChild = 0x40

// mask is the file access an Access gives.
func (a Access) mask() windows.ACCESS_MASK {
	switch a {
	case Read:
		return windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE
	case Modify:
		// Everything but changing the access list or the owner.
		return windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.FILE_GENERIC_EXECUTE |
			windows.DELETE | fileDeleteChild
	}
	return 0
}

// Apply adds g's access entry for sid to g.Path, inherited by files and
// directories below it. The edit is made under the lock in the file lock;
// see lockACL.
func Apply(lock string, g Grant, sid *windows.SID) error {
	return setEntry(lock, g.Path, windows.EXPLICIT_ACCESS{
		AccessPermissions: g.Access.mask(),
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee:           trustee(sid),
	})
}

// ApplyFile adds a read and write entry for sid to the one file at path,
// inherited by nothing: what an AF_UNIX connect needs of a socket file.
func ApplyFile(lock, path string, sid *windows.SID) error {
	return setEntry(lock, path, windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee:           trustee(sid),
	})
}

// Revoke removes every access entry for sid from path. Entries a directory
// passed down are removed with the one they came from, since Windows
// propagates the change. A path that is gone is not an error.
func Revoke(lock, path string, sid *windows.SID) error {
	err := setEntry(lock, path, windows.EXPLICIT_ACCESS{
		AccessMode: windows.REVOKE_ACCESS,
		Trustee:    trustee(sid),
	})
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// A directory whose access list the user cannot change (Program
		// Files, System32) never took the entry, so there is nothing to take
		// back, and failing would keep the instance from being removed.
		if has, herr := HasEntry(path, sid); herr == nil && !has {
			return nil
		}
	}
	return err
}

func trustee(sid *windows.SID) windows.TRUSTEE {
	return windows.TRUSTEE{
		TrusteeForm:  windows.TRUSTEE_IS_SID,
		TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
		TrusteeValue: windows.TrusteeValueFromSID(sid),
	}
}

// LockFile is the name of the file in the store root whose lock serializes
// access list edits; see lockACL.
const LockFile = "acl.lock"

// lockWait bounds the wait for the access list lock. An edit holds it for
// one SetNamedSecurityInfo call, which on a directory propagates the change
// to every file below it and can take a while on a large tree.
var lockWait = 2 * time.Minute

// lockPoll is how often a waiting access list lock retries.
const lockPoll = 25 * time.Millisecond

// ErrLockBusy is wrapped by the error of an access list edit that waited
// lockWait for the lock and did not get it.
var ErrLockBusy = errors.New("the access list lock is busy")

// ErrForeignLock is wrapped by the error for a lock file another user owns.
var ErrForeignLock = errors.New("the lock file is owned by another user")

// lockACL takes the lock on access list edits held in the file lock and
// returns its release. An edit reads a path's whole DACL and writes it back,
// so two hull processes on one path (two runs of an image, a run and an rm
// on a -v directory) would each write a copy that lacks the other's change:
// a grant lost, or a revoked entry back.
//
// lock is LockFile in the store root, so every hull process on the store
// shares it, from any logon session of the user: console, ssh, a service.
// The store root is the user's and is checked to be, so another user can
// neither make the file first nor hold its lock. A named kernel object would
// have to live in Global\ to span sessions, where any user can make it
// first. Two stores of one user have a lock each.
//
// The file is made owner-only, with the token user as its owner; a link in
// its place is refused, and so is a file another user owns (see
// checkLockFile). The lock is LockFileEx on its first byte, which belongs to
// the handle, not to a thread, and goes when the handle is closed, which the
// process's death does too. The wait polls, bounded by lockWait.
func lockACL(lock string) (func(), error) {
	f, err := openLockFile(lock)
	if err != nil {
		return nil, fmt.Errorf("lock the access lists: %w", err)
	}
	h := windows.Handle(f.Fd())
	deadline := time.Now().Add(lockWait)
	for {
		var ol windows.Overlapped
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = f.Close()
			return nil, fmt.Errorf("lock the access lists: %s: %w", lock, err)
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("lock the access lists: %s is still locked after %s by another hull process "+
				"of this user changing an access list: %w", lock, lockWait, ErrLockBusy)
		}
		time.Sleep(lockPoll)
	}
	return func() {
		var ol windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &ol)
		_ = f.Close()
	}, nil
}

// openLockFile opens the lock file at path, making it if it is not there,
// and checks it with checkLockFile. The handle does not share delete, so
// the file cannot be renamed or replaced while it is open.
func openLockFile(path string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	u := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;;FA;;;%s)(A;;FA;;;SY)(A;;FA;;;BA)", u, u))
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, &sa, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if err := checkLockFile(path, h, user.User.Sid); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// checkLockFile refuses an open lock file that is a link or a directory, or
// whose owner lockOwnerAccepted refuses: the owner of a file can rewrite its
// access list and so open it and hold its lock.
func checkLockFile(path string, h windows.Handle, user *windows.SID) error {
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return fmt.Errorf("%s is not a regular file", path)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the owner of %s: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("%s has no owner", path)
	}
	if !lockOwnerAccepted(owner, user, windows.GetCurrentProcessToken().IsElevated()) {
		return fmt.Errorf("%s is owned by %s, not by the current user: %w", path, owner, ErrForeignLock)
	}
	return nil
}

// lockOwnerAccepted is the store's owner rule (store.VerifyOwner): the
// user, or Administrators and SYSTEM when the token is elevated.
func lockOwnerAccepted(owner, user *windows.SID, elevated bool) bool {
	if owner == nil {
		return false
	}
	if owner.Equals(user) {
		return true
	}
	if !elevated {
		return false
	}
	return owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) || owner.IsWellKnown(windows.WinLocalSystemSid)
}

// setEntry merges one explicit entry into path's DACL. The DACL is read and
// written as a whole by path; the entries others have are kept. The read
// and the write are under lockACL(lock).
func setEntry(lock, path string, e windows.EXPLICIT_ACCESS) error {
	unlock, err := lockACL(lock)
	if err != nil {
		return err
	}
	defer unlock()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the access list of %s: %w", path, err)
	}
	old, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read the access list of %s: %w", path, err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{e}, old)
	if err != nil {
		return fmt.Errorf("change the access list of %s: %w", path, err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil); err != nil {
		return fmt.Errorf("change the access list of %s: %w", path, err)
	}
	return nil
}

// HasEntry reports whether path's DACL holds an entry for sid of its own,
// not inherited from above.
func HasEntry(path string, sid *windows.SID) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false, err
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace.Header.AceFlags&windows.INHERITED_ACE != 0 {
			continue
		}
		if (*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(sid) {
			return true, nil
		}
	}
	return false, nil
}

// procThreadAttributeSecurityCapabilities is
// PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES.
const procThreadAttributeSecurityCapabilities = 0x00020009

// procThreadAttributeMitigationPolicy is
// PROC_THREAD_ATTRIBUTE_MITIGATION_POLICY.
const procThreadAttributeMitigationPolicy = 0x00020007

// The process mitigations a process instance starts with, from
// PROCESS_CREATION_MITIGATION_POLICY_*. Each one keeps an ordinary command
// line tool working: no child-process policy, since agents start children;
// no prohibition of dynamic code, which a JIT needs; no win32k lockout,
// which console programs still reach through user32.
const (
	mitigationHeapTerminate     = 1 << 12 // HEAP_TERMINATE_ALWAYS_ON
	mitigationBottomUpASLR      = 1 << 16 // BOTTOM_UP_ASLR_ALWAYS_ON
	mitigationStrictHandles     = 1 << 24 // STRICT_HANDLE_CHECKS_ALWAYS_ON
	mitigationExtensionPoints   = 1 << 32 // EXTENSION_POINT_DISABLE_ALWAYS_ON
	mitigationImageNoRemote     = 1 << 52 // IMAGE_LOAD_NO_REMOTE_ALWAYS_ON
	mitigationImageNoLowLabel   = 1 << 56 // IMAGE_LOAD_NO_LOW_LABEL_ALWAYS_ON
	mitigationImagePreferSystem = 1 << 60 // IMAGE_LOAD_PREFER_SYSTEM32_ALWAYS_ON
)

// Mitigations is the mitigation policy word a process instance starts with.
const Mitigations uint64 = mitigationHeapTerminate | mitigationBottomUpASLR | mitigationStrictHandles |
	mitigationExtensionPoints | mitigationImageNoRemote | mitigationImageNoLowLabel | mitigationImagePreferSystem

// securityCapabilities is SECURITY_CAPABILITIES.
type securityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    uintptr
	CapabilityCount uint32
	Reserved        uint32
}

// Attributes are the process attributes that start a process in the
// AppContainer of SID, with no capabilities, under Mitigations. Keep it alive
// until CreateProcess has returned.
type Attributes struct {
	caps        securityCapabilities
	mitigations uint64
}

// NewAttributes returns the attributes for sid.
func NewAttributes(sid *windows.SID) *Attributes {
	return &Attributes{caps: securityCapabilities{AppContainerSid: sid}, mitigations: Mitigations}
}

// Count is how many attributes Update adds.
func (a *Attributes) Count() uint32 { return 2 }

// Update adds the attributes to list.
func (a *Attributes) Update(list *windows.ProcThreadAttributeListContainer) error {
	if err := list.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&a.caps),
		unsafe.Sizeof(a.caps)); err != nil {
		return fmt.Errorf("AppContainer attribute: %w", err)
	}
	if err := list.Update(procThreadAttributeMitigationPolicy, unsafe.Pointer(&a.mitigations),
		unsafe.Sizeof(a.mitigations)); err != nil {
		return fmt.Errorf("mitigation attribute: %w", err)
	}
	return nil
}

// tokenIsAppContainer is TokenIsAppContainer of TOKEN_INFORMATION_CLASS.
const tokenIsAppContainer = 29

// InAppContainer reports whether this process runs in an AppContainer.
func InAppContainer() (bool, error) {
	var v uint32
	var n uint32
	err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), tokenIsAppContainer,
		(*byte)(unsafe.Pointer(&v)), uint32(unsafe.Sizeof(v)), &n)
	return v != 0, err
}
