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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/brig-sh/hull/pkg/store"
	"golang.org/x/sys/unix"
)

// instanceAlive reports whether anything of the instance state describes can
// still be running, by the isolation it was run with. A record whose
// isolation this hull does not know is an error: it is not read as either.
//
// A microVM is alive while its VMM is: a "starting" record with no pid counts,
// since the VMM may have been spawned before the pid was written. A process
// instance is alive the same way, and while processMembers finds any process
// of it.
//
// s may be nil when only the record is at hand, as in the image-holder check;
// the exec'd processes are then found from the record's log, which the run
// keeps in the instance directory.
func instanceAlive(s *store.Store, state *store.InstanceState) (bool, error) {
	iso, err := recordedIsolation(state)
	if err != nil {
		return false, err
	}
	if iso == isolation.MicroVM {
		return vmmMayBeLive(state), nil
	}
	// The run saves this record just before the process starts and the pid
	// just after, and either step can be the last one hull took. stop marks
	// such a record stopped, after it has looked for the processes.
	if state.Status == store.StatusStarting && state.PID <= 0 {
		return true, nil
	}
	return len(processMembers(s, state)) > 0, nil
}

// groupMembers returns the members of group pgid, which hull made with its
// leader started at leaderStart. While that leader is alive every member is
// the instance's: the kernel does not hand out a live process's pid as a
// group id. Once the leader is gone the id may have come back as the group of
// a process that took the pid, became a leader and exited in turn, so a
// member is taken only when the instance's mark holds it.
func groupMembers(t map[int]hostproc.Entry, pgid int, leaderStart string, mark hostproc.SandboxMark) []int {
	if pgid <= 1 {
		return nil
	}
	all := hostproc.GroupMembers(t, pgid)
	if e, ok := t[pgid]; ok && leaderStart != "" && e.Start == leaderStart {
		return all
	}
	return slices.DeleteFunc(all, func(pid int) bool { return !mark.Holds(pid) })
}

// processMembers returns the live processes of a process instance, sorted,
// which a stop starts its walk from; the walk takes in their descendants by
// parent. They are:
//
//   - its own process, while the pid still carries the recorded start;
//   - the members of the group the run made (groupMembers);
//   - each process an exec started and the members of its group (pids/);
//   - every process of the user that the instance's sandbox mark holds
//     (processMark): one that left its group with setsid and whose parent
//     then exited, which neither the group nor a parent leads back to, among
//     them.
//
// The first three cover a process before sandbox-exec has applied the
// profile to itself, which the mark does not hold yet.
func processMembers(s *store.Store, state *store.InstanceState) []int {
	var members []int
	if hostproc.Alive(state.PID, state.ProcessStart) {
		members = append(members, state.PID)
	}
	mark := processMark(s, state)
	t, err := hostproc.Table()
	if err != nil {
		log.Debugf("instance %s: %v", state.ID, err)
	} else {
		members = append(members, groupMembers(t, state.ProcessGroup, state.ProcessStart, mark)...)
		members = append(members, hostproc.SandboxMembers(t, os.Getuid(), mark)...)
	}
	members = append(members, livePidsIn(t, processPidsDirOf(s, state), mark)...)
	slices.Sort(members)
	return slices.Compact(members)
}

// processPidsDirOf is the pids directory of the instance state describes, or
// "" when it cannot be told without a store.
func processPidsDirOf(s *store.Store, state *store.InstanceState) string {
	dir := processInstanceDirOf(s, state)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "pids")
}

// livePidsIn returns the processes an exec started that are still running,
// and the members of each one's group, sorted. Each exec leaves a file
// <dir>/<pid> holding "pid start"; it stays while its process or a member of
// its group is left, and is removed after. t is the process table, nil when
// it could not be read: only the recorded processes are looked at then.
func livePidsIn(t map[int]hostproc.Entry, dir string, mark hostproc.SandboxMark) []int {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var live []int
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		pid, start, ok := readPidFile(path)
		if !ok || strconv.Itoa(pid) != e.Name() {
			_ = os.Remove(path)
			continue
		}
		var found []int
		if hostproc.Alive(pid, start) {
			found = append(found, pid)
		}
		if t != nil {
			found = append(found, groupMembers(t, pid, start, mark)...)
		} else if len(found) == 0 {
			// Without a table the group cannot be looked at; the file stays.
			continue
		}
		if len(found) == 0 {
			_ = os.Remove(path)
			continue
		}
		live = append(live, found...)
	}
	slices.Sort(live)
	return slices.Compact(live)
}

// readPidFile reads one pids/<pid> file, "pid start\n".
func readPidFile(path string) (pid int, start string, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "", false
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return 0, "", false
	}
	pid, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, "", false
	}
	return pid, fields[1], true
}

// processRoots are the processes a stop of a process instance starts its walk
// from: processMembers.
func processRoots(s *store.Store, state *store.InstanceState) []int {
	return processMembers(s, state)
}

// stopTree is hostproc.StopTree, a seam so a test can report survivors.
var stopTree = hostproc.StopTree

// processStop freezes and kills every process of a process instance, then
// records it stopped. The record is marked stopped even when some process
// would not go, so the supervisor leaves it alone; the error names them, and
// instanceAlive still finds them, so a later stop or rm looks again.
//
// A run holds the instance's start lock from its starting record until the
// record names the pid, so the stop takes the lock and reads the record
// again: it then sees the pid of a process started meanwhile, and a run that
// had not started yet sees the stop's record and starts nothing.
func processStop(s *store.Store, state *store.InstanceState, timeout time.Duration) error {
	if unlock, err := lockProcessStart(s, state.ID); err == nil {
		defer unlock()
		if cur, err := s.GetInstance(state.ID); err == nil {
			*state = *cur
		}
	} else {
		log.Debugf("instance %s: %v", state.ID, err)
	}
	survivors, err := stopTree(processRoots(s, state), timeout)
	if err == nil && len(survivors) == 0 {
		// The group is empty now. Keeping its id would only cost a look at
		// the sandbox of each member of a later group that took it.
		state.ProcessGroup = 0
	}
	markStopped(s, state, true)
	if err != nil {
		return fmt.Errorf("instance %s: %w", state.ID, err)
	}
	if len(survivors) > 0 {
		return fmt.Errorf("instance %s: %d process(es) would not stop: %v", state.ID, len(survivors), survivors)
	}
	return nil
}

// lockProcessStart takes the start lock of process instance id, a lock on a
// file in its directory, and returns its release. See processStop.
func lockProcessStart(s *store.Store, id string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(s.InstanceDir(id), "start.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("instance %s: start lock: %w", id, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("instance %s: start lock: %w", id, err)
	}
	return func() { _ = f.Close() }, nil
}

// releaseProcessInstance undoes what the run did outside the instance's
// directory before rm removes it. On macOS that is nothing; the directory's
// file flags are cleared, so the removal can go through.
func releaseProcessInstance(s *store.Store, state *store.InstanceState) error {
	clearInstanceFlags(s.InstanceDir(state.ID))
	return nil
}

// clearInstanceFlags clears the file flags of everything in a process
// instance's directory, and opens up a directory hull cannot list, so the
// directory can be removed. The process writes its home and tmp, and chflags
// is a write: a file it marked uchg, or a directory it marked uappnd, would
// make the removal fail.
//
// A process of the instance may still run, one stop could not find, and swap
// an entry for a symlink while the walk goes on. So nothing is changed by a
// path that could cross a link: each entry is named relative to its
// directory's descriptor, its flags and mode are changed without following a
// link, and a directory is opened for the walk only when it is not a link. A
// link loses at most its own flags and mode; what it points to keeps both.
func clearInstanceFlags(dir string) {
	parent, err := unix.Open(filepath.Dir(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer func() { _ = unix.Close(parent) }()
	clearFlagsAt(parent, filepath.Base(dir))
}

// clearFlagsAt clears the flags of name in the directory dirfd holds, and
// when it is a directory, opens it up and walks into it.
func clearFlagsAt(dirfd int, name string) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return
	}
	if st.Flags != 0 {
		_ = clearFlagsNoFollow(dirfd, name)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return
	}
	if st.Mode&0o700 != 0o700 {
		_ = unix.Fchmodat(dirfd, name, uint32(st.Mode&0o7777|0o700), unix.AT_SYMLINK_NOFOLLOW)
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	d := os.NewFile(uintptr(fd), name)
	defer func() { _ = d.Close() }()
	names, _ := d.Readdirnames(-1)
	for _, n := range names {
		clearFlagsAt(fd, n)
	}
}

// sysSetattrlistat is setattrlistat(2)'s number in <sys/syscall.h>, the same
// on arm64 and amd64. x/sys/unix has no wrapper for it, and its constant is
// marked deprecated, as every raw syscall number there is.
const sysSetattrlistat = 524

// clearFlagsNoFollow sets the file flags of name in the directory dirfd
// holds to none, and of the link itself when name is a symlink: macOS has
// no lchflagsat, and setattrlistat(2) with FSOPT_NOFOLLOW is the call that
// is one. It needs no read permission on the file, as a descriptor would.
func clearFlagsNoFollow(dirfd int, name string) error {
	p, err := unix.BytePtrFromString(name)
	if err != nil {
		return err
	}
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	var flags uint32
	_, _, errno := syscall.Syscall6(sysSetattrlistat, uintptr(dirfd), uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags), unix.FSOPT_NOFOLLOW)
	if errno != 0 {
		return errno
	}
	return nil
}

// processIO is the standard streams of a command an exec runs.
type processIO struct {
	In       io.Reader
	Out, Err io.Writer
}

// processExec runs argv in a process instance, under the profile its run
// wrote, and returns its exit status. A command killed by a signal returns
// 128 plus the signal, as a shell reports it. It never exits hull itself.
//
// The command leads a session of its own, and so a group, which stop finds
// through the pids/<pid> record the exec leaves; the record stays while the
// group has a member. The exec holds the instance's start lock from its look
// at whether the instance runs until that record is written: a stop then
// either comes first, and the exec finds the instance stopped, or finds the
// record.
//
// Its streams reach hull's as processterm_darwin.go has it: on a pseudo-
// terminal of its own when stdin and stdout are terminals, through pipes for
// any other stream that is one, and as they are otherwise. With any stream on
// the user's terminal, what the command leaves is stopped when it ends, as a
// foreground run's is; without one its children may outlive it until stop.
// tty only matters when stdin is not a terminal, and there it is ignored.
func processExec(s *store.Store, state *store.InstanceState, argv []string, cwd, userSpec string, tty bool,
	extraEnv []string, stdio processIO) (int, error) {
	_, err := recordedIsolation(state)
	if err != nil {
		return 0, err
	}
	if userSpec != "" && !isCurrentUser(userSpec) {
		return 0, fmt.Errorf("--user: a process instance runs as you; it cannot run a command as %q", userSpec)
	}
	if len(argv) == 0 {
		return 0, errors.New("exec: no command given")
	}

	home := realOr(processHomeDir(s, state.ID))
	tmp := realOr(processTmpDir(s, state.ID))
	var rootfs, workdir string
	var imageEnv []string
	if state.HostBinary == "" {
		if rootfs, err = processImageRoot(s, state.ID); err != nil {
			return 0, err
		}
		cfg, err := ociclient.New(s).LoadImageConfig(state.ImageDigest)
		if err != nil {
			return 0, err
		}
		imageEnv, workdir = cfg.Config.Env, cfg.Config.WorkingDir
		if argv, err = resolveImageCommand(rootfs, argv, false); err != nil {
			return 0, err
		}
	}
	// An image path names the image's file, as the command does: a --cwd is
	// mapped as the run maps the image's WorkingDir.
	if cwd == "" {
		cwd = home
		if rootfs != "" {
			cwd = resolveImageCwd(rootfs, workdir, home, state.Volumes)
		}
	} else {
		cwd = resolveExecCwd(rootfs, cwd, state.Volumes)
	}

	profile, execMark, removeProfile, err := execProfile(s, state)
	if err != nil {
		return 0, err
	}
	defer removeProfile()
	full, err := sandboxArgv(profile, cwd, argv)
	if err != nil {
		return 0, err
	}
	// The proxy variables point the command at the instance's proxy member,
	// as they do for the run's command.
	env, err := sandboxEnv(os.Environ(), home, tmp, rootfs, imageEnv,
		slices.Concat(extraEnv, proxyEnv(state.ProxyAddr, state.LoopbackAddr)))
	if err != nil {
		return 0, err
	}
	envFile, err := sandboxEnvFile(s.InstanceDir(state.ID), env)
	if err != nil {
		return 0, err
	}
	defer func() { _ = envFile.Close() }()

	c := exec.Command(full[0], full[1:]...)
	c.Env = sandboxLauncherEnv(home, tmp)
	c.ExtraFiles = []*os.File{envFile}
	// The instance home, as for the run: hull's own directory is usually
	// under the user's home, which the profile denies, and the sandbox shell
	// would complain it cannot read where it starts.
	c.Dir = home
	onTerminal := anyTerminal(stdio.In, stdio.Out, stdio.Err)
	if _, ok := terminalFile(stdio.In); tty && !ok {
		log.Debugf("exec -t on instance %s: stdin is not a terminal; running without a pseudo-terminal", state.ID)
	}
	attach, err := attachProcess(c, stdio.In, stdio.Out, stdio.Err)
	if err != nil {
		return 0, fmt.Errorf("exec in instance %s: %w", state.ID, err)
	}

	// Ask for the signals before the start, so none lands between the two and
	// ends hull with the command still running. Each one is passed on to the
	// command's group: a Ctrl-C typed on a pseudo-terminal session reaches the
	// command through it, so whatever reaches hull was sent to hull.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)

	pid, start, pidFile, err := startExec(s, state, c)
	if err != nil {
		attach.finish()
		return 0, err
	}
	_ = envFile.Close()
	attach.started()
	defer func() {
		if pidFile == "" {
			return
		}
		// A child the command left in its group keeps the record, so stop
		// and rm still find it.
		if t, err := hostproc.Table(); err == nil && len(groupMembers(t, pid, start, processMark(s, state))) > 0 {
			return
		}
		_ = os.Remove(pidFile)
	}()

	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigs:
				_ = unix.Kill(-pid, sig.(syscall.Signal))
			case <-done:
				return
			}
		}
	}()
	if state.GatewaySocket != "" {
		go stopWithTheInit(s, state, done)
	}
	code, err := exitStatus(c.Wait())
	close(done)
	if onTerminal {
		stopExecGroup(state.ID, pid, execMark)
	}
	attach.finish()
	return code, err
}

// execInitPoll is how often an exec on a gateway instance looks whether the
// instance's init still runs.
const execInitPoll = 200 * time.Millisecond

// stopWithTheInit stops every process of a gateway instance, the exec's
// among them, once the instance's init is gone, and returns then or when
// done is closed. The init holds the proxy member: when the gateway ends the
// member the init kills its own sandbox and exits (procinit's gatewayLost),
// but an exec runs in a sandbox of its own, which the init cannot signal,
// and the profile still allows the member's port, which any local process
// may take next. As in a container, nothing of the instance outlives its
// init then.
func stopWithTheInit(s *store.Store, state *store.InstanceState, done <-chan struct{}) {
	t := time.NewTicker(execInitPoll)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		if hostproc.Alive(state.PID, state.ProcessStart) {
			continue
		}
		fmt.Fprintf(os.Stderr, "hull: instance %s: its init is gone, and with it the gateway's proxy member; "+
			"stopping the exec\n", state.ID)
		if survivors, err := stopTree(processRoots(s, state), 2*time.Second); err != nil || len(survivors) > 0 {
			log.Warnf("instance %s: stopping its processes: survivors %v, %v", state.ID, survivors, err)
		}
		return
	}
}

// startExec starts an exec's command c under the instance's start lock, once
// the record read again under the lock says the instance runs and the
// --exec-host binary still has its digest, and records it in pids/<pid>
// before it lets the lock go. It returns the pid, its start time and the
// record's path, "" when none could be written.
func startExec(s *store.Store, state *store.InstanceState, c *exec.Cmd) (pid int, start, pidFile string, err error) {
	unlock, err := lockProcessStart(s, state.ID)
	if err != nil {
		return 0, "", "", err
	}
	defer unlock()
	cur, err := s.GetInstance(state.ID)
	if err != nil {
		return 0, "", "", instanceReadError(state.ID, err)
	}
	*state = *cur
	alive, err := instanceAlive(s, state)
	if err != nil {
		return 0, "", "", err
	}
	if state.Status != "running" || !alive {
		return 0, "", "", fmt.Errorf("instance %s is not running", state.ID)
	}
	if err := verifyHostBinary(state); err != nil {
		return 0, "", "", err
	}
	if err := c.Start(); err != nil {
		return 0, "", "", fmt.Errorf("exec in instance %s: %w", state.ID, err)
	}
	pid = c.Process.Pid
	if start, err = hostproc.StartTime(pid); err != nil {
		log.Warnf("instance %s: reading the start time of exec pid %d: %v", state.ID, pid, err)
		return pid, "", "", nil
	}
	if pidFile, err = writeExecPid(s, state.ID, pid, start); err != nil {
		log.Warnf("instance %s: recording exec pid %d: %v", state.ID, pid, err)
		return pid, start, "", nil
	}
	return pid, start, pidFile, nil
}

// writeExecPid writes pids/<pid>, "pid start", whole: into a file beside the
// pids directory that is then renamed into it, so livePidsIn never reads one
// half written and takes it for a stale record.
func writeExecPid(s *store.Store, id string, pid int, start string) (string, error) {
	dir := processPidsDir(s, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(s.InstanceDir(id), ".pid-*")
	if err != nil {
		return "", err
	}
	_, werr := fmt.Fprintf(f, "%d %s\n", pid, start)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	path := filepath.Join(dir, strconv.Itoa(pid))
	if werr == nil {
		werr = os.Rename(f.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
		return "", werr
	}
	return path, nil
}

// stopExecGroup stops what an exec's command left once the command has ended
// and been reaped: what is left of the group it led, with the descendants,
// and the processes the exec's own sandbox mark holds (execProfile), those
// that left the group and were adopted by launchd among them. While any
// member of the group is left the kernel does not hand pid out again, so a
// process that carries pid is somebody else's, and the group is not looked
// at. The mark is the exec's alone, so nothing of another run or exec of the
// instance is taken.
func stopExecGroup(id string, pid int, mark hostproc.SandboxMark) {
	t, err := hostproc.Table()
	if err != nil {
		log.Debugf("instance %s: %v", id, err)
		return
	}
	var left []int
	if _, ok := t[pid]; !ok {
		left = hostproc.GroupMembers(t, pid)
	}
	left = append(left, hostproc.SandboxMembers(t, os.Getuid(), mark)...)
	if len(left) == 0 {
		return
	}
	slices.Sort(left)
	left = slices.Compact(left)
	if survivors, err := stopTree(left, 5*time.Second); err != nil || len(survivors) > 0 {
		log.Warnf("instance %s: stopping what the exec left: survivors %v, %v", id, survivors, err)
	}
}

// anyTerminal reports whether any of streams is a terminal.
func anyTerminal(streams ...any) bool {
	for _, s := range streams {
		if f, ok := s.(*os.File); ok && f != nil && isTerminal(int(f.Fd())) {
			return true
		}
	}
	return false
}

// exitStatus turns what Wait returned into a shell's exit status.
func exitStatus(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0, err
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal()), nil
	}
	return ee.ExitCode(), nil
}

// isCurrentUser reports whether spec, a name, a uid or uid:gid, names the
// user hull runs as: the only user a process instance can run anything as.
func isCurrentUser(spec string) bool {
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	if spec == uid || spec == uid+":"+gid {
		return true
	}
	u, err := user.Current()
	return err == nil && spec == u.Username
}

// realOr is p's real path, or p when it cannot be resolved.
func realOr(p string) string {
	if r, err := realPathUnder(p); err == nil {
		return r
	}
	return p
}
