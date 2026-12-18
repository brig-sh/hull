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

// Package isolation names the substrates an instance can run on and the
// boundary each one puts between the workload and the host.
//
// A microVM runs the image under its own guest kernel. A process instance
// runs it as a host process: on macOS under Seatbelt, on Linux under runc, on
// Windows in an AppContainer. The second shares the host kernel, and
// BoundaryOf says so in what inspect prints, so nobody reads one for the
// other.
package isolation

import (
	"errors"
	"fmt"
)

const (
	// MicroVM is the default: the image boots as a VM.
	MicroVM = "microvm"
	// Process runs the image as a sandboxed process on the host kernel.
	Process = "process"
)

// ErrUnknown is a recorded isolation this hull does not know. A newer hull
// may have written it, and acting on such a record as a microVM would signal
// or delete something this hull does not understand.
var ErrUnknown = errors.New("unknown isolation")

// Parse reads the --isolation flag. An empty value is the default.
func Parse(flag string) (string, error) {
	switch flag {
	case "", MicroVM:
		return MicroVM, nil
	case Process:
		return Process, nil
	}
	return "", fmt.Errorf("--isolation %q: want microvm or process", flag)
}

// OfRecord reads the isolation an instance record carries. A record from
// before the field existed carries none and is a microVM.
func OfRecord(recorded string) (string, error) {
	switch recorded {
	case "":
		return MicroVM, nil
	case MicroVM, Process:
		return recorded, nil
	}
	return "", fmt.Errorf("%w %q: this hull knows microvm and process; a newer hull may have written the record",
		ErrUnknown, recorded)
}

// Boundary describes what separates an instance from the host, as inspect
// prints it.
type Boundary struct {
	// Type is microVM or process.
	Type string `json:"type"`
	// SharedKernel is true when the workload runs on the host's kernel.
	SharedKernel bool `json:"sharedKernel"`
	// Mechanism names what enforces the boundary.
	Mechanism string `json:"mechanism"`
	// Note says what the boundary does not cover, when that needs saying.
	Note string `json:"note,omitempty"`
}

// sharedKernelNote is the one sentence every process boundary carries.
const sharedKernelNote = "the process shares the host kernel; a kernel bug reachable by an unprivileged process is an escape"

// BoundaryOf returns the boundary of an instance of isolation iso on goos.
// An isolation it does not know returns the zero Boundary; callers reach it
// only through Parse or OfRecord, which refuse one.
func BoundaryOf(iso, goos string) Boundary {
	switch iso {
	case MicroVM:
		return Boundary{Type: "microVM", SharedKernel: false, Mechanism: "a guest kernel under a hypervisor"}
	case Process:
		b := Boundary{Type: "process", SharedKernel: true, Note: sharedKernelNote}
		switch goos {
		case "darwin":
			b.Mechanism = "a host process under Seatbelt (sandbox-exec)"
		case "linux":
			b.Mechanism = "a host process under runc with containerd's default seccomp profile, capability set, " +
				"no_new_privs, masked paths and, when the host enforces it as root, AppArmor"
		case "windows":
			b.Mechanism = "a host process in an AppContainer with no capabilities, its tree held by a job object"
		default:
			b.Mechanism = "a host process"
		}
		return b
	}
	return Boundary{}
}
