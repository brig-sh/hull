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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/bootassets"
	"github.com/brig-sh/hull/internal/ext4img"
	"github.com/brig-sh/hull/internal/hvicmd"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
)

// rootfsUpperName is the file of an instance's writable overlay layer, an
// ext4 image the guest sees as its second disk.
const rootfsUpperName = "rootfs-upper.ext4"

// rootfsUpperSize is the apparent size of that file. It is sparse, so it
// costs what the guest writes, and it is the size macOS uses.
const rootfsUpperSize = 16 << 30

// guestConsole is the serial console of an x86-64 guest on hvi.
const guestConsole = "ttyS0"

// The markers the boot initrd reads to find its root: the first disk is the
// image's read-only ext4, the second the instance's own writable one.
const (
	lowerRootMarker = "block:disk0:ext4"
	upperRootMarker = "block:disk1"
)

// runCommand is `hull run` on Windows: hull boots the image on hvi and the
// Windows Hypervisor Platform. The image's root is its rootfs.ext4, a
// read-only disk, with a per-instance writable ext4 as an overlay upper.
//
// The macOS flags that have no meaning here are still accepted, hidden, so
// a script that passes one learns which, rather than that it is unknown.
func runCommand() *cli.Command {
	return &cli.Command{
		Name:  "run",
		Usage: "create and run a microVM",
		// urfave/cli splits a slice flag's value on commas unless told not
		// to, and docker does not split one. A comma belongs to the value,
		// as in --env NO_PROXY=a,b or an annotation's value.
		DisableSliceFlagSeparator: true,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:    "detach",
				Aliases: []string{"d"},
				Usage:   "run in background",
			},
			&cli.StringFlag{
				Name:  "net",
				Value: "none",
				Usage: "network mode: only 'none' until the network gateway is ported",
			},
			pullFlag(),
			memFlag(),
			cpusFlag(),
			nameFlag(),
			hostnameFlag(),
			sharedDirFlag(),
			envFdFlag(),
			&cli.StringFlag{
				Name:  "hypervisor",
				Usage: "hypervisor backend: only 'hvi' on Windows (default: hvi)",
			},
			annotationFlag(),
			&cli.BoolFlag{
				Name:  "no-boot-assets",
				Usage: "not supported on Windows: an image never carries its own kernel there",
			},
			envFlag(),
			&cli.StringSliceFlag{
				Name:  "add-host",
				Usage: "add an entry to the guest's /etc/hosts (host:ip, repeatable)",
			},
			&cli.IntFlag{
				Name:  "stop-grace",
				Value: 10,
				Usage: "seconds a foreground run waits for hvi to stop after Ctrl-C before it ends its job",
			},
			&cli.BoolFlag{
				Name:  "wait-ip",
				Usage: "with --detach and a gateway, wait to check the guest took the address it was given",
			},
			&cli.StringFlag{
				Name:  "gateway-sock",
				Usage: "join the user-mode network gateway at this control socket (not ported yet)",
			},
			&cli.StringFlag{
				Name:  "gateway-cidr",
				Usage: "static guest CIDR on the gateway subnet (not ported yet)",
			},
			&cli.StringFlag{
				Name:  "platform",
				Value: ociclient.DefaultPlatform,
				Usage: "image platform to pull",
			},
			isolationFlag(),
		}, append(macOSOnlyRunFlags(), processRunFlags()...)...),
		Action: runInstance,
	}
}

// macOSOnlyRunFlagNames are the run flags of the macOS build that name a
// macOS mechanism: a descriptor passed over exec, the Vz window and Rosetta,
// QEMU, and the choice of how the rootfs is shared.
var macOSOnlyRunFlagNames = []string{"shared-dir-fd", "gui", "gui-title", "rosetta", "qemu-path", "rootfs-type"}

// macOSOnlyRunFlags registers macOSOnlyRunFlagNames, hidden.
func macOSOnlyRunFlags() []cli.Flag {
	var flags []cli.Flag
	for _, name := range macOSOnlyRunFlagNames {
		switch name {
		case "gui", "rosetta":
			flags = append(flags, &cli.BoolFlag{Name: name, Hidden: true, Usage: "macOS only"})
		case "shared-dir-fd":
			flags = append(flags, &cli.StringSliceFlag{Name: name, Hidden: true, Usage: "macOS only"})
		default:
			flags = append(flags, &cli.StringFlag{Name: name, Hidden: true, Usage: "macOS only"})
		}
	}
	return flags
}

// processRunFlags are the process instance flags the macOS and Linux builds
// register. There is no process instance on Windows yet, so each is refused
// by name.
func processRunFlags() []cli.Flag {
	return []cli.Flag{execHostFlag(), execHostDirFlag(), initFlag(), idleFlag()}
}

// checkRunFlags refuses, by name, every flag whose meaning this build does
// not have yet. It runs before anything is created or pulled.
func checkRunFlags(cmd *cli.Command) error {
	iso, err := isolation.Parse(cmd.String("isolation"))
	if err != nil {
		return err
	}
	if iso != isolation.MicroVM {
		return errNotPorted("hull run --isolation " + iso)
	}
	for _, f := range processRunFlags() {
		if name := f.Names()[0]; cmd.IsSet(name) {
			return errNotPorted("hull run --" + name)
		}
	}
	for _, name := range macOSOnlyRunFlagNames {
		if cmd.IsSet(name) {
			return errNotPorted("hull run --" + name)
		}
	}
	if h := cmd.String("hypervisor"); h != "" && h != "hvi" {
		return errNotPorted("hull run --hypervisor " + h)
	}
	if cmd.Bool("no-boot-assets") {
		return errors.New("hull run --no-boot-assets: a run on Windows boots the published boot assets, " +
			"since no image carries a kernel there")
	}
	// The gateway and the share are the next piece of the port.
	for _, name := range []string{"gateway-sock", "gateway-cidr", "wait-ip"} {
		if cmd.IsSet(name) {
			return errNotPorted("hull run --" + name + " (the network gateway)")
		}
	}
	if net := cmd.String("net"); net != "none" {
		return errNotPorted("hull run --net " + net + " (the network gateway)")
	}
	if cmd.IsSet("shared-dir") {
		return errNotPorted("hull run --shared-dir (workspace shares)")
	}
	if !validPullPolicy(cmd.String("pull")) {
		return fmt.Errorf("invalid --pull %q, expected missing, always or never", cmd.String("pull"))
	}
	return nil
}

// checkStoreForHvi refuses a store whose root has a comma in it. Both disks
// of a run, the image's lower and the instance's upper, are files under the
// store, and hvi takes each in a --disk value that it splits on commas with
// no escape, so no run from such a store can start. Checked when the run
// starts, the error names the store and comes before a pull; from
// hvicmd it named one disk, after the pull.
func checkStoreForHvi(root string) error {
	if strings.ContainsRune(root, ',') {
		return fmt.Errorf("the store %s has a comma in its path, and hvi cannot take a disk "+
			"whose path has one: every run from this store would fail. "+
			"Use a store path without a comma (--store-dir)", root)
	}
	return nil
}

func runInstance(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args()
	if args.Len() == 0 {
		return errors.New("image reference required")
	}
	imageRef := args.First()
	if err := checkRunFlags(cmd); err != nil {
		return err
	}
	if info, err := os.Stat(imageRef); err == nil && info.IsDir() {
		if _, err := os.Stat(filepath.Join(imageRef, "config.json")); err == nil {
			return errNotPorted("hull run with a local bundle directory (" + imageRef + ")")
		}
	}
	annotationOverrides, err := parseAnnotationEntries(cmd.StringSlice("annotation"))
	if err != nil {
		return err
	}
	// The two boot annotations name a kernel and an initrd on the host, as on
	// macOS: brig passes them for every image that carries no kernel. They go
	// together, and with neither the run boots the published boot assets.
	bootKernel := annotationOverrides[ociclient.BootKernelAnnotation]
	bootInitrd := annotationOverrides[ociclient.BootInitrdAnnotation]
	if err := checkBootPair(bootKernel, bootInitrd); err != nil {
		return err
	}
	envOverrides, err := resolveEnvEntries(cmd.StringSlice("env"), os.LookupEnv)
	if err != nil {
		return err
	}
	fdEnv, err := resolveEnvFds(cmd.StringSlice("env-fd"))
	if err != nil {
		return err
	}
	envOverrides = append(envOverrides, fdEnv...)
	hostname, err := hostnameOption(cmd)
	if err != nil {
		return err
	}
	hvi, err := hviPath()
	if err != nil {
		return err
	}
	tsc, err := tscKHz()
	if err != nil {
		return err
	}

	instanceName := cmd.String("name")
	if instanceName == "" {
		instanceName = generateID(8)
	}
	if err := store.ValidateInstanceID(instanceName); err != nil {
		return fmt.Errorf("--name: %w", err)
	}

	// Interruption during preparation returns through the cleanup below.
	ctx, stopSignals := notifyRunSignals(ctx)
	defer stopSignals()

	s, err := globalStore(cmd)
	if err != nil {
		return err
	}
	if err := checkStoreForHvi(s.RootDir()); err != nil {
		return err
	}
	client := ociclient.New(s)
	client.InstanceLive = instanceMayHaveVMM

	// Until hvi is started, any failure removes the instance directory
	// again, or a failed run would keep its name for good.
	instanceDir, err := s.CreateInstance(instanceName)
	if err != nil {
		return err
	}
	instanceStarted := false
	defer func() {
		if !instanceStarted {
			if rmErr := store.RemoveTree(instanceDir); rmErr != nil {
				log.WithError(rmErr).Warnf("failed to clean up instance dir %s", instanceDir)
			}
		}
	}()
	// A record with no pid, so the preparation below does not leave a
	// directory that `ps` reports as unreadable.
	if err := s.SaveInstance(&store.InstanceState{
		ID:        instanceName,
		Status:    store.StatusCreating,
		StartTime: time.Now(),
	}); err != nil {
		return fmt.Errorf("failed to record instance before the pull: %w", err)
	}

	bundleDir := s.InstanceBundleDir(instanceName)
	logFile := s.InstanceLogFile(instanceName)
	agentSock := s.InstanceAgentSocket(instanceName)
	if err := checkUnixSocketPath("agent", agentSock); err != nil {
		return err
	}

	imageDigest, err := resolveImageDigest(ctx, client, s, imageRef, cmd.String("pull"), cmd.String("platform"))
	if err != nil {
		return err
	}
	imgConfig, err := client.LoadImageConfig(imageDigest)
	if err != nil {
		return err
	}
	if err := client.GenerateBundle(bundleDir, imageDigest, imgConfig); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	specData, err := os.ReadFile(filepath.Join(bundleDir, "config.json"))
	if err != nil {
		return fmt.Errorf("failed to read OCI spec: %w", err)
	}
	var ociSpec struct {
		Annotations map[string]string `json:"annotations"`
		Hostname    string            `json:"hostname"`
		Process     struct {
			Args []string `json:"args"`
			Env  []string `json:"env"`
		} `json:"process"`
	}
	if err := json.Unmarshal(specData, &ociSpec); err != nil {
		return fmt.Errorf("failed to parse OCI spec: %w", err)
	}
	if hostname != "" {
		ociSpec.Hostname = hostname
	}
	if ociSpec.Annotations == nil {
		ociSpec.Annotations = make(map[string]string)
	}
	for k, v := range annotationOverrides {
		ociSpec.Annotations[k] = v
	}
	if imageCarriesKernel(ociSpec.Annotations) {
		return errNotPorted("hull run of an image that carries its own kernel")
	}
	ociSpec.Process.Env = append(ociSpec.Process.Env, envOverrides...)
	if args.Len() > 1 {
		ociSpec.Process.Args = args.Slice()[1:]
	}
	cmdLine := ociSpec.Process.Args
	if len(cmdLine) == 0 {
		cmdLine = []string{"/bin/sh"}
	}
	// Every run here is a container boot, whose /urunc-env is one variable a
	// line.
	if err := checkLineEnv(ociSpec.Process.Env); err != nil {
		return err
	}

	// The root: the image's read-only ext4 and this instance's own upper.
	lower := filepath.Join(s.ImageDir(imageDigest), store.LowerImageName)
	if _, err := os.Stat(lower); err != nil {
		return fmt.Errorf("the image has no root filesystem to boot: %w", err)
	}
	upper := filepath.Join(instanceDir, rootfsUpperName)
	if err := ext4img.FormatUpper(upper, rootfsUpperSize, ext4img.UpperOptions{}); err != nil {
		return fmt.Errorf("format the writable layer: %w", err)
	}

	// The kernel and initrd are copied into the instance and the copies
	// are checked and booted, so what is verified is what runs.
	storeDir := cmd.String("store-dir")
	hostKernel, hostInitrd := bootKernel, bootInitrd
	if hostKernel == "" {
		hostKernel, hostInitrd, err = bootassets.Ensure(ctx, storeDir)
		if err != nil {
			return fmt.Errorf("a run needs the published boot assets: %w", err)
		}
	}
	if err := checkBootPair(hostKernel, hostInitrd); err != nil {
		return err
	}
	if err := verifyContainerBootAssets(hostKernel, hostInitrd); err != nil {
		return err
	}
	absKernel, err := filepath.Abs(hostKernel)
	if err != nil {
		return fmt.Errorf("resolve boot kernel: %w", err)
	}
	kernelPath, err := stageHostBootFile(absKernel, instanceDir, stagedHostKernelName)
	if err != nil {
		return err
	}
	if err := verifyStagedBootAsset(storeDir, absKernel, kernelPath); err != nil {
		return err
	}
	absInitrd, err := filepath.Abs(hostInitrd)
	if err != nil {
		return fmt.Errorf("resolve boot initrd: %w", err)
	}
	initrdPath, err := stageHostBootFile(absInitrd, instanceDir, stagedHostInitrdName)
	if err != nil {
		return err
	}
	if err := verifyStagedBootAsset(storeDir, absInitrd, initrdPath); err != nil {
		return err
	}

	hosts, err := containerHosts(ociclient.GuestFilesPath(s, imageDigest), cmd.StringSlice("add-host"))
	if err != nil {
		return err
	}
	if err := addContainerBootFiles(initrdPath, containerBootFiles{
		cmdLine:     cmdLine,
		env:         ociSpec.Process.Env,
		rootfsLower: lowerRootMarker,
		rootfsUpper: upperRootMarker,
		epoch:       strconv.FormatInt(time.Now().Unix(), 10) + "\n",
		hosts:       hosts,
		hostname:    ociSpec.Hostname,
	}); err != nil {
		return err
	}

	mac, err := generateMAC(s)
	if err != nil {
		return err
	}
	boot := hvicmd.Boot{
		Path:      hvi,
		Kernel:    kernelPath,
		Initramfs: initrdPath,
		MemMiB:    uint64(cmd.Int("mem")),
		CPUs:      uint(cmd.Int("cpus")),
		Cmdline: hvicmd.ContainerBootCmdline(guestConsole, hvicmd.Net{Hostname: initrdHostname(ociSpec.Hostname)},
			"tsc_early_khz="+strconv.FormatUint(tsc, 10)),
		Disks:     []hvicmd.Disk{{Path: lower, ReadOnly: true}, {Path: upper}},
		AgentSock: agentSock,
	}
	argv, err := boot.Args()
	if err != nil {
		return fmt.Errorf("failed to build VMM command: %w", err)
	}
	state := &store.InstanceState{
		ID:          instanceName,
		ImageDigest: imageDigest,
		LogFile:     logFile,
		BundleDir:   bundleDir,
		MAC:         mac,
		Backend:     "hvi",
	}
	started, err := launchVMM(ctx, cmd, s, state, argv, cmd.Bool("detach"))
	instanceStarted = started
	return err
}
