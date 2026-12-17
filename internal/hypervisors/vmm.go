// Copyright (c) 2023-2026, Nubificus LTD
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package hypervisors builds the command lines of the monitors hull starts
// on macOS: QEMU with HVF, Virtualization.framework through vz-runner, and
// hvi on Hypervisor.framework. It is the darwin part of urunc's package of
// the same name, trimmed to what hull uses.
package hypervisors

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
)

const DefaultMemory uint64 = 256 // The default memory for every hypervisor: 256 MB

type VmmType string

const (
	QemuVmm   VmmType = "qemu"
	VzVmm     VmmType = "vz"
	HviVmm    VmmType = "hvi"
	HviBinary string  = "hvi"
)

// VMM builds the argv of one monitor and prepares the host for it.
type VMM interface {
	// BuildExecCmd builds and validates the VMM command arguments without
	// executing. The returned slice contains the command path as the first
	// element followed by arguments.
	BuildExecCmd(args ExecArgs) ([]string, error)
	// PreExec performs any monitor-specific setup that must happen after
	// BuildExecCmd succeeds but before the monitor starts.
	PreExec(args ExecArgs) error
}

// NewVMM builds the monitor vmmType.
func NewVMM(vmmType VmmType) (VMM, error) {
	switch vmmType {
	case QemuVmm:
		if !IsHVFAvailable() {
			return nil, errors.New("HVF acceleration not available on this system (requires Apple Silicon)")
		}
		p, err := darwinQemuPath()
		if err != nil {
			return nil, err
		}
		return NewQemuDarwin(p), nil
	case VzVmm:
		v := NewVzDarwin()
		if err := v.Ok(); err != nil {
			return nil, err
		}
		return v, nil
	case HviVmm:
		p, err := darwinHviPath()
		if err != nil {
			return nil, err
		}
		return NewHviDarwin(p), nil
	}
	return nil, fmt.Errorf("vmm \"%s\" is not supported", vmmType)
}

// IsHVFAvailable reports whether Hypervisor.framework acceleration is usable
// (Apple Silicon).
func IsHVFAvailable() bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"
}

// qemuCandidates are the paths darwinQemuPath tries before PATH: a re-signed
// copy in /usr/local/bin, once needed for the hypervisor entitlement. None may
// sit in a directory any local user can write to, such as /tmp.
var qemuCandidates = []string{
	"/usr/local/bin/qemu-system-aarch64",
}

// lookPath is exec.LookPath, replaced in tests.
var lookPath = exec.LookPath

// darwinQemuPath resolves the qemu-system-aarch64 binary: the first of
// qemuCandidates that is a file in a directory other users cannot write to,
// then PATH.
func darwinQemuPath() (string, error) {
	for _, candidate := range qemuCandidates {
		dir, err := os.Stat(filepath.Dir(candidate))
		if err != nil || dir.Mode().Perm()&0o002 != 0 {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	p, err := lookPath("qemu-system-aarch64")
	if err != nil {
		return "", errors.New("qemu-system-aarch64 not found in PATH; install with: brew install qemu")
	}
	return p, nil
}

// DarwinHviPath is the hvi NewVMM starts for the hvi backend.
func DarwinHviPath() (string, error) { return darwinHviPath() }

// darwinHviPath resolves the hvi binary: an executable hvi next to the
// running binary (where hull bundles its signed helpers, as it does
// vz-runner) first, then PATH.
func darwinHviPath() (string, error) {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), HviBinary)
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	if p, err := exec.LookPath(HviBinary); err == nil {
		return p, nil
	}
	return "", errors.New("hvi not found next to the executable or in PATH")
}

func bytesToMiB(bytes uint64) uint64 {
	const bytesInMiB = 1024 * 1024
	return bytes / bytesInMiB
}

func bytesToMB(bytes uint64) uint64 {
	const bytesInMB = 1000 * 1000
	return bytes / bytesInMB
}

func BytesToStringMB(argMem uint64) string {
	stringMem := strconv.FormatUint(DefaultMemory, 10)
	if argMem != 0 {
		userMem := bytesToMB(argMem)
		// Check for too low memory
		if userMem == 0 {
			userMem = DefaultMemory
		}
		stringMem = strconv.FormatUint(userMem, 10)
	}

	return stringMem
}
