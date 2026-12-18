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
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/internal/relay"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"
)

// A process instance's run on Windows:
//
//  1. resolve the volumes, the ports and the image or the host binary;
//  2. create the instance's AppContainer profile and give its SID what the
//     plan says (appcontainer.Plan), recording each entry for rm;
//  3. create the instance's job, kill-on-close, owned by the user;
//  4. start the host half of the relay, which listens on one AF_UNIX socket
//     per allowed port in the instance's sock directory: in hull itself for
//     a foreground run, in `hull __process-host`, a process outside the
//     container and inside the job, for a detached one, which also holds
//     the job open and records the exit. With --gateway-sock, the same
//     process joins the gateway as a proxy member, and the proxy's port is
//     relayed as an allowed port is;
//  5. start the container half, `hull __relay`, from a copy of hull in the
//     instance's bin directory, in the AppContainer and the job;
//  6. start the command, in the AppContainer and the job, under hull's init
//     from the same copy unless --init is none.
//
// When the command ends, the job is terminated, which takes whatever the
// command left and the relay with it.

// relayReadyLine is what both halves of the relay print once they listen.
// A `hull __process-host` that joined a gateway adds the proxy's port to it;
// see parseReadyLine.
const relayReadyLine = "ready"

// loadImageConfig reads the config of a stored image.
func loadImageConfig(s *store.Store, digest string) (*v1.ConfigFile, error) {
	return ociclient.New(s).LoadImageConfig(digest)
}

// resolveVolume checks one -v and returns it as the plan takes it. The
// directory must exist and hold no link on its way: a junction the user can
// repoint would grant the AppContainer a directory nobody named.
func resolveVolume(spec string) (appcontainer.Volume, error) {
	host, ro, err := parseVolumeSpec(spec)
	if err != nil {
		return appcontainer.Volume{}, err
	}
	host, err = linkFreePath(host)
	if err != nil {
		return appcontainer.Volume{}, fmt.Errorf("-v %s: %w", spec, err)
	}
	fi, err := os.Stat(host)
	if err != nil {
		return appcontainer.Volume{}, fmt.Errorf("-v %s: %w", spec, err)
	}
	if !fi.IsDir() {
		return appcontainer.Volume{}, fmt.Errorf("-v %s: not a directory", spec)
	}
	return appcontainer.Volume{Path: host, ReadOnly: ro}, nil
}

// userProfiles are the directories the plan never grants whole: the user's
// profile, and %USERPROFILE% when it names another.
func userProfiles() []string {
	var out []string
	// Spelt as the volumes are, long and resolved, or a short name would
	// slip past the plan's comparison.
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		out = append(out, canonicalPath(u.HomeDir))
	}
	if h := os.Getenv("USERPROFILE"); h != "" && !slices.ContainsFunc(out, func(p string) bool {
		return appcontainer.SamePath(p, canonicalPath(h))
	}) {
		out = append(out, canonicalPath(h))
	}
	return out
}

// runProcessInstance runs an image built for Windows, or a host binary, as
// a process in an AppContainer.
func runProcessInstance(ctx context.Context, cmd *cli.Command) error {
	if err := appcontainer.Available(); err != nil {
		return err
	}
	args := cmd.Args()
	execHost := cmd.String("exec-host")
	if args.Len() == 0 && execHost == "" {
		return errors.New("image reference required")
	}
	imageRef := ""
	runArgs := args.Slice()
	if execHost == "" {
		imageRef, runArgs = args.First(), args.Slice()[1:]
		if info, err := os.Stat(imageRef); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(imageRef, "config.json")); err == nil {
				return errors.New("a process instance runs an image, not a local bundle")
			}
		}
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
	var volumes []appcontainer.Volume
	for _, spec := range cmd.StringSlice("volume") {
		v, err := resolveVolume(spec)
		if err != nil {
			return err
		}
		volumes = append(volumes, v)
	}
	ports := slices.Clone(cmd.IntSlice("allow-loopback-port"))
	slices.Sort(ports)
	ports = slices.Compact(ports)
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("--allow-loopback-port %d: want a port in 1..65535", p)
		}
	}
	detach := cmd.Bool("detach")
	name := cmd.String("name")
	if name == "" {
		name = generateID(8)
	}
	if err := store.ValidateInstanceID(name); err != nil {
		return fmt.Errorf("--name: %w", err)
	}
	initMode, err := processInitMode(cmd)
	if err != nil {
		return err
	}
	// The join itself happens once the relay is about to start. The socket
	// is checked now, so a gateway of another user is refused before a pull.
	gatewaySock := cmd.String("gateway-sock")
	if gatewaySock != "" {
		if err := verifyControlSocket(gatewaySock); err != nil {
			return err
		}
	}

	ctx, stopSignals := notifyRunSignals(ctx)
	defer stopSignals()
	s, err := globalStore(cmd)
	if err != nil {
		return err
	}
	client := ociclient.New(s)
	client.InstanceLive = instanceMayHaveVMM

	instanceDir, err := s.CreateInstance(name)
	if err != nil {
		return err
	}
	// A name of its own for every run: the SID is a hash of it, and a run
	// that reused an instance name would be the earlier run's principal.
	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	state := &store.InstanceState{
		ID:            name,
		Isolation:     isolation.Process,
		Status:        store.StatusCreating,
		StartTime:     time.Now(),
		LoopbackPorts: ports,
		LogFile:       s.InstanceLogFile(name),
		AppContainer:  appcontainer.ProfileName(s.RootDir(), name, nonce),
		Init:          initMode,
		// checkIdle refused --idle with --init none, so an idle instance
		// runs hull's init.
		Idle: cmd.Bool("idle"),
		// A detached run's `hull __process-host` joins the gateway, and
		// reads the socket from this record.
		GatewaySocket: gatewaySock,
	}
	for _, v := range volumes {
		rec := v.Path
		if v.ReadOnly {
			rec += ":ro"
		}
		state.Volumes = append(state.Volumes, rec)
	}
	// Every process instance has the address, ports or not, so a client in
	// it and a caller reading inspect are written once, as on macOS.
	state.LoopbackAddr = relay.Address(name)
	// The proxy's port is known only after the join, so the check takes the
	// longest name its socket can have.
	sockPorts := ports
	if gatewaySock != "" {
		sockPorts = append(slices.Clone(ports), 65535)
	}
	for _, p := range sockPorts {
		if err := checkUnixSocketPathRemedy("loopback relay", filepath.Join(processSockDir(s, name), relay.SocketName(p)),
			"move the store to a shorter path (--store-dir) or use a shorter instance name"); err != nil {
			_ = store.RemoveTree(instanceDir)
			return err
		}
	}
	started := false
	defer func() {
		if started {
			return
		}
		if err := releaseProcessInstance(s, state); err != nil {
			// The record lists the grants, so keep it: hull rm retries.
			log.WithError(err).Warnf("cleaning up after a failed run; %s keeps its record, remove it with hull rm", name)
			return
		}
		if err := store.RemoveTree(instanceDir); err != nil {
			log.WithError(err).Warnf("failed to clean up instance dir %s", instanceDir)
		}
	}()
	if err := s.SaveInstance(state); err != nil {
		return fmt.Errorf("failed to record instance before the pull: %w", err)
	}

	var rootfs, workdir string
	var imageEnv, command []string
	if execHost != "" {
		realBin, digest, err := hostBinaryDigest(execHost)
		if err != nil {
			return err
		}
		state.HostBinary, state.HostBinaryDigest = realBin, digest
		// An idle run grants and pins the binary as any --exec-host run
		// does, and runs it only through hull exec: checkIdle refused
		// arguments for it.
		if !state.Idle {
			command = append([]string{realBin}, runArgs...)
		}
	} else {
		digest, err := resolveImageDigest(ctx, client, s, imageRef, cmd.String("pull"), processPlatform())
		if err != nil {
			return err
		}
		cfg, err := client.LoadImageConfig(digest)
		if err != nil {
			return err
		}
		if err := checkImagePlatform(cfg, processPlatform()); err != nil {
			return fmt.Errorf("%s: %w", imageRef, err)
		}
		if !store.IsNativeImage(s.ImageDir(digest)) {
			return fmt.Errorf("%s: the stored image has no native root; pull it again", imageRef)
		}
		state.ImageDigest = digest
		rootfs = s.ImageRootfsDir(digest)
		// hull's init idles when there is no command, so an instance of an
		// image with none stays up for hull exec. An idle run ignores the
		// image's entrypoint and cmd, and checkIdle refused arguments.
		full := imageCommand(cfg.Config, runArgs, state.Idle)
		if len(full) > 0 || initMode != initHull {
			if command, err = resolveImageCommand(rootfs, cfg.Config.Env, full); err != nil {
				return fmt.Errorf("%s: %w", imageRef, err)
			}
		}
		imageEnv, workdir = cfg.Config.Env, cfg.Config.WorkingDir
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	home, tmp := processHomeDir(s, name), processTmpDir(s, name)
	bin, sock := processBinDir(s, name), processSockDir(s, name)
	// Windows points TEMP, TMP and LOCALAPPDATA of an AppContainer process at
	// <USERPROFILE>\AppData\Local\Packages\<profile>\AC, which is under the
	// instance's home, and creates none of it.
	acDir := filepath.Join(home, "AppData", "Local", "Packages", state.AppContainer, "AC")
	for _, d := range []string{home, tmp, filepath.Join(home, "AppData", "Roaming"), filepath.Join(acDir, "Temp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	// The copy of hull in bin runs the init and the container half of the
	// relay. The relay carries the allowed ports and the gateway's proxy.
	needRelay := len(ports) > 0 || gatewaySock != ""
	hullExe, relayExe := "", ""
	if needRelay || initMode == initHull {
		if err := os.Mkdir(bin, 0o700); err != nil {
			return err
		}
		if hullExe, err = copySelf(bin); err != nil {
			return err
		}
	}
	if needRelay {
		if err := os.Mkdir(sock, 0o700); err != nil {
			return err
		}
		relayExe = hullExe
	}

	sid, err := appcontainer.CreateProfile(state.AppContainer, "hull instance "+name)
	if err != nil {
		return err
	}
	// The plan compares spellings, so hand it every path absolute, long and
	// resolved: a relative or junctioned --store-dir would otherwise let a
	// volume that holds the store pass.
	canon := func(p string) string {
		if p == "" {
			return ""
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return p
		}
		return canonicalPath(abs)
	}
	in := appcontainer.PlanInput{
		StoreRoot:  canon(s.RootDir()),
		Profiles:   userProfiles(),
		Image:      canon(rootfs),
		Home:       canon(home),
		Tmp:        canon(tmp),
		HostBinary: canon(state.HostBinary),
		Volumes:    volumes,
	}
	if hullExe != "" {
		in.Bin = canon(bin)
	}
	grants, err := appcontainer.Plan(in)
	if err != nil {
		return err
	}
	if relayExe != "" {
		// The sockets' directory, read: what an AF_UNIX connect needs to
		// reach the socket files, each of which gets its own entry.
		grants = append(grants, appcontainer.Grant{Path: canon(sock), Access: appcontainer.Read})
	}
	for _, g := range grants {
		// Recorded before it is made, so a failure part-way still has rm,
		// or the cleanup above, take back whatever was made.
		state.Grants = append(state.Grants, g.Record())
		if err := s.SaveInstance(state); err != nil {
			return err
		}
		if err := appcontainer.Apply(aclLock(s), g, sid); err != nil {
			return err
		}
	}

	cwd := home
	if rootfs != "" {
		cwd = resolveImageCwd(rootfs, workdir, home, state.Volumes)
	}

	jobName := jobObjectName(s.RootDir(), name)
	job, err := createJob(jobName, true)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(job) }()

	nul, err := openNUL()
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(nul) }()

	// The host half of the relay, and for a detached run the supervisor.
	// Whichever runs it joins the gateway, and the proxy's port is relayed
	// as an allowed port is.
	var hostDone chan struct{}
	stopHost := func() {}
	closeProxy := func() {}
	var gatewayLost atomic.Bool
	proxyPort := 0
	if detach {
		if proxyPort, err = startProcessHost(s, state, job, nul); err != nil {
			return err
		}
	} else {
		if gatewaySock != "" {
			conn, addr, err := joinGatewayProxy(gatewaySock, name)
			if err != nil {
				return err
			}
			// The end of the member ends the instance: the relay would
			// carry its port to whatever took it next.
			closeProxy = watchProxyMember(conn, func() {
				gatewayLost.Store(true)
				fmt.Fprintf(os.Stderr, "hull: the gateway %s ended instance %s's proxy member; stopping the instance\n",
					gatewaySock, name)
				_ = terminateJob(job, gatewayLostExit)
			})
			defer closeProxy()
			if proxyPort, err = proxyAddrPort(addr); err != nil {
				return err
			}
		}
		if relayPorts := withProxyPort(ports, proxyPort); len(relayPorts) > 0 {
			hostCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			stopHost = cancel
			listeners, err := listenRelaySockets(aclLock(s), sock, relayPorts, sid)
			if err != nil {
				return err
			}
			hostDone = make(chan struct{})
			go func() {
				defer close(hostDone)
				serveRelaySockets(hostCtx, listeners, relayPorts)
			}()
		}
	}
	if proxyPort > 0 {
		state.ProxyAddr = net.JoinHostPort(state.LoopbackAddr, strconv.Itoa(proxyPort))
	}

	attrs := appcontainer.NewAttributes(sid)
	if relayExe != "" {
		relayEnv := processEnv(os.Environ(), home, tmp, "", nil, nil, "", "")
		if err := startRelay(relayExe, state.LoopbackAddr, sock, withProxyPort(ports, proxyPort), relayEnv,
			job, nul, attrs); err != nil {
			if cur, gerr := s.GetInstance(name); detach && gerr == nil && gatewayEndedStart(cur) {
				abandonStart(job, 5*time.Second)
				return fmt.Errorf("instance %s did not start: the gateway %s ended its proxy member before the command started: %w",
					name, gatewaySock, err)
			}
			return err
		}
	}
	env := processEnv(os.Environ(), home, tmp, rootfs, imageEnv, envOverrides, state.LoopbackAddr, state.ProxyAddr)
	argv := command
	if initMode == initHull {
		argv = initCommand(hullExe, command)
	}

	var streams *processStreams
	var stdin, stdout, stderr windows.Handle
	var logFile *os.File
	if detach {
		if logFile, err = os.OpenFile(state.LogFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err != nil {
			return fmt.Errorf("failed to open log file: %w", err)
		}
		defer func() { _ = logFile.Close() }()
		stdin, stdout = nul, windows.Handle(logFile.Fd())
		stderr = stdout
	} else {
		if streams, err = newProcessStreams(processIO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}); err != nil {
			return err
		}
		defer streams.close()
		stdin, stdout, stderr = streams.in, streams.out, streams.err
	}

	unlock, err := lockProcessStart(s, name)
	if err != nil {
		return err
	}
	// A stop, or a detached run's host process seeing the gateway end the
	// proxy member, records the instance stopped under this lock. Either
	// way the command must not start: the job is gone or going.
	if cur, err := s.GetInstance(name); err == nil && (cur.StoppedByUser || cur.Status == "stopped") {
		unlock()
		if gatewayEndedStart(cur) {
			abandonStart(job, 5*time.Second)
			return fmt.Errorf("instance %s did not start: the gateway %s ended its proxy member before the command started",
				name, gatewaySock)
		}
		return fmt.Errorf("instance %s was stopped before its process started", name)
	}
	if err := verifyHostBinary(state); err != nil {
		unlock()
		return err
	}
	state.Status = store.StatusStarting
	state.StartTime = time.Now()
	state.CmdLine = command
	if err := s.SaveInstance(state); err != nil {
		unlock()
		return fmt.Errorf("failed to record instance before starting it: %w", err)
	}
	log.Debugf("Starting process instance %s: %v", name, argv)
	proc, err := spawnInJob(spawnSpec{
		Args: argv, Env: env, Dir: cwd,
		Stdin: stdin, Stdout: stdout, Stderr: stderr,
		Flags:        processCreationFlags(detach),
		Job:          job,
		AppContainer: attrs,
	})
	if err != nil {
		unlock()
		return fmt.Errorf("failed to start the process: %w", err)
	}
	started = true
	// A gateway that ended the member before the start found no command
	// to stop.
	if gatewayLost.Load() {
		_ = terminateJob(job, gatewayLostExit)
	}
	state.PID = int(proc.Pid)
	state.Status = "running"
	if err := s.SaveInstance(state); err != nil {
		log.WithError(err).Warn("failed to save instance state")
	}
	unlock()
	if streams != nil {
		streams.started()
	}

	if detach {
		_ = windows.CloseHandle(proc.Process)
		fmt.Println(state.ID)
		return nil
	}

	code, waitErr := waitProcessOrStop(ctx, proc.Process, job)
	_ = windows.CloseHandle(proc.Process)
	// What the command left, the relay among it, goes with it.
	_ = terminateJob(job, 1)
	if streams != nil {
		streams.wait()
	}
	stopHost()
	if hostDone != nil {
		<-hostDone
	}
	closeProxy()
	recordProcessExit(s, state, code, waitErr)
	switch {
	case gatewayLost.Load():
		return fmt.Errorf("instance %s stopped: the gateway %s ended its proxy member", name, gatewaySock)
	case waitErr != nil:
		return waitErr
	case code != 0:
		return fmt.Errorf("instance %s exited with status %d", name, code)
	}
	return nil
}

// processCreationFlags are the creation flags of a process instance's
// command: a detached one gets no console and its own process group. A
// foreground one gets a console of its own that has no window, never hull's,
// so it can neither inject input into the user's console nor open CONOUT$ to
// write around the output filter.
func processCreationFlags(detach bool) uint32 {
	if detach {
		return windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP
	}
	return windows.CREATE_NO_WINDOW
}

// waitProcessOrStop waits for proc to exit, or for ctx to end, when it
// terminates the job and then waits.
func waitProcessOrStop(ctx context.Context, proc, job windows.Handle) (int, error) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			log.Debug("stopping the process instance's job")
			_ = terminateJob(job, 1)
		case <-done:
		}
	}()
	_, err := windows.WaitForSingleObject(proc, windows.INFINITE)
	close(done)
	if err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc, &code); err != nil {
		return 0, err
	}
	return int(code), ctx.Err()
}

// recordProcessExit records the end of a process instance's command, keeping
// what a stop run meanwhile said.
func recordProcessExit(s *store.Store, state *store.InstanceState, code int, waitErr error) {
	if cur, err := s.GetInstance(state.ID); err == nil {
		state.StoppedByUser = state.StoppedByUser || cur.StoppedByUser
	}
	state.Status = "stopped"
	state.PID = 0
	state.ExitedAt = time.Now()
	if waitErr == nil {
		state.ExitCode = &code
	}
	_ = s.SaveInstance(state)
}

// copySelf copies the running hull into dir, for the init and the relay to
// run from: the AppContainer reads that directory and nothing else of hull's.
func copySelf(dir string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	src, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	dst := filepath.Join(dir, "hull.exe")
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("copy hull for the relay: %w", err)
	}
	return dst, nil
}

// readReady waits up to a deadline for a process to print the ready line on
// r. It returns the proxy port the line names, 0 when it names none, and an
// error with what the process printed instead when it printed no ready line.
func readReady(r io.Reader, what string) (int, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		ch <- result{strings.TrimSpace(line), err}
	}()
	select {
	case res := <-ch:
		if port, ok := parseReadyLine(res.line); ok {
			return port, nil
		}
		if res.line != "" {
			return 0, fmt.Errorf("%s: %s", what, res.line)
		}
		return 0, fmt.Errorf("%s exited before it was ready: %v", what, res.err)
	case <-time.After(30 * time.Second):
		return 0, fmt.Errorf("%s was not ready within 30s", what)
	}
}

// readyProxyPrefix starts the field of a ready line that names the proxy
// port of a `hull __process-host` that joined a gateway.
const readyProxyPrefix = "proxy="

// parseReadyLine reads a ready line, "ready" or "ready proxy=<port>". It
// returns the port, or 0 for none, and false for any other line.
func parseReadyLine(line string) (int, bool) {
	if line == relayReadyLine {
		return 0, true
	}
	rest, ok := strings.CutPrefix(line, relayReadyLine+" "+readyProxyPrefix)
	if !ok {
		return 0, false
	}
	port, err := strconv.Atoi(rest)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return port, true
}

// proxyAddrPort returns the port of the proxy address a gateway gave a
// member.
func proxyAddrPort(addr string) (int, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Port() == 0 {
		return 0, fmt.Errorf("the gateway's proxy address %q has no port", addr)
	}
	return int(ap.Port()), nil
}

// withProxyPort returns ports with proxyPort added, when it is not 0 and
// ports does not already hold it.
func withProxyPort(ports []int, proxyPort int) []int {
	if proxyPort == 0 || slices.Contains(ports, proxyPort) {
		return ports
	}
	return append(slices.Clone(ports), proxyPort)
}

// startRelay starts the container half of the relay and waits until it
// listens on every port.
//
// CreateProcess fails with ERROR_ENVVAR_NOT_FOUND for an AppContainer
// process whose environment lacks the profile variables it points at the
// container's own folders, so the relay gets the instance's base
// environment, as the command does.
func startRelay(exe, addr, sockDir string, ports []int, env []string, job, nul windows.Handle,
	attrs *appcontainer.Attributes) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	args := []string{exe, "__relay", "--addr", addr, "--sock-dir", sockDir}
	for _, p := range ports {
		args = append(args, "--port", strconv.Itoa(p))
	}
	proc, err := spawnInJob(spawnSpec{
		Args: args, Env: env,
		Stdin: nul, Stdout: windows.Handle(w.Fd()), Stderr: windows.Handle(w.Fd()),
		Flags: windows.CREATE_NO_WINDOW, Job: job, AppContainer: attrs,
	})
	_ = w.Close()
	if err != nil {
		return fmt.Errorf("start the loopback relay: %w", err)
	}
	_ = windows.CloseHandle(proc.Process)
	_, err = readReady(r, "the loopback relay")
	return err
}

// startProcessHost starts `hull __process-host` for a detached run, in the
// job and outside the AppContainer, holding the job's handle, and waits
// until its sockets listen. It returns the port of the gateway proxy the
// host process joined for the instance, or 0 when it joined none.
func startProcessHost(s *store.Store, state *store.InstanceState, job, nul windows.Handle) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	proc, err := spawnInJob(spawnSpec{
		Args:  []string{self, "--store-dir", s.RootDir(), "__process-host", state.ID},
		Stdin: nul, Stdout: windows.Handle(w.Fd()), Stderr: windows.Handle(w.Fd()),
		Flags:      windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
		Job:        job,
		InheritJob: true,
	})
	_ = w.Close()
	if err != nil {
		return 0, fmt.Errorf("start the instance's host process: %w", err)
	}
	_ = windows.CloseHandle(proc.Process)
	return readReady(r, "the instance's host process")
}

// listenRelaySockets listens on one socket per port in sockDir and gives
// sid read and write on each socket file, and on nothing else of the
// directory but the right to reach them, under the access list lock lock.
func listenRelaySockets(lock, sockDir string, ports []int, sid *windows.SID) ([]net.Listener, error) {
	var out []net.Listener
	for _, p := range ports {
		path := filepath.Join(sockDir, relay.SocketName(p))
		ln, err := net.Listen("unix", path)
		if err != nil {
			for _, l := range out {
				_ = l.Close()
			}
			return nil, fmt.Errorf("relay socket for port %d: %w", p, err)
		}
		out = append(out, ln)
		if err := appcontainer.ApplyFile(lock, path, sid); err != nil {
			for _, l := range out {
				_ = l.Close()
			}
			return nil, err
		}
	}
	return out, nil
}

// serveRelaySockets serves the host half of every port until ctx ends.
func serveRelaySockets(ctx context.Context, listeners []net.Listener, ports []int) {
	var wg sync.WaitGroup
	for i, ln := range listeners {
		wg.Go(func() {
			if err := relay.ServeHost(ctx, ln, ports[i], relay.DialHostPort(ports[i])); err != nil {
				log.WithError(err).Debugf("relay for port %d", ports[i])
			}
		})
	}
	wg.Wait()
}

// relayCommand is `hull __relay`, the container half of the relay. It runs
// inside the instance's AppContainer.
func relayCommand() *cli.Command {
	return &cli.Command{
		Name:   "__relay",
		Hidden: true,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "addr"},
			&cli.StringFlag{Name: "sock-dir"},
			&cli.IntSliceFlag{Name: "port"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			addr, sockDir, ports := cmd.String("addr"), cmd.String("sock-dir"), cmd.IntSlice("port")
			var lns []net.Listener
			for _, p := range ports {
				ln, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(p)))
				if err != nil {
					fmt.Printf("listen on %s:%d: %v\n", addr, p, err)
					return err
				}
				lns = append(lns, ln)
			}
			fmt.Println(relayReadyLine)
			_ = os.Stdout.Close()
			var wg sync.WaitGroup
			for i, ln := range lns {
				wg.Go(func() {
					_ = relay.ServeContainer(ctx, ln, filepath.Join(sockDir, relay.SocketName(ports[i])), ports[i])
				})
			}
			wg.Wait()
			return nil
		},
	}
}

// processHostCommand is `hull __process-host <id>`, which a detached run
// leaves behind: it serves the host half of the relay, holds the job open,
// waits for the command to end, records how it ended, and terminates the
// job, which ends it too.
//
// When the record names a gateway, it joins it as the instance's proxy
// member, relays the proxy's port with the allowed ones and prints the port
// in its ready line. It holds the member's connection until it ends, so a
// stop or an rm, which terminate the job, end the member too. When the
// gateway ends the member first, it records the instance stopped and
// terminates the job, itself included.
func processHostCommand() *cli.Command {
	return &cli.Command{
		Name:   "__process-host",
		Hidden: true,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			s, err := globalStore(cmd)
			if err != nil {
				fmt.Println(err)
				return err
			}
			id := cmd.Args().First()
			state, err := s.GetInstance(id)
			if err != nil {
				fmt.Println(err)
				return err
			}
			ports, ready := state.LoopbackPorts, relayReadyLine
			if state.GatewaySocket != "" {
				conn, addr, err := joinGatewayProxy(state.GatewaySocket, id)
				if err != nil {
					fmt.Println(oneLine(err.Error()))
					return err
				}
				leave := watchProxyMember(conn, func() { stopOnGatewayLoss(s, id) })
				defer leave()
				port, err := proxyAddrPort(addr)
				if err != nil {
					fmt.Println(err)
					return err
				}
				ports = withProxyPort(ports, port)
				ready += " " + readyProxyPrefix + strconv.Itoa(port)
			}
			var listeners []net.Listener
			if len(ports) > 0 {
				sid, err := appcontainer.DeriveSID(state.AppContainer)
				if err != nil {
					fmt.Println(err)
					return err
				}
				if listeners, err = listenRelaySockets(aclLock(s), processSockDir(s, id), ports, sid); err != nil {
					fmt.Println(err)
					return err
				}
			}
			fmt.Println(ready)
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			go serveRelaySockets(ctx, listeners, ports)
			return superviseProcess(s, id)
		},
	}
}

// gatewayLostExit is the status a process instance ends with when the
// gateway ended its proxy member, the status hull's init exits with then.
const gatewayLostExit = 125

// stopOnGatewayLoss ends instance id once the gateway has ended its proxy
// member: it records the instance stopped with gatewayLostExit and
// terminates its job, which holds the caller too.
//
// It records under the start lock, so a detached run that has not started
// its command yet finds the record stopped and fails (gatewayEndedStart),
// and one that has is stopped here, its command with it. The run can never
// start the command after this and record it running.
func stopOnGatewayLoss(s *store.Store, id string) {
	unlock, err := lockProcessStart(s, id)
	if err != nil {
		log.Debugf("instance %s: %v", id, err)
		unlock = func() {}
	}
	state, err := s.GetInstance(id)
	if err != nil {
		unlock()
		return
	}
	job, found, err := openProcessJob(s, state)
	if err != nil || !found {
		unlock()
		return
	}
	appendInstanceLog(state, fmt.Sprintf("hull: the gateway %s ended the instance's proxy member; stopping the instance\n",
		state.GatewaySocket))
	recordProcessExit(s, state, gatewayLostExit, nil)
	unlock()
	_ = terminateJob(job, gatewayLostExit)
	_ = windows.CloseHandle(job)
}

// gatewayEndedStart reports whether the record cur says the gateway ended
// the instance's proxy member, as stopOnGatewayLoss records it, rather than
// a stop.
func gatewayEndedStart(cur *store.InstanceState) bool {
	return cur.Status == "stopped" && !cur.StoppedByUser && cur.ExitCode != nil && *cur.ExitCode == gatewayLostExit
}

// abandonStart ends what a detached run started in job before its command,
// the host process among it, and waits up to timeout for it to go, so the
// run's cleanup can remove the instance's directory.
func abandonStart(job windows.Handle, timeout time.Duration) {
	_ = terminateJob(job, gatewayLostExit)
	deadline := time.Now().Add(timeout)
	for {
		if n, err := jobActiveProcesses(job); err != nil || n == 0 || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// appendInstanceLog adds line to the instance's log, if it has one.
func appendInstanceLog(state *store.InstanceState, line string) {
	if state.LogFile == "" {
		return
	}
	f, err := os.OpenFile(state.LogFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// superviseProcess waits for the run to record the command's pid, then for
// the command to end, records the end, and terminates the job.
func superviseProcess(s *store.Store, id string) error {
	var state *store.InstanceState
	deadline := time.Now().Add(2 * time.Minute)
	for {
		cur, err := s.GetInstance(id)
		if err != nil {
			return err
		}
		if cur.PID > 0 && cur.Status == "running" {
			state = cur
			break
		}
		if cur.Status == "stopped" || time.Now().After(deadline) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	job, found, err := openProcessJob(s, state)
	if err != nil || !found {
		return err
	}
	defer func() { _ = windows.CloseHandle(job) }()
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(state.PID))
	if err != nil {
		_ = terminateJob(job, 1)
		return err
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	// A pid the job does not hold is not the command: it ended and the
	// number went to another process.
	if in, err := isProcessInJob(proc, job); err != nil || !in {
		recordProcessExit(s, state, 0, errors.New("gone"))
		_ = terminateJob(job, 1)
		return nil
	}
	code, err := waitProcessOrStop(context.Background(), proc, job)
	recordProcessExit(s, state, code, err)
	return terminateJob(job, 1)
}

// processStreams are a command's standard handles, and hull's copies of the
// ones it filters. A console output goes through the guest output filter
// over a pipe; a console input, and any stream that is not a console, is
// handed over as it is, except a console input, which is relayed through a
// pipe so the command never holds the user's console.
type processStreams struct {
	in, out, err windows.Handle
	childEnds    []*os.File
	hullEnds     []*os.File
	copies       []func()
	wg           sync.WaitGroup
}

func isConsole(h windows.Handle) bool {
	var mode uint32
	return windows.GetConsoleMode(h, &mode) == nil
}

func newProcessStreams(stdio processIO) (*processStreams, error) {
	p := &processStreams{}
	nul, err := openNUL()
	if err != nil {
		return nil, err
	}
	nulFile := os.NewFile(uintptr(nul), "NUL")
	p.childEnds = append(p.childEnds, nulFile)
	p.in, p.out, p.err = nul, nul, nul

	in := stdio.In
	if f, ok := in.(*os.File); ok && f != nil {
		if isConsole(windows.Handle(f.Fd())) {
			// Never the console's own input handle: a process holding it
			// can write keystrokes into the buffer the user's shell reads
			// next. The command gets a pipe that hull fills from the console.
			in = newConsoleReader(f)
		} else {
			p.in = windows.Handle(f.Fd())
			in = nil
		}
	}
	if in != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		p.childEnds = append(p.childEnds, r)
		p.hullEnds = append(p.hullEnds, w)
		p.in = windows.Handle(r.Fd())
		src := in
		p.copies = append(p.copies, func() { _, _ = io.Copy(w, src); _ = w.Close() })
	}
	out := func(dst io.Writer) (windows.Handle, error) {
		f, isFile := dst.(*os.File)
		if isFile && f != nil && !isConsole(windows.Handle(f.Fd())) {
			return windows.Handle(f.Fd()), nil
		}
		if dst == nil {
			return nul, nil
		}
		r, w, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		p.childEnds = append(p.childEnds, w)
		p.hullEnds = append(p.hullEnds, r)
		sink := dst
		if isFile {
			sink = guestTerminalWriter(f)
		}
		p.wg.Add(1)
		p.copies = append(p.copies, func() { defer p.wg.Done(); _, _ = io.Copy(sink, r) })
		return windows.Handle(w.Fd()), nil
	}
	if p.out, err = out(stdio.Out); err != nil {
		p.close()
		return nil, err
	}
	if p.err, err = out(stdio.Err); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

// started closes hull's copies of the child's ends and starts the copies.
func (p *processStreams) started() {
	for _, f := range p.childEnds {
		_ = f.Close()
	}
	p.childEnds = nil
	for _, c := range p.copies {
		go c()
	}
	p.copies = nil
}

// wait waits a while for the output copies to drain. A process the command
// left may hold a pipe open past the command's end; the job's end closes it.
func (p *processStreams) wait() {
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (p *processStreams) close() {
	for _, f := range p.childEnds {
		_ = f.Close()
	}
	for _, f := range p.hullEnds {
		_ = f.Close()
	}
	p.childEnds, p.hullEnds = nil, nil
}
