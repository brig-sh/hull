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

// Package hvicmd builds the hvi command line for a hull microVM. It is
// pure and has no OS dependency, so the Windows run path and the tests on
// every OS share it. The argument order and the refusals follow urunc's
// HviDarwin.BuildExecCmd, which builds the same line for hull on macOS.
package hvicmd

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Disk is one virtio-blk disk. Its position in Boot.Disks is its serial,
// disk<N>, which the boot initrd finds it by.
type Disk struct {
	Path     string
	ReadOnly bool
}

// Share is one virtio-fs export.
type Share struct {
	Tag      string
	Path     string
	ReadOnly bool
	// UID and GID are the owner the export presents. Both zero leaves hvi's
	// default, root.
	UID, GID uint32
}

// Boot is what hvi needs to boot one Linux guest.
type Boot struct {
	// Path is hvi itself, argument zero.
	Path      string
	Kernel    string
	Initramfs string
	MemMiB    uint64
	CPUs      uint
	Cmdline   string
	Disks     []Disk
	Shares    []Share
	// NetGateway is the AF_UNIX stream socket of hull's network gateway.
	NetGateway string
	NetMAC     string
	// AgentSock is the AF_UNIX socket hvi serves the guest agent on.
	AgentSock string
	// NoSandbox passes --no-sandbox, which starts hvi without its
	// lockdown. A run leaves it off: hvi locks itself down by default.
	NoSandbox bool
}

// DefaultMemMiB is the memory a guest gets when Boot.MemMiB is zero.
const DefaultMemMiB = 256

// Args returns the command line, Path first.
func (b Boot) Args() ([]string, error) {
	if b.Path == "" {
		return nil, errors.New("hvi: no hvi binary path")
	}
	if b.Kernel == "" {
		return nil, errors.New("hvi: no kernel image to boot")
	}
	mem := b.MemMiB
	if mem == 0 {
		mem = DefaultMemMiB
	}
	cpus := b.CPUs
	if cpus == 0 {
		cpus = 1
	}
	cmd := []string{
		b.Path, "boot",
		"--kernel", b.Kernel,
		"--mem-mib", strconv.FormatUint(mem, 10),
		"--cpus", strconv.FormatUint(uint64(cpus), 10),
	}
	if b.Initramfs != "" {
		cmd = append(cmd, "--initramfs", b.Initramfs)
	}
	if b.Cmdline != "" {
		cmd = append(cmd, "--cmdline", b.Cmdline)
	}
	disks, err := diskArgs(b.Disks)
	if err != nil {
		return nil, err
	}
	cmd = append(cmd, disks...)
	seen := make(map[string]bool)
	for _, sh := range b.Shares {
		if sh.Path == "" || sh.Tag == "" {
			return nil, errors.New("hvi virtio-fs exports require a path and tag")
		}
		// The option string is split on commas, with no escape, so a comma
		// in either value would be read as the start of the next option.
		if strings.ContainsRune(sh.Path, ',') || strings.ContainsRune(sh.Tag, ',') {
			return nil, fmt.Errorf("hvi virtio-fs export %q at %q: a comma cannot be passed in --fs", sh.Tag, sh.Path)
		}
		if seen[sh.Tag] {
			return nil, fmt.Errorf("duplicate hvi virtio-fs tag %q", sh.Tag)
		}
		seen[sh.Tag] = true
		export := "tag=" + sh.Tag + ",path=" + sh.Path
		if sh.ReadOnly {
			export += ",readonly=on"
		}
		if sh.UID != 0 || sh.GID != 0 {
			export += ",uid=" + strconv.FormatUint(uint64(sh.UID), 10) +
				",gid=" + strconv.FormatUint(uint64(sh.GID), 10)
		}
		cmd = append(cmd, "--fs", export)
	}
	if b.NetGateway != "" {
		cmd = append(cmd, "--net-gateway", b.NetGateway)
	}
	if b.NetMAC != "" {
		cmd = append(cmd, "--net-mac", b.NetMAC)
	}
	if b.AgentSock != "" {
		cmd = append(cmd, "--agent-sock", b.AgentSock)
	}
	if b.NoSandbox {
		cmd = append(cmd, "--no-sandbox")
	}
	return cmd, nil
}

// diskArgs returns one --disk path=<p>[,readonly=on],serial=disk<N> per
// disk, in order. A disk with no path and a path listed twice are refused,
// since either would shift the serials of the disks after it.
func diskArgs(disks []Disk) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for i, d := range disks {
		if d.Path == "" {
			return nil, fmt.Errorf("hvi: block device %d has no path", i)
		}
		if seen[d.Path] {
			return nil, fmt.Errorf("hvi: duplicate block device %q", d.Path)
		}
		seen[d.Path] = true
		if strings.ContainsRune(d.Path, ',') {
			return nil, fmt.Errorf("hvi: block device %q: a comma cannot be passed in --disk", d.Path)
		}
		spec := "path=" + d.Path
		if d.ReadOnly {
			spec += ",readonly=on"
		}
		spec += ",serial=disk" + strconv.Itoa(i)
		out = append(out, "--disk", spec)
	}
	return out, nil
}
