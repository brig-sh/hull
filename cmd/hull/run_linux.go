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

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/identifiers"
	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/bootassets"
	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/imageplatform"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

// defaultHypervisor is the monitor a plain image boots on. The
// brig-standalone-linux bundle ships no qemu, which is the monitor urunc
// picks when none is named. It ships cloud-hypervisor in every release, and
// hvi only from v0.1.0-rc21, so hvi is not the default.
const defaultHypervisor = "cloud-hypervisor"

func runCommand() *cli.Command {
	return &cli.Command{
		Name:  "run",
		Usage: "create and run an instance",
		// urfave/cli splits a slice flag's value on commas unless told not
		// to, and docker does not split one. A comma belongs to the value,
		// as in --env NO_PROXY=a,b or an annotation's value.
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "detach",
				Aliases: []string{"d"},
				Usage:   "run in background (required on Linux)",
			},
			&cli.StringFlag{
				Name:  "net",
				Value: "none",
				Usage: "network mode: 'none' (default) or 'shared': the CNI network named bridge, or with --gateway-sock the gateway",
			},
			pullFlag(),
			memFlag(),
			cpusFlag(),
			nameFlag(),
			hostnameFlag(),
			sharedDirFlag(),
			&cli.StringFlag{
				Name:  "hypervisor",
				Usage: "urunc monitor to boot with, such as 'cloud-hypervisor' (default: from the image, else cloud-hypervisor for a plain image)",
			},
			annotationFlag(),
			&cli.BoolFlag{
				Name:  "no-boot-assets",
				Usage: "do not boot a generic kernel and initrd: the image or --annotation must name a whole unikernel",
			},
			envFlag(),
			&cli.StringSliceFlag{
				Name:  "env-file",
				Usage: "read environment variables from a file of KEY=VALUE lines, or bare KEYs to inherit; --env wins over it (repeatable)",
			},
			envFdFlag(),
			&cli.StringFlag{
				Name:  "gateway-sock",
				Usage: "join the user-mode network gateway at this control socket, as on macOS (a microVM on hvi, or a process instance through a tap)",
			},
			&cli.StringFlag{
				Name:  "gateway-cidr",
				Usage: "static guest CIDR on the gateway subnet, e.g. 10.87.0.10/24 (requires --gateway-sock)",
			},
			&cli.StringFlag{
				Name:  "snapshotter",
				Usage: "containerd snapshotter for the instance's root filesystem, such as 'devmapper' (default: the namespace's)",
			},
			isolationFlag(),
			execHostFlag(),
			execHostDirFlag(),
			initFlag(),
			usernsFlag(),
			idleFlag(),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return runInstance(ctx, cmd)
		},
	}
}

func runInstance(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args()
	if args.Len() == 0 {
		return errors.New("image reference required")
	}
	imageRef := args.First()
	// No attach yet: the console goes to the log file, and the run returns
	// once the instance has started.
	if !cmd.Bool("detach") {
		return errors.New("hull run on Linux needs --detach: it cannot attach to the console yet")
	}
	pullPolicy := cmd.String("pull")
	if !validPullPolicy(pullPolicy) {
		return fmt.Errorf("invalid --pull %q, expected missing, always or never", pullPolicy)
	}
	iso, err := isolation.Parse(cmd.String("isolation"))
	if err != nil {
		return err
	}
	process := iso == isolation.Process
	annotations, err := parseAnnotationEntries(cmd.StringSlice("annotation"))
	if err != nil {
		return err
	}
	err = checkRunIsolation(cmd, iso, annotations)
	if err != nil {
		return err
	}
	err = checkGatewayAnnotations(annotations)
	if err != nil {
		return err
	}
	hypervisor := cmd.String("hypervisor")
	if hypervisor != "" {
		err = checkMonitor(hypervisor)
		if err != nil {
			return fmt.Errorf("--hypervisor %s: %w", hypervisor, err)
		}
	}
	onGateway := cmd.String("gateway-sock") != "" || cmd.String("gateway-cidr") != ""
	// The run names its monitor before the pull only with --hypervisor or
	// --annotation. One the image names is checked after the pull.
	named := hypervisor
	if named == "" {
		named = annotations[ociclient.HypervisorAnnotation]
	}
	if onGateway && named != "" {
		err = checkGatewayMonitor(named)
		if err != nil {
			return err
		}
	}
	fdEnv, err := resolveEnvFds(cmd.StringSlice("env-fd"))
	if err != nil {
		return err
	}
	env, err := runEnv(cmd.StringSlice("env-file"), cmd.StringSlice("env"), fdEnv, os.LookupEnv)
	if err != nil {
		return err
	}
	mounts, err := sharedDirMounts(cmd.StringSlice("shared-dir"))
	if err != nil {
		return err
	}
	name := cmd.String("name")
	hostname, err := hostnameOption(cmd)
	if err != nil {
		return err
	}
	if name == "" {
		name = generateID(8)
	}
	err = containerd.ValidateName(name)
	if err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	err = containerd.ValidateRunNamespace(containerd.ResolveNamespace(cmd.String("namespace")))
	if err != nil {
		return err
	}
	platform, err := imageplatform.Parse(defaultPlatform)
	if err != nil {
		return err
	}
	// A process instance runs as whoever ran hull, or as the image's user,
	// in a user namespace when the host can map one (see planProcess).
	var proc processPlan
	if process {
		proc, err = planProcess(cmd.String("exec-host"), cmd.String("exec-host-dir"), cmd.String("userns"), mounts)
		if err != nil {
			return err
		}
	}
	// Before the daemon is dialled and the image pulled: a network that
	// cannot be found fails the run at once.
	namespace := containerd.ResolveNamespace(cmd.String("namespace"))
	var network *containerd.Network
	switch {
	case onGateway && process:
		network, err = processGatewayNetwork(cmd.String("net"), cmd.String("gateway-sock"), cmd.String("gateway-cidr"),
			namespace, name)
	case onGateway:
		network, err = gatewayNetwork(cmd.String("net"), cmd.String("gateway-sock"), cmd.String("gateway-cidr"),
			namespace, name, annotations)
	default:
		network, err = runNetwork(ctx, cmd.String("net"), namespace, name)
	}
	if err != nil {
		return err
	}
	if network != nil {
		err = checkNetworkShares(mounts)
		if err != nil {
			return err
		}
	}

	c, err := connectContainerd(ctx, cmd)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if process {
		err = proc.checkDaemon(ctx, c, cmd.String("snapshotter"))
		if err != nil {
			return err
		}
		if proc.execHost != nil {
			dirs, err := containerd.DaemonDirs(ctx, c)
			if err != nil {
				return fmt.Errorf("--exec-host: %w", err)
			}
			err = checkExecHostDaemonDirs(cmd.String("exec-host"), proc.execHost, dirs)
			if err != nil {
				return err
			}
		}
	}

	img, err := containerd.ImageForRun(ctx, c, imageRef, pullPolicy, platform, cmd.String("snapshotter"), cmd.ErrWriter)
	if err != nil {
		return err
	}
	image, err := containerd.LoadRunImage(ctx, img)
	if err != nil {
		return err
	}
	if process {
		err = proc.checkImageUser(image.Config)
		if err != nil {
			return err
		}
		if proc.mode == containerd.UsernsAuto && !proc.userns.On {
			_, _ = fmt.Fprintf(cmd.ErrWriter, "notice: instance %s runs without a user namespace: %s\n",
				name, proc.userns.Reason)
		}
	}

	// A process instance boots nothing: runc starts the image's process on
	// the host kernel, so there is no monitor to plan or check, no kernel
	// or initrd to verify, and no urunc rule for shares to apply.
	backend := ""
	var initSpec *containerd.InitSpec
	if process {
		// An idle run has no command: the image's Entrypoint and Cmd are
		// ignored (checkIdle refuses one the run gives).
		idle := cmd.Bool("idle")
		hasCommand := !idle && (proc.execHost != nil || args.Len() > 1 ||
			len(image.Config.Entrypoint) > 0 || len(image.Config.Cmd) > 0)
		var notice string
		// Without a user namespace the init runs as the image's user, not
		// as the caller, and needs the execute bit for that user.
		runAs := proc.caller
		if !proc.userns.On {
			runAs.UID, runAs.GID = containerd.HostRunUser(image.Config, proc.caller)
		}
		initSpec, notice, err = processInit(cmd.String("init"), hasCommand, idle, runAs, proc.userns.On)
		if err != nil {
			return err
		}
		if notice != "" {
			_, _ = fmt.Fprintf(cmd.ErrWriter, "notice: instance %s: %s\n", name, notice)
		}
	} else {
		backend, err = planMicroVM(ctx, cmd, c, image, annotations, hypervisor, mounts, onGateway)
		if err != nil {
			return err
		}
	}

	logFile, err := instanceLogFile(namespace, name)
	if err != nil {
		return err
	}
	// hull's init reports whether it executed the command through a FIFO
	// in the log's directory, which only its owner enters, so a command
	// that cannot be executed fails the run as it does without an init.
	if initSpec != nil && initSpec.Mode == containerd.InitHull {
		initSpec.StatusDir = filepath.Dir(logFile)
	}
	lock := &logDirLock{dir: filepath.Dir(logFile)}
	err = lock.Lock()
	if err != nil {
		return err
	}
	defer lock.Unlock()
	var booted []string
	checkStarted := func(ctx context.Context, task client.Task) error {
		var err error
		if process {
			booted, err = checkProcessStarted(ctx, task)
		} else {
			booted, err = checkBooted(ctx, task, backend, onGateway)
		}
		return err
	}
	cmdLineFile, cmdLineTmp := cmdLineFilesOf(logFile)
	var caller *containerd.Caller
	if process {
		caller = &proc.caller
	}
	err = recheckExecHost(name, proc.execHost)
	if err != nil {
		return err
	}
	err = createInstance(ctx, c, image, containerd.RunConfig{
		Name:     name,
		Hostname: hostname,
		Args:     args.Tail(),
		Env:      env,
		// The defaults size a microVM's guest, and a process instance takes
		// the same values as its cgroup limits, given or not, and refused at
		// 0 or less: it shares the host's kernel, and without a limit nothing
		// bounds what it takes.
		MemoryMB:     int(cmd.Int("mem")),
		CPUs:         int(cmd.Int("cpus")),
		Annotations:  annotations,
		Backend:      backend,
		Isolation:    iso,
		LogFile:      logFile,
		Snapshotter:  cmd.String("snapshotter"),
		Network:      network,
		Mounts:       mounts,
		Caller:       caller,
		Init:         initSpec,
		Userns:       proc.userns,
		ExecHost:     proc.execHost,
		CheckStarted: checkStarted,
		Lock:         lock,
		// The arguments an earlier instance of the name left go once the
		// name is this instance's: a task that ends before urunc starts
		// the monitor leaves none to replace them with.
		Files: []string{cmdLineFile, cmdLineTmp},
	})
	if errdefs.IsAlreadyExists(err) {
		return fmt.Errorf("%w: %s", store.ErrInstanceExists, name)
	}
	if !process && errors.Is(err, containerd.ErrNotVM) {
		return fmt.Errorf("%w. Give the unikernel type, monitor and binary with --annotation. "+
			"An image that is not a unikernel boots a generic kernel when neither --no-boot-assets "+
			"nor a %s annotation is given", err, ociclient.UnikernelBinaryAnnotation)
	}
	if err != nil {
		return err
	}
	// createInstance returns with the lock held again and the name still
	// this instance's, so the record cannot land on a later run's.
	if booted != nil {
		err = recordCmdLine(cmdLineFile, cmdLineTmp, booted)
		if err != nil {
			_, _ = fmt.Fprintf(cmd.ErrWriter, "warning: could not record the monitor's command line, so hull inspect "+
				"shows none for %s: %v\n", name, err)
		}
	}
	_, err = fmt.Fprintln(cmd.Writer, name)
	return err
}

// checkRunIsolation refuses, before the daemon is dialled, the flags a run
// of isolation iso has no use for. --exec-host, --exec-host-dir, --init and
// --userns shape a process instance, and a microVM run refuses them by name. A process
// instance runs under runc, which boots nothing and reads no urunc
// annotation, so the flags that choose or shape a boot are refused by name.
func checkRunIsolation(cmd *cli.Command, iso string, annotations map[string]string) error {
	if iso != isolation.Process {
		for _, name := range []string{"exec-host", "exec-host-dir", "init", "userns", "idle"} {
			if cmd.IsSet(name) {
				return fmt.Errorf("--%s needs --isolation process", name)
			}
		}
		return nil
	}
	if cmd.IsSet("exec-host-dir") && !cmd.IsSet("exec-host") {
		return errors.New("--exec-host-dir needs --exec-host, the binary it holds")
	}
	_, err := parseInitMode(cmd.String("init"))
	if err != nil {
		return err
	}
	err = checkIdle(cmd)
	if err != nil {
		return err
	}
	_, err = containerd.ParseUsernsMode(cmd.String("userns"))
	if err != nil {
		return err
	}
	if cmd.String("hypervisor") != "" {
		return fmt.Errorf("--hypervisor %s: a process instance runs under runc, which boots no monitor",
			cmd.String("hypervisor"))
	}
	if cmd.Bool("no-boot-assets") {
		return errors.New("--no-boot-assets: a process instance runs under runc, which boots no kernel")
	}
	// The two are the instance's cgroup limits, and the only bound on what
	// it takes from the host: a run cannot turn them off.
	for _, name := range []string{"mem", "cpus"} {
		if v := cmd.Int(name); v <= 0 {
			return fmt.Errorf("--%s %d: a process instance's cgroup limit must be above 0", name, v)
		}
	}
	keys := make([]string, 0, len(annotations))
	for k := range annotations {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.HasPrefix(k, uruncAnnotationPrefix) {
			return fmt.Errorf("--annotation %s: a process instance runs under runc, which reads no urunc annotation", k)
		}
	}
	return nil
}

// processPlan is what a process run decides before it dials the daemon:
// who ran hull, the user namespace as far as the host says, and the
// --exec-host binary, with its --exec-host-dir directory.
type processPlan struct {
	caller   containerd.Caller
	mode     containerd.UsernsMode
	userns   containerd.Userns
	execHost *containerd.ExecHost
}

// planProcess resolves the --exec-host binary at execHost, when given, with
// its --exec-host-dir directory execHostDir, and probes the host for the
// user namespace --userns mode asks for. The probe checks the file systems
// of the shares in mounts and of what the instance binds of the binary.
// --userns on refuses a host that cannot map one.
func planProcess(execHost, execHostDir, mode string, mounts []specs.Mount) (processPlan, error) {
	var p processPlan
	var err error
	p.mode, err = containerd.ParseUsernsMode(mode)
	if err != nil {
		return processPlan{}, err
	}
	binds := make([]string, 0, len(mounts)+1)
	for _, m := range mounts {
		binds = append(binds, m.Source)
	}
	if execHost != "" {
		p.execHost, err = resolveLinuxExecHost(execHost, execHostDir, mounts)
		if err != nil {
			return processPlan{}, err
		}
		if p.execHost.Dir != "" {
			binds = append(binds, p.execHost.Dir)
		} else {
			binds = append(binds, p.execHost.Path)
		}
	}
	p.caller = callerOfRun()
	if p.mode == containerd.UsernsOff {
		p.userns = containerd.Userns{Reason: "--userns off"}
		return p, nil
	}
	p.userns = containerd.ProbeUserns(p.caller, binds)
	return p, containerd.RequireUserns(p.mode, p.userns)
}

// checkDaemon turns the user namespace off when the daemon behind c cannot
// run it with snapshotter, and refuses that under --userns on.
func (p *processPlan) checkDaemon(ctx context.Context, c *client.Client, snapshotter string) error {
	if p.mode == containerd.UsernsOff {
		return nil
	}
	p.userns = containerd.CheckUsernsDaemon(ctx, c, snapshotter, p.userns)
	return containerd.RequireUserns(p.mode, p.userns)
}

// checkImageUser turns the user namespace off for an image whose user or
// group is an id the namespace does not map, and refuses that under
// --userns on. The namespace maps ids 0 to UsernsSize-1 alone; such an image
// runs as its own ids on the host instead, as without a user namespace. An
// image user hull cannot read is left to the run, which fails on it.
func (p *processPlan) checkImageUser(config ocispec.ImageConfig) error {
	if !p.userns.On {
		return nil
	}
	uid, gid, err := containerd.ImageUser(config)
	if err != nil || (uid < containerd.UsernsSize && gid < containerd.UsernsSize) {
		return nil
	}
	p.userns = containerd.Userns{
		HostUID: p.caller.UID,
		HostGID: p.caller.GID,
		Reason: fmt.Sprintf("the image runs as uid %d, gid %d, and the user namespace maps ids 0 to %d only",
			uid, gid, containerd.UsernsSize-1),
	}
	return containerd.RequireUserns(p.mode, p.userns)
}

// processInit returns the init of a process instance for the --init mode
// (see resolveLinuxInit), and a notice for the run to print, or "". hull's
// init is this hull, which must be a static binary the instance's user can
// run: the user the instance runs as in the host's ids, or any user in a
// user namespace. idle is --idle, which needs hull's init and runs it with
// no command; checkIdle has refused an --init other than auto and hull.
func processInit(mode string, hasCommand, idle bool, caller containerd.Caller,
	userns bool) (*containerd.InitSpec, string, error) {
	path, binErr := initExecutable()
	if binErr == nil {
		view := viewHost
		switch {
		case userns:
			view = viewUserns
		case caller.Rootless:
			view = viewRootless
		}
		binErr = staticLinuxBinary(path, caller.UID, caller.GID, view)
	}
	if idle && binErr != nil {
		return nil, "", fmt.Errorf("--idle needs hull's init, which cannot run: %w", binErr)
	}
	spec, notice, err := resolveLinuxInit(mode, hasCommand, binErr)
	if err != nil {
		return nil, "", err
	}
	if spec.Mode == containerd.InitHull {
		spec.Binary = path
		spec.Idle = idle
	}
	return &spec, notice, nil
}

// uruncAnnotationPrefix starts the key of every annotation urunc reads.
const uruncAnnotationPrefix = "com.urunc.unikernel."

// planMicroVM decides and checks how a microVM run boots, once its image is
// loaded: the monitor, the kernel and initrd, the shares and the gateway's
// monitor. It records the boot in annotations and returns the monitor.
func planMicroVM(ctx context.Context, cmd *cli.Command, c *client.Client, image containerd.RunImage,
	annotations map[string]string, hypervisor string, mounts []specs.Mount, onGateway bool) (string, error) {
	if hypervisor != "" {
		annotations[ociclient.HypervisorAnnotation] = hypervisor
	}
	if onGateway {
		defaultGatewayMonitor(annotations, image.Urunc)
	}
	backend, err := planBoot(annotations, image.Urunc, cmd.Bool("no-boot-assets"), genericBootAssets)
	if err != nil {
		return "", err
	}
	// The image or --annotation may name the monitor too.
	if backend != "" {
		err = checkMonitor(backend)
		if err != nil {
			return "", fmt.Errorf("%s=%s: %w", ociclient.HypervisorAnnotation, backend, err)
		}
	}
	if len(mounts) > 0 {
		snapshotter, err := containerd.ResolveSnapshotter(ctx, c, cmd.String("snapshotter"))
		if err != nil {
			return "", err
		}
		err = containerd.CheckShares(containerd.UruncAnnotations(annotations, image.Urunc), snapshotter)
		if err != nil {
			return "", err
		}
	}
	if onGateway {
		err = checkGatewayMonitor(backend)
		if err != nil {
			return "", err
		}
		warnGatewayUser(cmd.ErrWriter, image.Config, annotations[containerd.NetSocketAnnotation],
			containerd.RootlessKitStateDir() != "")
	}
	err = absBootFiles(annotations)
	if err != nil {
		return "", err
	}
	err = verifyBootFiles(annotations[ociclient.BootKernelAnnotation], annotations[ociclient.BootInitrdAnnotation])
	if err != nil {
		return "", err
	}
	return backend, nil
}

// planBoot decides how a run boots and records it in annotations, the run's
// own urunc annotations, given the image's. It returns the monitor the run
// boots on, or "" when neither names one.
//
// An image that names no unikernel binary, in its annotations or the
// run's, boots the kernel and initrd generic returns, the way brig boots
// one, unless noBootAssets says not to or the run names its own.
// urunc boots a host kernel on qemu when no monitor is named, and the
// bundle ships no qemu, so such a boot defaults to cloud-hypervisor.
//
// A boot with a kernel and initrd is a Linux guest, so its unikernel type
// defaults to linux, as macOS's unikernelFamily has it. The bundle's urunc
// would fill the type in itself, but a urunc that does not leaves the
// spec invalid and runs the container with runc, so the spec names it.
func planBoot(annotations, image map[string]string, noBootAssets bool,
	generic func() (kernel, initrd string, err error)) (backend string, err error) {
	spec := containerd.UruncAnnotations(annotations, image)
	containerBoot := spec[ociclient.BootKernelAnnotation] != "" || spec[ociclient.BootInitrdAnnotation] != ""
	if !containerBoot && spec[ociclient.UnikernelBinaryAnnotation] == "" && !noBootAssets {
		kernel, initrd, err := generic()
		if err != nil {
			return "", fmt.Errorf("this image carries no kernel, so it needs a generic kernel and initrd: %w", err)
		}
		annotations[ociclient.BootKernelAnnotation] = kernel
		annotations[ociclient.BootInitrdAnnotation] = initrd
		containerBoot = true
	}
	if containerBoot && spec[ociclient.UnikernelTypeAnnotation] == "" {
		annotations[ociclient.UnikernelTypeAnnotation] = "linux"
	}
	backend = spec[ociclient.HypervisorAnnotation]
	if backend == "" && containerBoot {
		backend = defaultHypervisor
		annotations[ociclient.HypervisorAnnotation] = backend
	}
	return backend, nil
}

// checkMonitor refuses a monitor urunc would refuse only when the task is
// created, after the container and its snapshot exist.
func checkMonitor(name string) error {
	if name == "vz" {
		return errors.New("macOS only. On Linux urunc boots the instance, with a monitor such as cloud-hypervisor")
	}
	if !slices.Contains(containerd.Monitors, name) {
		return fmt.Errorf("urunc has no such monitor, only %s", strings.Join(containerd.Monitors, ", "))
	}
	return nil
}

// absBootFiles makes the run's boot kernel and initrd absolute. urunc takes
// only absolute paths, and refuses others when the task is created, after
// the container exists; the shim would otherwise open a relative one from
// its own working directory.
func absBootFiles(annotations map[string]string) error {
	for _, k := range []string{ociclient.BootKernelAnnotation, ociclient.BootInitrdAnnotation} {
		if annotations[k] == "" {
			continue
		}
		abs, err := filepath.Abs(annotations[k])
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		annotations[k] = abs
	}
	return nil
}

// verifyBootFiles checks the kernel and initrd a run boots, however the run
// arrived at them, and refuses half a pair, both as macOS does. A file in a
// runtime bundle's directory is checked against the bundle's SHA256SUMS.
// Any other is checked as macOS checks it, against the provenance record
// `hull assets pull` writes beside it, with a warning when there is none.
// Each file is checked on its own, so a bundle's kernel is checked against
// the bundle even beside an initrd from elsewhere.
func verifyBootFiles(kernel, initrd string) error {
	err := checkBootPair(kernel, initrd)
	if err != nil {
		return err
	}
	if kernel == "" {
		return nil
	}
	ok, err := bootassets.VerifyBundleFile(kernel)
	if err != nil {
		return err
	}
	if ok {
		kernel = ""
	}
	ok, err = bootassets.VerifyBundleFile(initrd)
	if err != nil {
		return err
	}
	if ok {
		initrd = ""
	}
	// verifyContainerBootAssets skips an empty path, so a file the bundle's
	// SHA256SUMS vouched for is not looked for in a provenance record too.
	return verifyContainerBootAssets(kernel, initrd)
}

// createInstance creates and starts the instance a run describes. A
// variable, so tests can see the configuration a run arrives at without
// booting a VM.
var createInstance = containerd.CreateInstance

// callerOfRun is who a process instance runs as. A variable, so a test run
// as root picks the caller a run under sudo would have.
var callerOfRun = containerd.CallerOfRun

// bundleGuest finds the runtime bundle's guest files. A variable, so tests
// can stand in for a host with no bundle installed.
var bundleGuest = bootassets.BundleGuest

// genericBootAssets returns the kernel and initrd a plain image boots: the
// runtime bundle's, or the local build HULL_BOOT_ASSETS names.
//
// It never falls back to the boot assets `hull assets pull` fetches from
// ghcr.io/brig-sh/boot-assets, nor fetches them. The linux-amd64 initrd
// published there does not boot under the bundle's urunc: the guest reports
// that it cannot find the container's command. Should a published bundle
// boot under urunc on Linux, this is where the fallback would go.
func genericBootAssets() (kernel, initrd string, err error) {
	kernel, initrd, ok, err := bundleGuest()
	if err != nil || ok {
		return kernel, initrd, err
	}
	if os.Getenv("HULL_BOOT_ASSETS") != "" {
		return bootassets.Check("")
	}
	return "", "", fmt.Errorf("no %s and %s are installed, and hull on Linux does not fetch them. "+
		"Install the brig-standalone-linux bundle, which ships them, point HULL_BOOT_ASSETS at a "+
		"directory that holds them, or pass their paths with --annotation %s=<path> and "+
		"--annotation %s=<path>",
		bootassets.KernelName(), bootassets.InitrdName,
		ociclient.BootKernelAnnotation, ociclient.BootInitrdAnnotation)
}

// instanceLogFile returns where the console of instance id in namespace is
// written, and creates its directory.
func instanceLogFile(namespace, id string) (string, error) {
	path, err := instanceLogPath(namespace, id)
	if err != nil {
		return "", err
	}
	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return "", fmt.Errorf("create the log directory: %w", err)
	}
	return path, nil
}

// rootLogDir is where root's instance logs go. A variable, so tests run as
// root can point it at a directory of their own.
var rootLogDir = "/var/log/hull"

// lockLogDir takes an exclusive lock on dir, a namespace's log directory,
// and returns what releases it.
//
// hull run holds it from creating an instance until the instance's task
// has started, which is after its shim has opened its log, and again from
// the end of its check that the task booted a VM until it returns; it lets
// go during the check, which can take a minute. hull rm holds it from
// removing an instance until its log is gone. A run of a name whose old
// instance rm has removed, but whose old log it has not, would otherwise
// have its new log deleted by that rm. It
// also keeps two runs of one name from both getting past
// containerd.CreateInstance's first check of the name, after which the
// second check fails one of them, and often both. The lock is flock(2)'s,
// so it goes when the process does.
func lockLogDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil
}

// logDirLock is lockLogDir's lock as containerd.CreateInstance releases
// and takes it again. Unlock does nothing when the lock is not held, so a
// caller can defer it whether or not a Lock after a release failed.
type logDirLock struct {
	dir    string
	unlock func()
}

func (l *logDirLock) Lock() error {
	unlock, err := lockLogDir(l.dir)
	if err != nil {
		return err
	}
	l.unlock = unlock
	return nil
}

func (l *logDirLock) Unlock() {
	if l.unlock != nil {
		l.unlock()
		l.unlock = nil
	}
}

// instanceLogPath returns where the console of instance id in namespace is
// written. Root's logs go under rootLogDir; anyone else's under
// $XDG_STATE_HOME/hull, or ~/.local/state/hull, so a rootless daemon's shim,
// which runs as the same user, can write them.
//
// The namespace and the id are path elements, so each is checked here: a
// namespace such as ../x would put the log, and the directory run creates
// and rm locks, outside base. connectContainerd refuses such a namespace
// and the commands refuse such an id, both before they get here, but the
// path must not depend on that order.
func instanceLogPath(namespace, id string) (string, error) {
	err := identifiers.Validate(namespace)
	if err != nil {
		return "", fmt.Errorf("invalid containerd namespace: %w", err)
	}
	err = store.ValidateInstanceID(id)
	if err != nil {
		return "", err
	}
	base := rootLogDir
	if os.Geteuid() != 0 {
		state := os.Getenv("XDG_STATE_HOME")
		if !filepath.IsAbs(state) {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("find the log directory: %w", err)
			}
			state = filepath.Join(home, ".local", "state")
		}
		base = filepath.Join(state, "hull")
	}
	return filepath.Join(base, namespace, id+".log"), nil
}
