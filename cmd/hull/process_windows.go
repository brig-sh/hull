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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/internal/procinit"
	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"
)

// A process instance on Windows runs in an AppContainer of its own, with no
// capabilities, inside a job object that holds its whole tree. See
// internal/appcontainer for what the container closes, and
// processrun_windows.go for the run.

// processPlatform is the only image platform a process instance runs: an
// image built for this Windows.
func processPlatform() string {
	return "windows/" + runtime.GOARCH
}

// processRefusedFlags are the run flags that describe a VM, or that a
// Windows process instance does not honour yet. Each is refused by name.
var processRefusedFlags = []string{
	"wait-ip", "hypervisor", "shared-dir", "add-host", "annotation",
	"no-boot-assets", "stop-grace", "hostname",
}

// processOnlyFlags are the run flags only a process instance takes.
var processOnlyFlags = []string{"allow-loopback-port", "volume", "exec-host", "init", "idle"}

// checkProcessRunFlags refuses a flag the isolation cannot honour, naming it,
// before anything is pulled or created.
func checkProcessRunFlags(cmd *cli.Command) error {
	if cmd.IsSet("exec-host-dir") {
		return errors.New("--exec-host-dir is Linux only: on Windows a process instance reads the " +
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
	for _, name := range macOSOnlyRunFlagNames {
		if cmd.IsSet(name) {
			return errNotPorted("hull run --" + name)
		}
	}
	if netMode := cmd.String("net"); netMode != "none" {
		return fmt.Errorf("--net %s: a process instance has no network device; it reaches only "+
			"the loopback ports --allow-loopback-port names, through hull's relay, and the gateway "+
			"--gateway-sock names, through its proxy", netMode)
	}
	if cmd.IsSet("gateway-cidr") {
		return errors.New("--gateway-cidr: a process instance has no network device to give an address; " +
			"it joins the gateway as a proxy member, which takes only --gateway-sock")
	}
	if _, err := processInitMode(cmd); err != nil {
		return err
	}
	if err := checkIdle(cmd); err != nil {
		return err
	}
	for _, name := range processRefusedFlags {
		if cmd.IsSet(name) {
			return fmt.Errorf("--%s: a process instance is not a VM, so it has no use for this flag", name)
		}
	}
	for _, name := range []string{"mem", "cpus"} {
		if cmd.IsSet(name) {
			return fmt.Errorf("--%s: a process instance on Windows has no %s limit yet; "+
				"run it as a microVM for a limit", name, map[string]string{"mem": "memory", "cpus": "CPU"}[name])
		}
	}
	if cmd.IsSet("platform") && cmd.String("platform") != processPlatform() {
		return fmt.Errorf("--platform %s: a process instance runs only %s images", cmd.String("platform"), processPlatform())
	}
	return nil
}

// processInitMode returns the first process of a process instance on Windows
// for the run's --init, initHull or initNone. auto picks hull's init, which
// runs from the instance's own copy of hull.
func processInitMode(cmd *cli.Command) (string, error) {
	mode, err := parseInitMode(cmd.String("init"))
	if err != nil {
		return "", err
	}
	switch mode {
	case initURunit:
		return "", errors.New("--init urunit: urunit is a Linux init; a process instance on Windows " +
			"runs hull's init or none")
	case initAuto:
		return initHull, nil
	}
	return mode, nil
}

// initCommand returns the argv that runs command under hull's init from exe.
// An empty command leaves the init idle.
func initCommand(exe string, command []string) []string {
	out := []string{exe, procinit.CommandName}
	if len(command) > 0 {
		out = append(append(out, "--"), command...)
	}
	return out
}

// checkImagePlatform refuses an image that is not built for want. A single
// manifest is pulled whatever its config says, so the config is the last
// word on what the image is.
func checkImagePlatform(cfg *v1.ConfigFile, want string) error {
	if cfg == nil || cfg.OS == "" || cfg.Architecture == "" {
		return errors.New("image config names no platform")
	}
	if got := cfg.OS + "/" + cfg.Architecture; got != want {
		return fmt.Errorf("image is %s/%s, not %s; a process instance runs only an image built for this Windows",
			cfg.OS, cfg.Architecture, want)
	}
	return nil
}

// The layout of a process instance's directory: its home and tmp, which it
// writes; bin, which holds the copy of hull its relay runs from; sock, which
// holds the relay's sockets; and start.lock, which is hull's.

func processHomeDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "home")
}

func processTmpDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "tmp")
}

func processBinDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "bin")
}

func processSockDir(s *store.Store, id string) string {
	return filepath.Join(s.InstanceDir(id), "sock")
}

// storeRootOf is the store an instance record belongs to, from the log file
// the run put in the instance's directory, for a caller with only the
// record at hand.
func storeRootOf(s *store.Store, state *store.InstanceState) string {
	if s != nil {
		return s.RootDir()
	}
	if state.LogFile == "" {
		return ""
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(state.LogFile)))
}

// jobBasicAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobBasicAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// jobActiveProcesses is how many processes are in job.
func jobActiveProcesses(job windows.Handle) (uint32, error) {
	var info jobBasicAccounting
	err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.ActiveProcesses, err
}

// openProcessJob opens a process instance's job. found is false when no
// handle to it is open anywhere any more, which is when nothing of the
// instance runs: the job holds the whole tree and kills it on close.
func openProcessJob(s *store.Store, state *store.InstanceState) (job windows.Handle, found bool, err error) {
	root := storeRootOf(s, state)
	if root == "" {
		return 0, false, fmt.Errorf("instance %s: the record names no store", state.ID)
	}
	job, err = openJob(jobObjectName(root, state.ID))
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return job, true, nil
}

// instanceAlive reports whether anything of the instance state describes can
// still be running. A microVM is alive while its VMM may be. A process
// instance is alive while its job holds a process, and, like a microVM,
// while its record says starting with no pid.
func instanceAlive(s *store.Store, state *store.InstanceState) (bool, error) {
	iso, err := recordedIsolation(state)
	if err != nil {
		return false, err
	}
	if iso == isolation.MicroVM {
		return vmmMayBeLive(state), nil
	}
	if state.Status == store.StatusStarting && state.PID <= 0 {
		return true, nil
	}
	job, found, err := openProcessJob(s, state)
	if err != nil || !found {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(job) }()
	n, err := jobActiveProcesses(job)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// processStop ends every process of a process instance by terminating its
// job, waits up to timeout for them to go, and records the instance
// stopped. A process the job still holds after the wait is an error, and
// the record says stopped anyway, so the supervisor leaves it alone and a
// later stop or rm looks again.
func processStop(s *store.Store, state *store.InstanceState, timeout time.Duration) error {
	if unlock, err := lockProcessStart(s, state.ID); err == nil {
		defer unlock()
		if cur, err := s.GetInstance(state.ID); err == nil {
			*state = *cur
		}
	} else {
		log.Debugf("instance %s: %v", state.ID, err)
	}
	job, found, err := openProcessJob(s, state)
	if err != nil {
		markStopped(s, state, true)
		return fmt.Errorf("instance %s: %w", state.ID, err)
	}
	if !found {
		markStopped(s, state, true)
		return nil
	}
	defer func() { _ = windows.CloseHandle(job) }()
	if err := terminateJob(job, 1); err != nil {
		markStopped(s, state, true)
		return fmt.Errorf("instance %s: terminate its job: %w", state.ID, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		n, err := jobActiveProcesses(job)
		if err == nil && n == 0 {
			break
		}
		if time.Now().After(deadline) {
			markStopped(s, state, true)
			return fmt.Errorf("instance %s: %d process(es) of its job would not stop", state.ID, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
	markStopped(s, state, true)
	return nil
}

// lockProcessStart takes the start lock of process instance id, a lock on a
// file in its directory, and returns its release. See processStop.
func lockProcessStart(s *store.Store, id string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(s.InstanceDir(id), "start.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("instance %s: start lock: %w", id, err)
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("instance %s: start lock: %w", id, err)
	}
	return func() { _ = f.Close() }, nil
}

// aclLock is the file whose lock serializes the access list edits of every
// hull process on s.
func aclLock(s *store.Store) string {
	return filepath.Join(s.RootDir(), appcontainer.LockFile)
}

// releaseProcessInstance takes back what the run gave the instance's
// AppContainer: every access entry its SID was granted, then the profile.
// An entry on a path that is gone is not an error.
func releaseProcessInstance(s *store.Store, state *store.InstanceState) error {
	if state.AppContainer == "" {
		return nil
	}
	sid, err := appcontainer.DeriveSID(state.AppContainer)
	if err != nil {
		return fmt.Errorf("instance %s: %w", state.ID, err)
	}
	var errs []error
	for _, rec := range state.Grants {
		g, err := appcontainer.ParseGrant(rec)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := appcontainer.Revoke(aclLock(s), g.Path, sid); err != nil {
			errs = append(errs, err)
		}
	}
	if err := appcontainer.DeleteProfile(state.AppContainer); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("instance %s: taking back what its AppContainer was given: %w", state.ID, err)
	}
	return nil
}

// processIO is the standard streams of a command run in a process instance.
type processIO struct {
	In       io.Reader
	Out, Err io.Writer
}

// processExec runs argv in a process instance, in its AppContainer and its
// job, and returns its exit status. It never exits hull itself.
func processExec(s *store.Store, state *store.InstanceState, argv []string, cwd, userSpec string, _ bool,
	extraEnv []string, stdio processIO) (int, error) {
	if userSpec != "" && !isCurrentUser(userSpec) {
		return 0, fmt.Errorf("--user: a process instance runs as you; it cannot run a command as %q", userSpec)
	}
	if len(argv) == 0 {
		return 0, errors.New("exec: no command given")
	}
	if err := verifyHostBinary(state); err != nil {
		return 0, err
	}
	sid, err := appcontainer.DeriveSID(state.AppContainer)
	if err != nil {
		return 0, err
	}
	home, tmp := processHomeDir(s, state.ID), processTmpDir(s, state.ID)
	rootfs := ""
	var imageEnv []string
	if state.HostBinary == "" {
		rootfs = s.ImageRootfsDir(state.ImageDigest)
		cfg, err := loadImageConfig(s, state.ImageDigest)
		if err != nil {
			return 0, err
		}
		imageEnv = cfg.Config.Env
		if argv, err = resolveImageCommand(rootfs, imageEnv, argv); err != nil {
			return 0, err
		}
	}
	switch {
	case cwd == "":
		cwd = home
	case rootfs != "" && !volumeHolds(state.Volumes, cwd):
		cwd = mapImagePath(rootfs, cwd)
	}
	env := processEnv(os.Environ(), home, tmp, rootfs, imageEnv, extraEnv, state.LoopbackAddr, state.ProxyAddr)

	job, err := openJobForAssign(jobObjectName(s.RootDir(), state.ID))
	if err != nil {
		return 0, fmt.Errorf("instance %s is not running: %w", state.ID, err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	streams, err := newProcessStreams(stdio)
	if err != nil {
		return 0, err
	}
	defer streams.close()
	unlock, err := lockProcessStart(s, state.ID)
	if err != nil {
		return 0, err
	}
	if cur, err := s.GetInstance(state.ID); err != nil || cur.Status != "running" {
		unlock()
		return 0, fmt.Errorf("instance %s is not running", state.ID)
	}
	// The command has a console of its own, so Ctrl-C, Ctrl-Break and a
	// closed console reach hull only: end the command with hull.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	proc, err := spawnInJob(spawnSpec{
		Args: argv, Env: env, Dir: cwd,
		Stdin: streams.in, Stdout: streams.out, Stderr: streams.err,
		Job:          job,
		Flags:        processCreationFlags(false),
		AppContainer: appcontainer.NewAttributes(sid),
	})
	unlock()
	if err != nil {
		return 0, fmt.Errorf("exec in instance %s: %w", state.ID, err)
	}
	streams.started()
	defer func() { _ = windows.CloseHandle(proc.Process) }()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigs:
			_ = windows.TerminateProcess(proc.Process, 1)
		case <-done:
		}
	}()
	if _, err := windows.WaitForSingleObject(proc.Process, windows.INFINITE); err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
		return 0, err
	}
	streams.wait()
	return int(code), nil
}

// openJobForAssign opens a job by name to put another process in it, after
// checking this user owns it.
func openJobForAssign(name string) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	const jobObjectAssignProcess = 0x0001
	job, err := openJobObject(jobObjectAssignProcess|jobObjectQuery|jobObjectTerminate|windows.READ_CONTROL, namePtr)
	if err != nil {
		return 0, err
	}
	if err := checkJobOwner(job); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("job object %s: %w", name, err)
	}
	return job, nil
}

// isCurrentUser reports whether spec names the user hull runs as.
func isCurrentUser(spec string) bool {
	u, err := user.Current()
	if err != nil {
		return false
	}
	name := u.Username
	if _, short, ok := strings.Cut(name, `\`); ok {
		return strings.EqualFold(spec, name) || strings.EqualFold(spec, short)
	}
	return strings.EqualFold(spec, name)
}

// volumeHolds reports whether p is at or under one of the recorded volumes.
func volumeHolds(volumes []string, p string) bool {
	for _, v := range volumes {
		path := strings.TrimSuffix(v, ":ro")
		if appcontainer.SamePath(path, p) || appcontainer.Under(path, p) {
			return true
		}
	}
	return false
}

// mapImagePath maps a path the image names, C:\x, \x or /x, under rootfs. A
// relative one is mapped as if it started at the image's root, and a ".."
// stops at the image's root, as it would at a drive's.
func mapImagePath(rootfs, p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	if len(p) >= 2 && p[1] == ':' {
		p = p[2:]
	}
	return filepath.Join(rootfs, filepath.Clean(`\`+strings.TrimLeft(p, `\`)))
}

// mapImagePathList maps each entry of a ';'-separated list under rootfs.
func mapImagePathList(rootfs, v string) string {
	parts := strings.Split(v, ";")
	for i, part := range parts {
		if part != "" {
			parts[i] = mapImagePath(rootfs, part)
		}
	}
	return strings.Join(parts, ";")
}

// exeSuffixes are what a bare command name is tried with, as cmd.exe does.
var exeSuffixes = []string{"", ".exe", ".com", ".bat", ".cmd"}

// findExecutable returns the first of p with exeSuffixes that is a regular
// file.
func findExecutable(p string) (string, bool) {
	for _, ext := range exeSuffixes {
		if ext != "" && strings.EqualFold(filepath.Ext(p), ext) {
			continue
		}
		if fi, err := os.Stat(p + ext); err == nil && fi.Mode().IsRegular() {
			return p + ext, true
		}
	}
	return "", false
}

// imageCommand is the command an image whose config is cfg runs: its
// Entrypoint and Cmd, with the run's args in place of Cmd. An idle run runs
// none, whatever the image names.
func imageCommand(cfg v1.Config, args []string, idle bool) []string {
	if idle {
		return nil
	}
	cmd := cfg.Cmd
	if len(args) > 0 {
		cmd = args
	}
	return slices.Concat(cfg.Entrypoint, cmd)
}

// resolveImageCommand maps the image's command to a host path: a path is
// read under the image's root; a bare name is looked up on the image's PATH,
// mapped under the root, then on the host's PATH.
func resolveImageCommand(rootfs string, imageEnv, cmd []string) ([]string, error) {
	if len(cmd) == 0 || cmd[0] == "" {
		return nil, errors.New("the image names no command; give one after the image")
	}
	out := slices.Clone(cmd)
	name := cmd[0]
	if strings.ContainsAny(name, `\/:`) {
		p, ok := findExecutable(mapImagePath(rootfs, name))
		if !ok {
			return nil, fmt.Errorf("command %s is not in the image", name)
		}
		out[0] = p
		return out, nil
	}
	for _, kv := range imageEnv {
		k, v, _ := strings.Cut(kv, "=")
		if !strings.EqualFold(k, "PATH") {
			continue
		}
		for _, dir := range strings.Split(v, ";") {
			if dir == "" {
				continue
			}
			if p, ok := findExecutable(filepath.Join(mapImagePath(rootfs, dir), name)); ok {
				out[0] = p
				return out, nil
			}
		}
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("command %s is on neither the image's PATH nor the host's", name)
	}
	out[0] = p
	return out, nil
}

// resolveImageCwd is the image's WorkingDir mapped under rootfs when it is a
// directory there, a volume's path as it is, and home otherwise.
func resolveImageCwd(rootfs, workdir, home string, volumes []string) string {
	if workdir == "" {
		return home
	}
	if volumeHolds(volumes, workdir) {
		return workdir
	}
	if p := mapImagePath(rootfs, workdir); isDir(p) {
		return p
	}
	return home
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// processBaseEnv are the host variables a process instance inherits. The
// rest of hull's environment, a token among them, stays out.
var processBaseEnv = []string{
	"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "PATH", "OS", "PROCESSOR_ARCHITECTURE",
	"PROCESSOR_IDENTIFIER", "NUMBER_OF_PROCESSORS", "TZ", "LANG", "USERNAME", "USERDOMAIN", "COMPUTERNAME", "TERM",
}

// processEnv is the environment of a process instance's command: the host
// variables of processBaseEnv; the home, the temporary and the application
// data directories set to the instance's own; the image's Env with its PATH
// mapped under rootfs and put before the host's; each --env; and last
// HULL_LOOPBACK_ADDR, the instance's relay address, and the variables of
// proxyEnv for the instance's gateway proxy at proxy. Names compare without
// regard to case, as Windows has them, and a later one wins.
func processEnv(hostEnv []string, home, tmp, rootfs string, imageEnv, extra []string, loopback, proxy string) []string {
	var out []string
	set := func(k, v string) {
		out = slices.DeleteFunc(out, func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			return strings.EqualFold(name, k)
		})
		out = append(out, k+"="+v)
	}
	for _, kv := range hostEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if slices.ContainsFunc(processBaseEnv, func(b string) bool { return strings.EqualFold(b, k) }) {
			set(k, v)
		}
	}
	set("USERPROFILE", home)
	set("HOME", home)
	set("TEMP", tmp)
	set("TMP", tmp)
	set("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	set("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	hostPath := ""
	for _, kv := range out {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") {
			hostPath = v
		}
	}
	for _, kv := range imageEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if strings.EqualFold(k, "PATH") && rootfs != "" {
			v = mapImagePathList(rootfs, v)
			if hostPath != "" {
				v += ";" + hostPath
			}
		}
		set(k, v)
	}
	for _, kv := range extra {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			set(k, v)
		}
	}
	if loopback != "" {
		set("HULL_LOOPBACK_ADDR", loopback)
	}
	for _, kv := range proxyEnv(proxy, loopback) {
		k, v, _ := strings.Cut(kv, "=")
		set(k, v)
	}
	return out
}
