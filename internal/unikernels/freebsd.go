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

package unikernels

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	FreeBSDUnikernel string = "freebsd"
	freebsdRootBlock string = "/dev/vtbd0"
	freeBSDufs       string = "ufs"
	p9MountTag       string = "fs0"
)

// ErrFreeBSDUrunit refuses a FreeBSD guest whose init is urunit. urunit
// reads its configuration from a raw virtio-blk device after the root's,
// and hull attaches no such device.
var ErrFreeBSDUrunit = errors.New("freebsd: urunit as init needs its configuration block device, which hull does not attach")

// FreeBSD renders the boot arguments of a FreeBSD guest that runs the
// container's own command as init. On the PVH boot mode every name=value
// token becomes a kernel environment variable. The arguments must not
// contain commas, which delimit the tokens.
type FreeBSD struct {
	InitPath    string
	RootFsType  string
	BlockFsType string
}

func (f *FreeBSD) CommandString() (string, error) {
	var params []string

	if f.RootFsType == "9pfs" {
		params = append(params, "vfs.root.mountfrom=p9fs:"+p9MountTag)
	} else {
		params = append(params, "vfs.root.mountfrom="+f.BlockFsType+":"+freebsdRootBlock)
	}

	if f.InitPath != "" {
		params = append(params, "init_path="+f.InitPath)
	}

	return strings.Join(params, " "), nil
}

func (f *FreeBSD) SupportsBlock() bool {
	return true
}

func (f *FreeBSD) SupportsFS(fsType string) bool {
	switch fsType {
	case "ext2":
		return true
	case "9pfs":
		return true
	default:
		return false
	}
}

func (f *FreeBSD) Init(data Params) error {
	if usesUrunit(data.CmdLine) {
		return ErrFreeBSDUrunit
	}
	// init_path is the first command token verbatim. FreeBSD starts init
	// without arguments, so the rest of the command does not reach it.
	if len(data.CmdLine) > 0 {
		f.InitPath = data.CmdLine[0]
	}
	f.RootFsType = data.RootfsType
	switch f.RootFsType {
	case "block":
		f.BlockFsType = freeBSDufs
	case "9pfs":
		// The root is served over 9p and needs no block filesystem type.
	default:
		return fmt.Errorf("freebsd: unsupported rootfs type %q: only block and 9pfs are supported", f.RootFsType)
	}

	return nil
}

// usesUrunit reports whether the container's command is urunit.
func usesUrunit(cmdLine []string) bool {
	return len(cmdLine) > 0 && filepath.Base(cmdLine[0]) == "urunit"
}

func newFreeBSD() *FreeBSD {
	return new(FreeBSD)
}
