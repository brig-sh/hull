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

//go:build darwin || windows

package main

import (
	"fmt"
	"strings"

	"github.com/brig-sh/hull/internal/initrd"
)

// containerBootFiles is what a container boot tells the boot initrd's init,
// one /urunc-* file each. An empty string or false leaves its file out.
type containerBootFiles struct {
	cmdLine     []string // /urunc-cmd, one argument a line
	env         []string // /urunc-env, one KEY=VALUE a line
	mounts      string   // /urunc-mounts: tag, guest path and mode of each share
	overlay     bool     // /urunc-overlay, a tmpfs upper over the root
	rootfsLower string   // /urunc-rootfs-lower
	rootfsUpper string   // /urunc-rootfs-upper
	resolver    string   // /urunc-resolv.conf, the nameserver's address
	epoch       string   // /urunc-epoch, the host's time to seed the guest clock
	hosts       string   // /urunc-hosts
	hostname    string   // /urunc-hostname, when initrdHostname takes it
	rosetta     bool     // /urunc-rosetta
}

// addContainerBootFiles appends f to the boot initrd at initrdPath. The
// names, the contents and their order are the guest contract the init in
// the published boot initrd reads, so every OS writes them through here.
func addContainerBootFiles(initrdPath string, f containerBootFiles) error {
	if err := initrd.AddFileToInitrd(initrdPath, strings.Join(f.cmdLine, "\n")+"\n", "/urunc-cmd"); err != nil {
		return fmt.Errorf("add OCI command to boot initrd: %w", err)
	}
	if err := initrd.AddFileToInitrd(initrdPath, strings.Join(f.env, "\n")+"\n", "/urunc-env"); err != nil {
		return fmt.Errorf("add OCI environment to boot initrd: %w", err)
	}
	if f.mounts != "" {
		if err := initrd.AddFileToInitrd(initrdPath, f.mounts, "/urunc-mounts"); err != nil {
			return fmt.Errorf("add virtio-fs shares to boot initrd: %w", err)
		}
	}
	if f.overlay {
		if err := initrd.AddFileToInitrd(initrdPath, "true\n", "/urunc-overlay"); err != nil {
			return fmt.Errorf("select a tmpfs overlay over the rootfs in boot initrd: %w", err)
		}
	}
	if f.rootfsLower != "" {
		if err := initrd.AddFileToInitrd(initrdPath, f.rootfsLower+"\n", "/urunc-rootfs-lower"); err != nil {
			return fmt.Errorf("select overlay lower layer in boot initrd: %w", err)
		}
	}
	if f.rootfsUpper != "" {
		if err := initrd.AddFileToInitrd(initrdPath, f.rootfsUpper+"\n", "/urunc-rootfs-upper"); err != nil {
			return fmt.Errorf("select overlay upper layer in boot initrd: %w", err)
		}
	}
	if f.resolver != "" {
		if err := initrd.AddFileToInitrd(initrdPath, "nameserver "+f.resolver+"\n", "/urunc-resolv.conf"); err != nil {
			return fmt.Errorf("add resolver to boot initrd: %w", err)
		}
	}
	if f.epoch != "" {
		if err := initrd.AddFileToInitrd(initrdPath, f.epoch, "/urunc-epoch"); err != nil {
			return fmt.Errorf("add boot time to boot initrd: %w", err)
		}
	}
	if f.hosts != "" {
		if err := initrd.AddFileToInitrd(initrdPath, f.hosts, "/urunc-hosts"); err != nil {
			return fmt.Errorf("add hosts file to boot initrd: %w", err)
		}
	}
	if name := initrdHostname(f.hostname); name != "" {
		if err := initrd.AddFileToInitrd(initrdPath, name+"\n", "/urunc-hostname"); err != nil {
			return fmt.Errorf("add hostname to boot initrd: %w", err)
		}
	} else if f.hostname != "" {
		log.Warnf("Host name %q is not one DNS label of letters, digits and '-'; the guest keeps its default", f.hostname)
	}
	if f.rosetta {
		if err := initrd.AddFileToInitrd(initrdPath, "true\n", "/urunc-rosetta"); err != nil {
			return fmt.Errorf("enable Rosetta in boot initrd: %w", err)
		}
	}
	return nil
}
