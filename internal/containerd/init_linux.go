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

//go:build linux

package containerd

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/brig-sh/hull/internal/procinit"
)

// InitMode is the first process of a process instance.
type InitMode string

const (
	// InitNone runs the command as PID 1.
	InitNone InitMode = "none"
	// InitHull runs hull's init as PID 1, from a read-only bind of a static
	// hull at InitPath. It runs the command, or idles without one.
	InitHull InitMode = "hull"
	// InitURunit runs the image's urunit at URunitPath as PID 1. urunit
	// reboots when its command exits, so it needs a command.
	InitURunit InitMode = "urunit"
)

// InitSpec is the init a process instance runs under.
type InitSpec struct {
	// Mode is which init.
	Mode InitMode
	// Binary is the host path of the static hull InitHull binds in.
	Binary string
	// StatusDir, for InitHull, is a directory of the caller's own, mode
	// 0700, where CreateInstance makes the FIFO the init reports its start
	// through (see openInitStatus). Empty means the run does not wait for
	// the init's status.
	StatusDir string
	// Status is the host path of that FIFO, which CreateInstance sets.
	Status string
	// Idle, for InitHull, runs the init with no command: the image's
	// Entrypoint and Cmd are ignored, and the init idles until it is
	// stopped.
	Idle bool
}

// InitPath is where hull's init is bound in a process instance. /dev is a
// tmpfs runc creates, so the bind adds no file to the image's rootfs.
const InitPath = "/dev/.hull-init"

// URunitPath is where an image that ships urunit has it.
const URunitPath = "/urunit"

// LabelInit is the label that records a process instance's init mode.
const LabelInit = "sh.brig.hull/init"

// LabelIdle is the label, "true", that records a process instance whose
// init runs with no command (InitSpec.Idle).
const LabelIdle = "sh.brig.hull/idle"

// initArgs returns the process args of a process instance whose command is
// command, under spec. An empty command is an error, except under hull's
// init, which then idles.
func initArgs(spec *InitSpec, command []string) ([]string, error) {
	mode := InitNone
	if spec != nil {
		mode = spec.Mode
	}
	switch mode {
	case InitNone:
		if len(command) == 0 {
			return nil, errors.New("a process instance without an init needs a command")
		}
		return command, nil
	case InitHull:
		args := []string{InitPath, procinit.CommandName}
		if spec.Status != "" {
			args = append(args, "--status", InitStatusPath)
		}
		if len(command) > 0 {
			args = append(append(args, "--"), command...)
		}
		return args, nil
	case InitURunit:
		if len(command) == 0 {
			return nil, errors.New("urunit needs a command: it reboots when it has none")
		}
		return append([]string{URunitPath}, command...), nil
	}
	return nil, fmt.Errorf("unknown init %q", mode)
}

// checkInitMountPoints refuses a read-write share among shares that would
// hold a mount point of hull's init, InitPath or InitStatusPath: runc makes
// a bind's mount point where its destination lies, so for a share at /dev
// or / it would create the file in the share's host directory. A read-only
// share is refused at runc's mkdir anyway, and holds nothing of the host's
// then.
func checkInitMountPoints(spec *InitSpec, shares []specs.Mount) error {
	if spec == nil || spec.Mode != InitHull {
		return nil
	}
	points := []string{InitPath}
	if spec.Status != "" {
		points = append(points, InitStatusPath)
	}
	for _, m := range shares {
		if slices.Contains(m.Options, "ro") {
			continue
		}
		dest := path.Clean(m.Destination)
		for _, p := range points {
			if p == dest || strings.HasPrefix(p, strings.TrimSuffix(dest, "/")+"/") {
				return fmt.Errorf("the read-write share %s at %s would hold %s, where hull's init is bound, and "+
					"runc would make that mount point in %s; share it read-only, at another path, or pass --init none",
					m.Source, m.Destination, p, m.Source)
			}
		}
	}
	return nil
}

// initMounts returns the mounts spec adds to a process instance: the bind of
// hull's binary for hull's init, with the bind of its status FIFO when it
// has one, and none for the other modes.
func initMounts(spec *InitSpec) []specs.Mount {
	if spec == nil || spec.Mode != InitHull {
		return nil
	}
	mounts := []specs.Mount{{
		Destination: InitPath,
		Type:        "bind",
		Source:      spec.Binary,
		Options:     []string{"bind", "ro", "rprivate", "nosuid"},
	}}
	if spec.Status != "" {
		mounts = append(mounts, specs.Mount{
			Destination: InitStatusPath,
			Type:        "bind",
			Source:      spec.Status,
			Options:     []string{"bind", "rprivate", "nosuid", "nodev", "noexec"},
		})
	}
	return mounts
}
