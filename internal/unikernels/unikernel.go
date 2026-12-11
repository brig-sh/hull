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

// Package unikernels renders the guest kernel command lines hull builds: a
// generic container boot's, and the command lines of the Unikraft, Rumprun,
// MirageOS, Mewz, Hermit and FreeBSD guest families. It is the part of
// urunc's package of the same name that hull uses.
package unikernels

import (
	"errors"
)

var ErrNotSupportedUnikernel = errors.New("unikernel is not supported")

// Unikernel renders the command line of one guest family.
type Unikernel interface {
	Init(Params) error
	CommandString() (string, error)
	SupportsBlock() bool
	SupportsFS(string) bool
}

// Params holds the data a family's command line is rendered from.
type Params struct {
	CmdLine    []string // The application's arguments
	EnvVars    []string // The environment variables provided by the image
	Version    string   // The version of the unikernel
	RootfsType string   // The type of rootfs (block, initrd, 9pfs, virtiofs)
	IP         string   // The guest's address; empty means no network
	Mask       string   // The guest's netmask; empty also means no network to Rumprun, MirageOS and Hermit
	Gateway    string   // The guest's gateway
}

// New returns the family unikernelType. A generic container boot is not a
// family New returns: its command line comes from Linux.
func New(unikernelType string) (Unikernel, error) {
	switch unikernelType {
	case RumprunUnikernel:
		return newRumprun(), nil
	case UnikraftUnikernel:
		return newUnikraft(), nil
	case MirageUnikernel:
		return newMirage(), nil
	case MewzUnikernel:
		return newMewz(), nil
	case HermitUnikernel:
		return newHermit(), nil
	case FreeBSDUnikernel:
		return newFreeBSD(), nil
	default:
		return nil, ErrNotSupportedUnikernel
	}
}
