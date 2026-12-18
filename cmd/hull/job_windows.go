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

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// An instance's hvi runs inside a Job Object, for two reasons. A foreground
// run's job kills what is in it when hull's last handle to it closes, so
// hvi cannot outlive a hull that was killed. A detached run's job is named,
// and hvi holds the one inheritable handle that keeps the name alive after
// `hull run -d` has exited, so a later hull, from any session, can find the
// instance's processes without a recorded pid.

// jobObjectName is the name of an instance's job: the first 16 hex digits
// of the sha256 of the store root, so two stores cannot collide, and the
// instance id. It is in the Global namespace, so a stop from another
// logon session, SSH being session 0, opens the job the run created.
//
// The root is cleaned and lower-cased first: NTFS paths differ by case
// without naming a different directory.
func jobObjectName(storeRoot, instanceID string) string {
	clean := strings.ToLower(filepath.Clean(storeRoot))
	sum := sha256.Sum256([]byte(clean))
	return fmt.Sprintf(`Global\hull-%s-%s`, hex.EncodeToString(sum[:])[:16], instanceID)
}

// The name of a job is predictable from the store root and the instance id,
// and the Global namespace is shared by every user of the machine. Another
// user could create the name first: hvi would then be put in a job that
// user holds open, whose kill-on-close never fires and which that user can
// terminate. So a job is created with a security descriptor that names this
// user as its owner and lets only this user and SYSTEM open it, a name that
// is already taken is refused rather than joined, and a job opened by name
// is used only when this user owns it.

// errJobExists is createJobObject's error for a name that is already taken.
var errJobExists = errors.New("the job object already exists")

// jobSecurity returns the security descriptor a job is created with: owned
// by the user of this process's token, with a protected DACL that grants
// that user and SYSTEM full access and nobody else anything. The owner is
// the user and not the token's default owner, which for an elevated run is
// Administrators, so a later run of the same user that is not elevated
// still finds the job its own.
func jobSecurity() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := tokenUserSID()
	if err != nil {
		return nil, err
	}
	sid := user.String()
	return windows.SecurityDescriptorFromString(
		fmt.Sprintf("O:%sD:P(A;;GA;;;%s)(A;;GA;;;SY)", sid, sid))
}

// tokenUserSID returns the user of this process's token.
func tokenUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read the user of this process's token: %w", err)
	}
	return tu.User.Sid, nil
}

// createJobObject calls CreateJobObjectW through its proc, because the
// function succeeds for a name that is taken, handing back the job that is
// there, and says so only through the last error, which
// windows.CreateJobObject does not return. A taken name closes that handle
// and returns errJobExists.
func createJobObject(sa *windows.SecurityAttributes, name *uint16) (windows.Handle, error) {
	// The last error is per thread, and CreateJobObjectW is not documented
	// to clear it when it creates a new job: clear it on this thread first
	// so a stale ERROR_ALREADY_EXISTS cannot be read.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_, _, _ = procSetLastError.Call(0)
	r, _, e := procCreateJobObjectW.Call(uintptr(unsafe.Pointer(sa)), uintptr(unsafe.Pointer(name)))
	if r == 0 {
		return 0, e
	}
	job := windows.Handle(r)
	if errors.Is(e, windows.ERROR_ALREADY_EXISTS) {
		_ = windows.CloseHandle(job)
		return 0, errJobExists
	}
	return job, nil
}

// createJob creates the named job. The handle is inheritable, so that a
// caller can hand it to the process it starts; spawnInJob decides whether
// the child gets it. With killOnClose the job ends every process in it
// when the last handle to it is closed.
func createJob(name string, killOnClose bool) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	sd, err := jobSecurity()
	if err != nil {
		return 0, fmt.Errorf("create job object %s: %w", name, err)
	}
	// An instance id is unique within a store, so a job that already has
	// the name is another run's, or another user's, and ending it later
	// would end that run. It is refused, never joined.
	sa := windows.SecurityAttributes{InheritHandle: 1, SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	job, err := createJobObject(&sa, namePtr)
	runtime.KeepAlive(sd)
	switch {
	case errors.Is(err, errJobExists):
		return 0, fmt.Errorf("job object %s already exists: another run owns this instance", name)
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return 0, fmt.Errorf("job object %s already exists and this user cannot open it: "+
			"another user holds the name of this instance's job", name)
	case err != nil:
		return 0, fmt.Errorf("create job object %s: %w", name, err)
	}
	if killOnClose {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			_ = windows.CloseHandle(job)
			return 0, fmt.Errorf("set kill-on-close on job object %s: %w", name, err)
		}
	}
	return job, nil
}

// openJob opens an existing job by name for terminating it and asking
// which processes are in it. It fails with ERROR_FILE_NOT_FOUND when no
// handle to the job is open anywhere any more, and refuses a job this user
// does not own: one another user created under the name may hold
// processes that are not this instance's.
func openJob(name string) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	job, err := openJobObject(jobObjectTerminate|jobObjectQuery|windows.READ_CONTROL, namePtr)
	if err != nil {
		return 0, err
	}
	if err := checkJobOwner(job); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("job object %s: %w", name, err)
	}
	return job, nil
}

// checkJobOwner returns an error unless the owner of job is the user of
// this process's token.
func checkJobOwner(job windows.Handle) error {
	sd, err := windows.GetSecurityInfo(job, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read its owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read its owner: %w", err)
	}
	user, err := tokenUserSID()
	if err != nil {
		return err
	}
	return ownerIsUser(owner, user)
}

// ownerIsUser returns an error unless owner is user.
func ownerIsUser(owner, user *windows.SID) error {
	if owner == nil || !owner.Equals(user) {
		name := "no one"
		if owner != nil {
			name = owner.String()
		}
		return fmt.Errorf("owned by %s, not by this user (%s); not using it", name, user.String())
	}
	return nil
}

// jobHasProcess reports whether pid is in job.
func jobHasProcess(job windows.Handle, pid uint32) (bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return isProcessInJob(h, job)
}

// terminateJob ends every process in the job.
func terminateJob(job windows.Handle, code uint32) error {
	return windows.TerminateJobObject(job, code)
}
