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
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/containerd/containerd/v2/client"
	contribapparmor "github.com/containerd/containerd/v2/contrib/apparmor"
	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/apparmor"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/internal/isolation"
)

// RuncRuntimeName is the containerd shim a process instance runs under: runc,
// which starts the image's process in namespaces on the host kernel.
const RuncRuntimeName = "io.containerd.runc.v2"

// LabelIsolation holds the isolation a container hull created runs with. It
// is set to process on a process instance only: a microVM container carries
// none, and neither does a container hull did not create, so both read as
// microvm.
const LabelIsolation = "sh.brig.hull/isolation"

// LabelHostShares is set to true on a process instance that binds host
// directories and whose uid 0 would be root on the host, so that hull exec
// refuses to run a command in it as root.
const LabelHostShares = "sh.brig.hull/host-shares"

// containerPlan is what the isolation decides about a container: the shim
// it runs under, its spec annotations and its labels, the spec options the
// isolation adds, whether the spec must name a VM for urunc to boot, the
// user its process runs as, the mounts it gets, and the options of its root
// file system's snapshot.
type containerPlan struct {
	Runtime      string
	Annotations  map[string]string
	Labels       map[string]string
	Extra        []oci.SpecOpts
	CheckBoot    bool
	User         specs.User
	Mounts       []specs.Mount
	SnapshotOpts []snapshots.Opt
}

// isolationPlan returns the plan for a run's container, given the urunc
// annotations the image declares, the digest of the image it runs and the
// user the image names.
//
// A microVM runs under urunc with every urunc key in the spec, and must
// name what urunc boots. A process instance runs under runc, which reads no
// urunc annotation, so the run's annotations go in as given and the image's
// are left out; it has no backend, and its label says what it is, for the
// commands that read it back. It runs as the image's user when that is not
// root, else as the caller (see processUser), and takes the run's shares
// only as a user that is not root on the host (see processMounts). In a
// user namespace it runs as the image's user, root included, and its shares
// are id-mapped (see usernsPlan).
func isolationPlan(cfg RunConfig, image map[string]string, imageDigest string,
	imageUser specs.User) (containerPlan, error) {
	labels := map[string]string{
		LabelName:        cfg.Name,
		LabelImageDigest: imageDigest,
		LabelLogFile:     cfg.LogFile,
		LabelNetwork:     "none",
	}
	switch cfg.Isolation {
	case "", isolation.MicroVM:
		labels[LabelBackend] = cfg.Backend
		return containerPlan{
			Runtime:     RuntimeName,
			Annotations: UruncAnnotations(cfg.Annotations, image),
			Labels:      labels,
			// urunc reads a spec with no linux.seccomp as an unconfined
			// container and starts the monitor without its own syscall
			// filter: hvi gets --no-sandbox, firecracker --no-seccomp.
			// urunc never applies the profile itself (it clears
			// libcontainer's), so the profile's presence is what keeps
			// the monitor's filter on. nerdctl adds this same default
			// profile.
			Extra:     []oci.SpecOpts{seccomp.WithDefaultProfile()},
			CheckBoot: true,
			User:      imageUser,
			Mounts:    cfg.Mounts,
		}, nil
	case isolation.Process:
		// The limits are the cgroup's, and a process instance shares the
		// host's kernel: without them nothing bounds what it takes.
		if cfg.MemoryMB <= 0 || cfg.CPUs <= 0 {
			return containerPlan{}, fmt.Errorf("instance %s: a process instance needs a memory and a CPU limit "+
				"above 0 (memory %d MiB, CPUs %d)", cfg.Name, cfg.MemoryMB, cfg.CPUs)
		}
		labels[LabelIsolation] = isolation.Process
		plan := containerPlan{
			Runtime:     RuncRuntimeName,
			Annotations: maps.Clone(cfg.Annotations),
			Labels:      labels,
		}
		var err error
		if cfg.Userns.On {
			err = usernsPlan(&plan, cfg, imageUser)
		} else {
			err = hostIDsPlan(&plan, cfg, imageUser)
		}
		if err != nil {
			return containerPlan{}, err
		}
		if cfg.Init != nil {
			labels[LabelInit] = string(cfg.Init.Mode)
			if cfg.Init.Mode == InitHull && cfg.Init.Idle {
				labels[LabelIdle] = "true"
			}
			if err := checkInitMountPoints(cfg.Init, cfg.Mounts); err != nil {
				return containerPlan{}, fmt.Errorf("instance %s: %w", cfg.Name, err)
			}
			plan.Mounts = append(plan.Mounts, initMounts(cfg.Init)...)
		}
		if cfg.ExecHost != nil {
			labels[LabelExecHost] = cfg.ExecHost.Path
			labels[LabelExecHostDigest] = cfg.ExecHost.Digest
			if cfg.ExecHost.Dir != "" {
				labels[LabelExecHostDir] = cfg.ExecHost.Dir
			}
			plan.Mounts = append(plan.Mounts, execHostMount(cfg.ExecHost, cfg.Userns, plan.User))
		}
		return plan, nil
	}
	return containerPlan{}, fmt.Errorf("instance %s: %w %q", cfg.Name, isolation.ErrUnknown, cfg.Isolation)
}

// hostIDsPlan fills in plan for a process instance without a user
// namespace, whose ids are the host's.
func hostIDsPlan(plan *containerPlan, cfg RunConfig, imageUser specs.User) error {
	caller := Caller{}
	if cfg.Caller != nil {
		caller = *cfg.Caller
	}
	user := processUser(imageUser, caller)
	hostRoot := user.UID == 0 && !caller.Rootless
	mounts, err := processMounts(cfg.Name, cfg.Mounts, hostRoot)
	if err != nil {
		return err
	}
	if len(mounts) > 0 && !caller.Rootless {
		plan.Labels[LabelHostShares] = "true"
	}
	plan.Labels[LabelUserns] = "off"
	if cfg.Userns.Reason != "" {
		plan.Labels[LabelUsernsReason] = cfg.Userns.Reason
	}
	plan.Extra = processSpecOpts(cfg.MemoryMB, user.UID != 0)
	plan.User = user
	plan.Mounts = mounts
	return nil
}

// usernsRootCaps are the capabilities of a process instance that runs as
// root in its user namespace: what apt, dpkg and apk need to install
// packages, and the bind of a port below 1024. They act only on what the
// user namespace owns. containerd's default set also has CAP_NET_RAW,
// CAP_MKNOD, CAP_AUDIT_WRITE, CAP_SETPCAP and CAP_SYS_CHROOT, which an
// install does not need.
var usernsRootCaps = []string{
	"CAP_CHOWN",
	"CAP_DAC_OVERRIDE",
	"CAP_FOWNER",
	"CAP_FSETID",
	"CAP_KILL",
	"CAP_NET_BIND_SERVICE",
	"CAP_SETFCAP",
	"CAP_SETGID",
	"CAP_SETUID",
}

// usernsPlan fills in plan for a process instance in the user namespace
// cfg.Userns. It runs as the image's user, root included, since its root is
// a subordinate id on the host. Its root file system is remapped to the
// namespace's ids. Each share is an id-mapped bind (see
// Userns.MountMappings), so the invoking user's files read as the process's
// own.
//
// A share is a plain bind, which leaves the mounts below its source out, so
// ro alone makes all of it read-only.
func usernsPlan(plan *containerPlan, cfg RunConfig, imageUser specs.User) error {
	u := cfg.Userns
	if imageUser.UID >= UsernsSize || imageUser.GID >= UsernsSize {
		return fmt.Errorf("instance %s: the image runs as %d:%d, and its user namespace maps ids 0 to %d only",
			cfg.Name, imageUser.UID, imageUser.GID, UsernsSize-1)
	}
	var caps []string
	if imageUser.UID == 0 {
		caps = usernsRootCaps
	}
	plan.Labels[LabelUserns] = "on"
	plan.Extra = append([]oci.SpecOpts{
		oci.WithUserNamespace(u.UIDMappings(), u.GIDMappings()),
		oci.WithCapabilities(caps),
	}, processSpecOpts(cfg.MemoryMB, false)...)
	plan.User = imageUser
	for _, m := range cfg.Mounts {
		mode := "rw"
		if slices.Contains(m.Options, "ro") {
			mode = "ro"
		}
		m.Type = "bind"
		m.Options = []string{"bind", "rprivate", mode}
		m.UIDMappings, m.GIDMappings = u.MountMappings(imageUser.UID, imageUser.GID)
		plan.Mounts = append(plan.Mounts, m)
	}
	plan.SnapshotOpts = []snapshots.Opt{client.WithUserNSRemapperLabels(u.UIDMappings(), u.GIDMappings())}
	return nil
}

// execHostMount returns the bind of an --exec-host binary: the file alone,
// or its --exec-host-dir directory when it has one, read-only at the same
// path, and id-mapped as a share is in a user namespace.
func execHostMount(e *ExecHost, u Userns, user specs.User) specs.Mount {
	src := e.Path
	if e.Dir != "" {
		src = e.Dir
	}
	m := specs.Mount{
		Destination: src,
		Type:        "bind",
		Source:      src,
		Options:     []string{"bind", "rprivate", "ro", "nosuid", "nodev"},
	}
	if u.On {
		m.UIDMappings, m.GIDMappings = u.MountMappings(user.UID, user.GID)
	}
	return m
}

// apparmorSupported, geteuidFn and apparmorProfileOpt are seams, so a test
// checks which AppArmor option processSpecOpts selects without a host that
// enforces AppArmor and without loading a profile.
var (
	apparmorSupported  = apparmor.HostSupports
	geteuidFn          = os.Geteuid
	apparmorProfileOpt = contribapparmor.WithDefaultProfile
)

// apparmorProfile is the name of the profile a process instance runs
// under: containerd's default profile, generated and loaded under this name
// when no profile of the name is loaded yet.
const apparmorProfile = "hull-default"

// ProcessPidsLimit is the most processes and threads a process instance may
// hold at once, set in its pids cgroup.
const ProcessPidsLimit = 4096

// processSpecOpts returns the spec options that confine a process
// instance beyond containerd's default spec.
//
// The default spec already drops every capability outside containerd's
// default set, sets no_new_privs, and masks or makes read-only the /proc
// and /sys paths that reach the host, so only the syscall filter and
// AppArmor are added, and with noCapabilities, for a process that does not
// run as root, the removal of every capability. The filter is containerd's
// default seccomp profile, the one nerdctl and docker apply; it allows
// syscalls by the process's capabilities, so it comes after the option
// that changes them.
//
// containerd leaves its default set in the spec of a process that is not
// root, and runc sets it as the bounding, permitted and effective sets
// before the process's execve. The kernel then clears the permitted and
// effective sets of a uid other than 0, and no_new_privs keeps a file's
// capabilities from adding any back, so the process ends with none either
// way. The spec says so itself rather than rely on that, and a hull exec
// as root in such an instance gets none either.
//
// AppArmor applies only where the host enforces it, and loading the
// profile with apparmor_parser takes root: without root the option fails
// the run rather than leave it out, so hull adds it only as root, as
// nerdctl does.
func processSpecOpts(memoryMB int, noCapabilities bool) []oci.SpecOpts {
	var opts []oci.SpecOpts
	if noCapabilities {
		opts = append(opts, oci.WithCapabilities(nil))
	}
	// A pids cgroup limit too, which a microVM has no need of: its guest
	// kernel holds every process it forks. Without one, a fork bomb in a
	// process instance fills the host's process table. And no swap past the
	// memory limit, for the same reason: memory.swap.max is left at max
	// otherwise, and the process pushes what the limit stops into the host's
	// swap. A cgroup v1 host without swap accounting has no memsw file for
	// runc to write, and the run would fail on it; such a host takes only the
	// memory limit, as docker does there.
	opts = append(opts,
		seccomp.WithDefaultProfile(),
		oci.WithPidsLimit(ProcessPidsLimit),
		withMemoryNoSwap(int64(memoryMB)*1024*1024, swapAccountingFn()),
	)
	if apparmorSupported() && geteuidFn() == 0 {
		opts = append(opts, apparmorProfileOpt(apparmorProfile))
	}
	return opts
}

// withMemoryNoSwap sets the memory limit to limit bytes and, when the host
// accounts swap, memory plus swap to the same, so the container gets no swap.
// runc writes memory.swap.max as their difference on cgroup v2, 0 here, and
// memory.memsw.limit_in_bytes as the sum on v1.
func withMemoryNoSwap(limit int64, swapAccounting bool) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Linux == nil {
			s.Linux = &specs.Linux{}
		}
		if s.Linux.Resources == nil {
			s.Linux.Resources = &specs.LinuxResources{}
		}
		if s.Linux.Resources.Memory == nil {
			s.Linux.Resources.Memory = &specs.LinuxMemory{}
		}
		s.Linux.Resources.Memory.Limit = &limit
		if swapAccounting {
			swap := limit
			s.Linux.Resources.Memory.Swap = &swap
		}
		return nil
	}
}

// swapAccountingFn is hostSwapAccounting, a seam so a test takes either
// branch on any host.
var swapAccountingFn = hostSwapAccounting

// hostSwapAccounting reports whether runc can limit the swap of a container
// here: on cgroup v2, where it writes memory.swap.max and leaves it alone on
// a kernel without swap accounting, and on cgroup v1 only when the memory
// controller has the memsw files, which a kernel booted with swapaccount=0 or
// built without swap accounting lacks.
func hostSwapAccounting() bool {
	var st unix.Statfs_t
	if err := unix.Statfs("/sys/fs/cgroup", &st); err == nil && st.Type == unix.CGROUP2_SUPER_MAGIC {
		return true
	}
	_, err := os.Stat("/sys/fs/cgroup/memory/memory.memsw.limit_in_bytes")
	return err == nil
}
