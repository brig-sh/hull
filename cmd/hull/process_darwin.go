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

//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/internal/seatbelt"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"
)

// processPlatform is the only image platform a process instance runs: the
// one this Mac executes natively.
func processPlatform() string {
	return "darwin/" + runtime.GOARCH
}

// processRefusedFlags are the run flags that describe a VM and mean nothing
// to a process on the host. Each is refused by name when it is set, so a
// run never quietly drops something the caller asked for.
var processRefusedFlags = []string{
	"hypervisor", "qemu-path", "rootfs-type", "gui", "gui-title",
	"rosetta", "shared-dir", "shared-dir-fd", "add-host", "annotation", "no-boot-assets", "wait-ip",
	"stop-grace",
}

// processOnlyFlags are the run flags only a process instance takes.
var processOnlyFlags = []string{"allow-loopback-port", "volume", "exec-host", "init", "idle"}

// checkProcessRunFlags refuses a flag the isolation cannot honour, naming it,
// before anything is pulled or created.
func checkProcessRunFlags(cmd *cli.Command) error {
	if cmd.IsSet("exec-host-dir") {
		return errors.New("--exec-host-dir is Linux only: on macOS a process instance reads the " +
			"--exec-host binary's directory already")
	}
	iso, err := isolation.Parse(cmd.String("isolation"))
	if err != nil {
		return err
	}
	if iso != isolation.Process {
		for _, name := range processOnlyFlags {
			if cmd.IsSet(name) {
				return fmt.Errorf("--%s needs --isolation process", name)
			}
		}
		return nil
	}
	if netMode := cmd.String("net"); netMode != "none" {
		return fmt.Errorf("--net %s: a process instance has no network device; it reaches only "+
			"the loopback ports --allow-loopback-port names", netMode)
	}
	for _, name := range processRefusedFlags {
		if cmd.IsSet(name) {
			return fmt.Errorf("--%s: a process instance is not a VM, so it has no use for this flag", name)
		}
	}
	if cmd.IsSet("gateway-cidr") {
		return errors.New("--gateway-cidr: a process instance on macOS joins the gateway as a proxy member " +
			"and has no address on its subnet")
	}
	mode, err := parseInitMode(cmd.String("init"))
	if err != nil {
		return err
	}
	if mode == initURunit {
		return errors.New("--init urunit: urunit is the init of Linux images; a process instance on macOS " +
			"runs hull's init or none")
	}
	if mode == initNone && cmd.String("gateway-sock") != "" {
		return errInitNoneGateway
	}
	if err := checkIdle(cmd); err != nil {
		return err
	}
	if cmd.IsSet("hostname") {
		return errors.New("--hostname: a process instance keeps the host's name")
	}
	// macOS has no cgroup to hold a process to a memory or CPU budget, and
	// a limit that is accepted and not enforced is worse than none.
	for _, name := range []string{"mem", "cpus"} {
		if cmd.IsSet(name) {
			return fmt.Errorf("--%s: macOS has no way to limit a process instance's %s; "+
				"run it as a microVM for a limit", name, map[string]string{"mem": "memory", "cpus": "CPUs"}[name])
		}
	}
	if cmd.IsSet("platform") && cmd.String("platform") != processPlatform() {
		return fmt.Errorf("--platform %s: a process instance runs only %s images", cmd.String("platform"), processPlatform())
	}
	return nil
}

// realVolume resolves one -v value to the real directory a process instance
// may use, and whether it is read-only.
//
// The path is checked as given before it is resolved: it has no "..", and no
// component the user could replace holds a symlink, which is any component
// at or below the first directory whose parent the user can write. Such a
// link can be swapped for another between this check and the process's own
// open, and the profile would then allow back a directory nobody named. A
// link the user cannot replace, as /tmp or /var, is followed.
//
// A volume inside the store is refused: the store holds the other instances
// and the images, which a process instance reaches only as the run allows.
func realVolume(storeRoot, spec string) (path string, ro bool, err error) {
	raw, _, _ := strings.Cut(spec, ":")
	if slices.Contains(strings.Split(raw, "/"), "..") {
		return "", false, fmt.Errorf("-v %s: a volume path cannot hold a .. component", spec)
	}
	host, ro, err := parseVolumeSpec(spec)
	if err != nil {
		return "", false, err
	}
	if err := refuseReplaceableLink(spec, host); err != nil {
		return "", false, err
	}
	// The real path in the case the volume stores it: a check against the
	// store or a closed root, and the profile's rule, compare that one.
	real, err := realPathUnder(host)
	if err != nil {
		return "", false, fmt.Errorf("-v %s: %w", spec, err)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", false, fmt.Errorf("-v %s: %w", spec, err)
	}
	if !fi.IsDir() {
		return "", false, fmt.Errorf("-v %s: not a directory", spec)
	}
	// The name given and the real path must still be the same directory,
	// opened through a root that follows no link out of it.
	root, err := os.OpenRoot(real)
	if err != nil {
		return "", false, fmt.Errorf("-v %s: %w", spec, err)
	}
	rootFi, err := root.Stat(".")
	_ = root.Close()
	if err != nil {
		return "", false, fmt.Errorf("-v %s: %w", spec, err)
	}
	if hostFi, err := os.Stat(host); err != nil || !os.SameFile(rootFi, hostFi) {
		return "", false, fmt.Errorf("-v %s: the path changed while hull resolved it", spec)
	}
	storeReal, err := realPathUnder(storeRoot)
	if err != nil {
		return "", false, fmt.Errorf("store %s: %w", storeRoot, err)
	}
	if samePathFold(real, storeReal) || pathUnder(storeReal, real) {
		return "", false, fmt.Errorf("-v %s: a volume cannot be inside the store", spec)
	}
	return real, ro, nil
}

// refuseReplaceableLink walks host from the root and refuses a symlink at or
// below the first component whose parent directory the user can write.
func refuseReplaceableLink(spec, host string) error {
	replaceable := false
	p := "/"
	for _, part := range strings.Split(strings.TrimPrefix(host, "/"), "/") {
		if part == "" {
			continue
		}
		parent := p
		p = filepath.Join(p, part)
		if !replaceable && unix.Access(parent, unix.W_OK) == nil {
			replaceable = true
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("-v %s: %w", spec, err)
		}
		if replaceable && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("-v %s: %s is a symlink in a directory you can write; give the real path", spec, p)
		}
	}
	return nil
}

// pathUnder reports whether p lies strictly below root, ignoring case as the
// default APFS volume does. Both are clean, absolute paths.
func pathUnder(root, p string) bool {
	cr, cp := pathComponents(root), pathComponents(p)
	return len(cp) > len(cr) && slices.EqualFunc(cr, cp[:len(cr)], strings.EqualFold)
}

// checkImagePlatform refuses an image that is not built for want. A single
// manifest is pulled whatever its config says, so the config is the last
// word on what the image is.
func checkImagePlatform(cfg *v1.ConfigFile, want string) error {
	if cfg == nil || cfg.OS == "" || cfg.Architecture == "" {
		return errors.New("image config names no platform")
	}
	if got := cfg.OS + "/" + cfg.Architecture; got != want {
		return fmt.Errorf("image is %s/%s, not %s; a process instance runs only an image built for this Mac",
			cfg.OS, cfg.Architecture, want)
	}
	return nil
}

// processRun is what runInstance hands a process run. gatewaySock is the
// --gateway-sock the instance joins as a proxy member, or "", init is the
// --init mode, and idle is --idle: hull's init runs with no command.
type processRun struct {
	name, imageRef, hostBinary, pullPolicy string
	gatewaySock, init                      string
	args, env, volumes                     []string
	ports                                  []int
	detach, idle                           bool
}

// errInitNoneGateway refuses --init none on a gateway run.
var errInitNoneGateway = errors.New("--init none cannot be combined with --gateway-sock: hull's init holds " +
	"the connection that keeps the instance's proxy member on the gateway")

// joinProxyMember is joinGatewayProxy, a seam so a test can stand in for the
// gateway.
var joinProxyMember = joinGatewayProxy

// proxyHoldFD is the descriptor the init holds the proxy member's connection
// on: the second of exec.Cmd's ExtraFiles, after the environment file.
const proxyHoldFD = 4

// resolveProcessInit picks the init of a process instance for the --init
// mode. It returns the real path of hull's binary when hull's init runs, and
// "" when the command runs as the first process. hasCommand says whether the
// run has a command, and gateway whether it joins a gateway.
//
// hull's init runs inside the sandbox from hull's own binary, so the binary
// must lie outside every root the profile closes. In auto mode a binary under
// one falls back to no init, with a notice, when the run has a command and no
// gateway. Without a command nothing would run, and on a gateway the init
// holds the proxy member.
func resolveProcessInit(s *store.Store, mode string, hasCommand, gateway bool) (string, error) {
	if mode == initNone {
		switch {
		case gateway:
			return "", errInitNoneGateway
		case !hasCommand:
			return "", errors.New("--init none: the image names no entrypoint or cmd, and the run gives no " +
				"command; only hull's init runs without one")
		}
		return "", nil
	}
	exe, roots, i, err := initBinaryRoots(s.RootDir())
	if err != nil {
		return "", err
	}
	if i < 0 {
		return exe, nil
	}
	closed := fmt.Sprintf("hull's binary %s is under %s, which a process instance's sandbox closes, so it "+
		"cannot run as the instance's init; install hull outside it, in /usr/local/bin or with Homebrew", exe, roots[i])
	switch {
	case mode == initHull:
		return "", fmt.Errorf("--init hull: %s, or run with --init none", closed)
	case !hasCommand:
		return "", fmt.Errorf("the run has no command, so it needs hull's init: %s", closed)
	case gateway:
		return "", fmt.Errorf("--gateway-sock needs hull's init to hold the proxy member: %s", closed)
	}
	fmt.Fprintf(os.Stderr, "hull: %s is under %s, which a process instance's sandbox closes; "+
		"the command runs without hull's init\n", exe, roots[i])
	return "", nil
}

// initBinaryRoots returns the real path of hull's binary, the roots a process
// instance's sandbox closes for the store at storeRoot, and the index of the
// root that holds the binary, -1 for none. hull's init runs only from a
// binary no root holds.
func initBinaryRoots(storeRoot string) (exe string, roots []string, holder int, err error) {
	exe, err = initExecutable()
	if err == nil {
		exe, err = realPathUnder(exe)
	}
	if err != nil {
		return "", nil, -1, fmt.Errorf("finding hull's binary to run as the instance's init: %w", err)
	}
	if roots, err = privateRootsAt(storeRoot); err != nil {
		return "", nil, -1, err
	}
	holder = slices.IndexFunc(roots, func(root string) bool { return samePathFold(root, exe) || pathUnder(root, exe) })
	return exe, roots, holder, nil
}

// processVolume is one -v as the run resolved it.
type processVolume struct {
	path string
	ro   bool
}

// record is how the instance record holds the volume.
func (v processVolume) record() string {
	if v.ro {
		return v.path + ":ro"
	}
	return v.path
}

// runProcessInstance runs an image, or a host binary, as a process under
// sandbox-exec. runInstance has already written the creating record; every
// failure before the process starts leaves *started false, and runInstance
// then removes the instance directory.
func runProcessInstance(ctx context.Context, cmd *cli.Command, s *store.Store, client *ociclient.Client,
	r processRun, started *bool) error {
	volumes := make([]processVolume, 0, len(r.volumes))
	for _, spec := range r.volumes {
		path, ro, err := realVolume(s.RootDir(), spec)
		if err != nil {
			return err
		}
		volumes = append(volumes, processVolume{path, ro})
	}
	ports := slices.Clone(r.ports)
	slices.Sort(ports)
	ports = slices.Compact(ports)
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("--allow-loopback-port %d: want a port in 1..65535", port)
		}
	}

	token, err := newProcessToken()
	if err != nil {
		return err
	}
	state := &store.InstanceState{
		ID:            r.name,
		Isolation:     isolation.Process,
		LoopbackPorts: ports,
		LoopbackAddr:  sandboxLoopbackAddr,
		LogFile:       s.InstanceLogFile(r.name),
		ProcessToken:  token,
	}
	for _, v := range volumes {
		state.Volumes = append(state.Volumes, v.record())
	}

	// What runs: the image's entrypoint and cmd (the run's arguments replace
	// cmd, as docker has it), or the host binary and the run's arguments.
	// The host binary runs where it is, by its real path, so a library it
	// loads by @rpath or @loader_path is found beside it; processPolicy
	// refuses one the instance could write.
	var rootfs, imageRoot, workdir string
	var imageEnv, imageCmd, command []string
	if r.hostBinary != "" {
		realBin, digest, err := hostBinaryDigest(r.hostBinary)
		if err != nil {
			return err
		}
		state.HostBinary, state.HostBinaryDigest = realBin, digest
		// An idle run binds and pins the binary as any --exec-host run
		// does, and runs it only through hull exec: checkIdle refused
		// arguments for it.
		if !r.idle {
			command = append([]string{realBin}, r.args...)
		}
	} else {
		digest, err := resolveImageDigest(ctx, client, s, r.imageRef, r.pullPolicy, processPlatform())
		if err != nil {
			return err
		}
		cfg, err := client.LoadImageConfig(digest)
		if err != nil {
			return err
		}
		if err := checkImagePlatform(cfg, processPlatform()); err != nil {
			return fmt.Errorf("%s: %w", r.imageRef, err)
		}
		state.ImageDigest = digest
		if rootfs, err = realPathUnder(s.ImageRootfsDir(digest)); err != nil {
			return fmt.Errorf("image %s: %w", r.imageRef, err)
		}
		if imageRoot, err = processImageRoot(s, r.name); err != nil {
			return err
		}
		// An idle run runs no command: the image's entrypoint and cmd are
		// ignored, and checkIdle refused arguments after the image.
		if !r.idle {
			cmdPart := cfg.Config.Cmd
			if len(r.args) > 0 {
				cmdPart = r.args
			}
			imageCmd = slices.Concat(cfg.Config.Entrypoint, cmdPart)
		}
		imageEnv, workdir = cfg.Config.Env, cfg.Config.WorkingDir
	}
	// An idle run needs hull's init, as a run with no command does, so
	// --init hull is taken as auto: a binary under a closed root is refused
	// for the run having no command, not with advice to pass --init none.
	initMode := r.init
	if r.idle {
		initMode = initAuto
	}
	initBin, err := resolveProcessInit(s, initMode, len(command) > 0 || len(imageCmd) > 0, r.gatewaySock != "")
	if err != nil {
		return err
	}
	state.Init = initNone
	if initBin != "" {
		state.Init = initHull
		state.Idle = r.idle
	}
	if r.hostBinary == "" {
		if command, err = resolveImageCommand(imageRoot, imageCmd, initBin != ""); err != nil {
			return fmt.Errorf("%s: %w", r.imageRef, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var home, tmp string
	for _, dir := range []struct {
		path string
		real *string
	}{
		{processHomeDir(s, r.name), &home},
		{processTmpDir(s, r.name), &tmp},
		{processPidsDir(s, r.name), nil},
	} {
		if err := os.Mkdir(dir.path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if dir.real != nil {
			real, err := realPathUnder(dir.path)
			if err != nil {
				return err
			}
			*dir.real = real
		}
	}
	if imageRoot != "" {
		if err := os.Symlink(rootfs, imageRoot); err != nil {
			return fmt.Errorf("linking the image into the instance: %w", err)
		}
	}

	// The proxy member lives while its connection is open. The init holds a
	// copy for the instance's life. hull closes its own copies once the
	// process has started, and on every failure before that.
	var proxyPort int
	var gwConn net.Conn
	var gwFile *os.File
	closeGateway := func() {
		if gwFile != nil {
			_ = gwFile.Close()
			gwFile = nil
		}
		if gwConn != nil {
			_ = gwConn.Close()
			gwConn = nil
		}
	}
	defer closeGateway()
	if r.gatewaySock != "" {
		sock, err := filepath.Abs(r.gatewaySock)
		if err != nil {
			return err
		}
		conn, addr, err := joinProxyMember(sock, r.name)
		if err != nil {
			return err
		}
		gwConn = conn
		ap, err := netip.ParseAddrPort(addr)
		if err != nil {
			return fmt.Errorf("gateway %s: proxy address %q: %w", sock, addr, err)
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			return fmt.Errorf("gateway %s: the proxy member's connection is not a unix socket", sock)
		}
		if gwFile, err = uc.File(); err != nil {
			return fmt.Errorf("gateway %s: %w", sock, err)
		}
		state.GatewaySocket, state.ProxyAddr, proxyPort = sock, addr, int(ap.Port())
	}

	policy, err := processPolicy(s, r.name, rootfs, imageRoot, state.HostBinary, initBin, home, tmp, volumes,
		ports, proxyPort)
	if err != nil {
		return err
	}
	// The file only this instance's sandbox may read, by which hull tells its
	// processes from every other (processMark).
	policy.Marker = processMarkerPath(policy.InstanceDir, token)
	if err := writeMarker(policy.Marker); err != nil {
		return err
	}
	profile, err := seatbelt.Profile(policy)
	if err != nil {
		return fmt.Errorf("instance %s: %w", r.name, err)
	}
	profilePath := processProfilePath(s, r.name)
	if err := os.WriteFile(profilePath, []byte(profile), 0o600); err != nil {
		return fmt.Errorf("writing the sandbox profile: %w", err)
	}

	cwd := home
	if imageRoot != "" {
		cwd = resolveImageCwd(imageRoot, workdir, home, state.Volumes)
	}
	// sandboxArgv refuses a command name that starts with '-'. Under the
	// init the command is not argv[0], so it is checked here.
	if len(command) > 0 && strings.HasPrefix(command[0], "-") {
		return fmt.Errorf("command %q: a command name cannot start with '-'", command[0])
	}
	holdFD := -1
	if gwFile != nil {
		holdFD = proxyHoldFD
	}
	argv, err := sandboxArgv(profilePath, cwd, initCommand(initBin, holdFD, command))
	if err != nil {
		return err
	}
	env, err := sandboxEnv(os.Environ(), home, tmp, imageRoot, imageEnv,
		slices.Concat(r.env, proxyEnv(state.ProxyAddr, state.LoopbackAddr)))
	if err != nil {
		return err
	}
	if err := checkSandboxCommand(command, env, cwd); err != nil {
		return err
	}
	envFile, err := sandboxEnvFile(s.InstanceDir(r.name), env)
	if err != nil {
		return err
	}
	defer func() { _ = envFile.Close() }()
	c := exec.Command(argv[0], argv[1:]...)
	// sandbox-exec gets a fixed environment of hull's; the process gets its
	// own from envFile, inside the sandbox (see sandboxScript).
	c.Env = sandboxLauncherEnv(home, tmp)
	c.ExtraFiles = []*os.File{envFile}
	if gwFile != nil {
		c.ExtraFiles = append(c.ExtraFiles, gwFile)
	}
	// Start in the instance home, which the profile always allows: hull's
	// own directory is usually under the user's home, which it denies, and
	// the sandbox shell would complain it cannot read where it starts
	// before its cd leaves it.
	c.Dir = home
	var attach *processAttach
	if r.detach {
		// A session of its own, and so a group of its own, which stop walks,
		// and no controlling terminal: the terminal the run was typed at is
		// not the instance's once the run has returned. stdin is /dev/null.
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		logFd, err := os.OpenFile(state.LogFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("failed to open log file: %w", err)
		}
		defer func() { _ = logFd.Close() }()
		c.Stdout, c.Stderr = logFd, logFd
	} else {
		// A session of its own too, which stop walks, and the user's
		// terminal through hull: on a pseudo-terminal when stdin and stdout
		// are terminals (see processterm_darwin.go). This is before the start
		// lock: in the background of a shell, raw mode stops hull until fg.
		if attach, err = attachProcess(c, os.Stdin, os.Stdout, os.Stderr); err != nil {
			return err
		}
	}

	// The record goes out before the process does, as launchVMM has it: no
	// process runs without a record that names it. The start lock is held
	// from before that record until the one with the pid is out, so a stop
	// meanwhile waits for the pid, and a stop that came first is honoured.
	unlockStart, err := lockProcessStart(s, r.name)
	if err != nil {
		if attach != nil {
			attach.finish()
		}
		return err
	}
	startErr := startInstanceProcess(ctx, s, state, c, argv)
	unlockStart()
	if startErr != nil {
		if attach != nil {
			attach.finish()
		}
		sendStartEvent(isolation.Process, false)
		return startErr
	}
	_ = envFile.Close()
	closeGateway()
	if attach != nil {
		attach.started()
	}
	*started = true
	sendStartEvent(isolation.Process, true)

	if r.detach && ctx.Err() == nil {
		_ = c.Process.Release()
		fmt.Println(state.ID)
		return nil
	}

	type waited struct {
		code int
		err  error
	}
	waitDone := make(chan waited, 1)
	go func() {
		code, err := exitStatus(c.Wait())
		waitDone <- waited{code, err}
	}()
	var w waited
	select {
	case <-ctx.Done():
		// A signal to hull, Ctrl-C included when the terminal is not the
		// instance's: the whole tree goes.
		log.Debugf("instance %s: stopping the process tree", r.name)
		survivors, err := stopTree(processRoots(s, state), 5*time.Second)
		if err != nil || len(survivors) > 0 {
			log.Warnf("instance %s: stopping the process tree: survivors %v, %v", r.name, survivors, err)
		}
		w = <-waitDone
	case w = <-waitDone:
	}

	// The process is gone. What it left behind goes with it, as the rest of
	// a container goes with its init: a child it put in the background that
	// ignores SIGINT, one that left its group, a command an exec started.
	state.PID = 0
	if survivors, err := stopTree(processRoots(s, state), 5*time.Second); err != nil || len(survivors) > 0 {
		log.Warnf("instance %s: stopping what the process left: survivors %v, %v", r.name, survivors, err)
	} else {
		state.ProcessGroup = 0
	}
	if attach != nil {
		attach.finish()
	}
	code, err := w.code, w.err
	// A stop run meanwhile may have marked the record; keep what it said.
	if cur, gerr := s.GetInstance(state.ID); gerr == nil {
		state.StoppedByUser = state.StoppedByUser || cur.StoppedByUser
		state.TelemetryEndSent = state.TelemetryEndSent || cur.TelemetryEndSent
	}
	state.Status = "stopped"
	state.ExitedAt = time.Now()
	if err == nil {
		state.ExitCode = &code
	}
	_ = s.SaveInstance(state)
	sendEndOnce(s, state)

	switch {
	case r.detach:
		return errors.Join(ctx.Err(), err)
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("instance %s exited with status %d", r.name, code)
	}
	return nil
}

// startInstanceProcess saves the starting record, starts c and saves the record with
// its pid; the caller holds the instance's start lock. A stop that marked the
// record before the lock was taken wins: nothing is started. An --exec-host
// binary is checked against its recorded digest just before the start.
func startInstanceProcess(ctx context.Context, s *store.Store, state *store.InstanceState, c *exec.Cmd, argv []string) error {
	if cur, err := s.GetInstance(state.ID); err == nil && cur.StoppedByUser {
		return fmt.Errorf("instance %s was stopped before its process started", state.ID)
	}
	if err := verifyHostBinary(state); err != nil {
		return err
	}
	state.Status = store.StatusStarting
	state.StartTime = time.Now()
	state.CmdLine = argv
	if err := s.SaveInstance(state); err != nil {
		return fmt.Errorf("failed to record instance before starting it: %w", err)
	}
	log.Debugf("Starting process instance %s: %v", state.ID, argv)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("failed to start the process: %w", err)
	}
	if err := c.Start(); err != nil {
		return fmt.Errorf("failed to start the process: %w", err)
	}
	pid := c.Process.Pid
	state.PID = pid
	state.ProcessGroup = pid
	if start, err := hostproc.StartTime(pid); err == nil {
		state.ProcessStart = start
	} else {
		log.Warnf("instance %s: reading the start time of pid %d: %v", state.ID, pid, err)
	}
	state.Status = "running"
	if err := s.SaveInstance(state); err != nil {
		log.WithError(err).Warn("failed to save instance state")
	}
	return nil
}

// privateHomes are the home directories a process instance's profile closes:
// the account's own, from the user database, and $HOME when it names another
// one. A run with HOME pointed elsewhere, as a CI job or a wrapper has it,
// still cannot read the account's home, and the HOME it was given is closed
// as well. One that does not exist is left out, and so is "/": closing it
// would close everything.
func privateHomes() ([]string, error) {
	var candidates []string
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		candidates = append(candidates, u.HomeDir)
	} else {
		log.Debugf("reading the user database for the home directory: %v", err)
	}
	if h := os.Getenv("HOME"); h != "" {
		candidates = append(candidates, h)
	}
	var homes []string
	for _, h := range candidates {
		if !filepath.IsAbs(h) {
			continue
		}
		if real, err := realPathUnder(h); err != nil || real == "/" {
			continue
		}
		homes = append(homes, h)
	}
	if len(homes) == 0 {
		return nil, errors.New("cannot tell your home directory, which a process instance must not see: " +
			"the user database names none that exists, and neither does HOME")
	}
	return homes, nil
}

// processPrivateRoots returns the real paths a process instance's profile
// closes: the user's homes (privateHomes), /Volumes, the store, and the
// sparse image behind the store.
func processPrivateRoots(s *store.Store) ([]string, error) {
	return privateRootsAt(s.RootDir())
}

// privateRootsAt is processPrivateRoots for the store at storeRoot. A store
// root that does not exist yet is closed under the path it will have.
func privateRootsAt(storeRoot string) ([]string, error) {
	homes, err := privateHomes()
	if err != nil {
		return nil, err
	}
	var private []string
	add := func(p string) error {
		real, err := realPathUnder(p)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(private, func(q string) bool { return samePathFold(q, real) }) {
			private = append(private, real)
		}
		return nil
	}
	for _, h := range homes {
		if err := add(h); err != nil {
			return nil, fmt.Errorf("home %s: %w", h, err)
		}
	}
	if fi, err := os.Stat("/Volumes"); err == nil && fi.IsDir() {
		if err := add("/Volumes"); err != nil {
			return nil, err
		}
	}
	// The whole store, not only its instances: the images and the compose
	// crash logs, which copy other instances' console output, sit beside them.
	if err := add(storeRoot); errors.Is(err, fs.ErrNotExist) {
		if abs, aerr := filepath.Abs(storeRoot); aerr == nil {
			private = append(private, abs)
		}
	} else if err != nil {
		return nil, err
	}
	// The sparse image behind the store is a file the user can read, and for
	// a store outside the home it lies outside every root closed above.
	if image := storeImagePath(storeRoot, defaultStoreDir()); image != "" {
		if _, err := os.Stat(image); err == nil {
			if err := add(image); err != nil {
				return nil, err
			}
		}
	}
	return private, nil
}

// processPolicy is the sandbox policy of instance id: the user's home,
// /Volumes and the store closed, and the instance's own
// directories, the image and the volumes given back. The instance's home and
// tmp also take the unix sockets it binds there, and only those.
//
// initBin is the real path of hull's binary when it runs as the init, or "".
// proxyPort is the loopback port of the instance's gateway proxy member, or
// 0. The profile allows it besides ports.
//
// An allow is only written under a closed root. A read-only path outside
// them is readable already and is left out. A read-write one outside them is
// refused: writes are closed everywhere, and the profile gives one back only
// under a closed root. A volume that is a closed root, or holds one, is
// refused, since its allow would open what the root closes.
//
// imageRoot is the instance's link to rootfs. It is in the instance
// directory, which is closed, so lookup through it needs an allow of its own
// beside the one on rootfs.
//
// hostBinary is the real path of the --exec-host binary, which runs in place.
// When it sits under a closed root, its own directory comes back for read,
// with everything below it, so the binary and a library it loads from beside
// it open. That directory is refused when it is a closed root or holds one,
// as a volume is. A binary in the store, or in a read-write volume, is
// refused: the instance must not be able to change what the next exec runs.
func processPolicy(s *store.Store, id, rootfs, imageRoot, hostBinary, initBin, home, tmp string,
	volumes []processVolume, ports []int, proxyPort int) (seatbelt.Policy, error) {
	private, err := processPrivateRoots(s)
	if err != nil {
		return seatbelt.Policy{}, err
	}
	instanceDir, err := realPathUnder(s.InstanceDir(id))
	if err != nil {
		return seatbelt.Policy{}, err
	}
	underPrivate := func(p string) bool {
		return slices.ContainsFunc(private, func(root string) bool { return pathUnder(root, p) })
	}

	p := seatbelt.Policy{
		LoopbackPorts: slices.Clone(ports),
		Private:       private,
		InstanceDir:   instanceDir,
		LogFile:       filepath.Join(instanceDir, filepath.Base(s.InstanceLogFile(id))),
		Writable:      []string{home, tmp},
		Sockets:       []string{home, tmp},
		Init:          initBin,
	}
	if proxyPort != 0 {
		p.LoopbackPorts = append(p.LoopbackPorts, proxyPort)
	}
	if rootfs != "" && underPrivate(rootfs) {
		p.Readable = append(p.Readable, rootfs)
	}
	if imageRoot != "" {
		p.Readable = append(p.Readable, imageRoot)
	}
	// holdsPrivate names the closed root that p is or holds, or "".
	holdsPrivate := func(p string) string {
		for _, root := range private {
			if samePathFold(p, root) || pathUnder(p, root) {
				return root
			}
		}
		return ""
	}
	storeRoot, err := realPathUnder(s.RootDir())
	if err != nil {
		return seatbelt.Policy{}, err
	}
	if hostBinary != "" {
		// The binary runs in place. Under the store it would open another
		// instance's files or an image to this one with its directory.
		if pathUnder(storeRoot, hostBinary) {
			return seatbelt.Policy{}, fmt.Errorf("--exec-host %s: the binary is inside the store, which holds the "+
				"images and the other instances and which a process instance must not see", hostBinary)
		}
		if dir := filepath.Dir(hostBinary); underPrivate(hostBinary) {
			if root := holdsPrivate(dir); root != "" {
				return seatbelt.Policy{}, fmt.Errorf("--exec-host %s: hull opens the binary's directory %s for read, "+
					"and that would open %s, which a process instance must not see; put the binary in a directory "+
					"of its own", hostBinary, dir, root)
			}
			p.Readable = append(p.Readable, dir)
		}
	}
	for _, v := range volumes {
		if pathUnder(storeRoot, v.path) {
			return seatbelt.Policy{}, fmt.Errorf("-v %s: the volume is inside the store, which holds the images and the other instances "+
				"and which a process instance must not see", v.record())
		}
		if root := holdsPrivate(v.path); root != "" {
			return seatbelt.Policy{}, fmt.Errorf("-v %s: the volume holds %s, which a process instance must not see",
				v.record(), root)
		}
		switch {
		case !underPrivate(v.path) && v.ro:
			// Nothing closes it; it is readable as it is.
		case !underPrivate(v.path):
			return seatbelt.Policy{}, fmt.Errorf("-v %s: a read-write volume must be under your home or /Volumes; "+
				"the sandbox gives writes back only there", v.record())
		case v.ro:
			p.ReadOnly = append(p.ReadOnly, v.path)
		default:
			p.Writable = append(p.Writable, v.path)
		}
	}
	// Nor may the instance write the binary, or any directory above it, which
	// would let it swap the binary for another between the digest check and
	// the next exec. It writes only its home, its tmp and the read-write
	// volumes; the first two are in the store, refused above.
	if hostBinary != "" {
		for _, w := range p.Writable {
			if samePathFold(w, hostBinary) || pathUnder(w, hostBinary) {
				return seatbelt.Policy{}, fmt.Errorf("--exec-host %s: the binary is inside the read-write volume %s, "+
					"so the instance could change it; give it a binary it cannot write, or mount the volume :ro",
					hostBinary, w)
			}
		}
	}
	return p, nil
}
