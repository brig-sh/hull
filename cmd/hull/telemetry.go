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
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/brig-sh/hull/pkg/store"
	"github.com/brig-sh/hull/pkg/telemetry"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// telemetryClient is initialized in the root Before hook and used by the
// event call sites. Nil-safe: all methods no-op on nil.
var telemetryClient *telemetry.Client

// telemetryCmdName is the top-level subcommand of this invocation, for
// the command event.
var telemetryCmdName string

// telemetryDir is the telemetry state directory of this invocation. The
// uploader it starts is handed the same one.
var telemetryDir string

// unknownCommand stands in for a first token that is not one of hull's
// commands. The token can be anything the user typed: `hull ubuntu:latest`
// leaves the subcommand out, and only a real command name may leave the
// machine.
const unknownCommand = "unknown"

// knownCommand returns name when it names one of root's subcommands, by name
// or alias, and unknownCommand otherwise. An empty name stays empty.
func knownCommand(root *cli.Command, name string) string {
	if name == "" {
		return ""
	}
	for _, c := range root.Commands {
		if c.Name == name || slices.Contains(c.Aliases, name) {
			return name
		}
	}
	return unknownCommand
}

// topLevelCommand scans os.Args for the first non-flag token, skipping
// the one global flag that takes a separate value.
func topLevelCommand() string {
	skipNext := false
	for _, arg := range os.Args[1:] {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if arg == "--store-dir" || arg == "-store-dir" {
				skipNext = true
			}
			continue
		}
		return arg
	}
	return ""
}

// initTelemetry runs the consent flow. Invoked from the root
// Before hook, except for the telemetry subcommand itself (prompting for
// consent on the way to `telemetry off` would be absurd, so that path
// manages state directly) and the network-gateway daemon (a supervised
// child; its parent's command already counts).
//
// `hull version` is left out too, unless --dnt asks for an opt-out to be
// recorded. It is how a caller learns what this build can do before it runs
// anything, often from a fresh account, and a question about the binary
// should not cost a consent prompt or a state file. `hull --version` never
// reaches this hook, so the two spellings leave the same nothing behind.
func initTelemetry(cmd *cli.Command) {
	telemetryCmdName = topLevelCommand()
	if telemetryCmdName == "telemetry" || telemetryCmdName == "network-gateway" {
		return
	}
	if telemetryCmdName == "version" && !cmd.Bool("dnt") {
		return
	}
	telemetryCmdName = knownCommand(cmd, telemetryCmdName)
	// Without the leading v, as goreleaser's {{.Version}} spelled it when it was
	// stamped: every release before this one reported 0.1.0-rcN, and a v on the
	// next would split one series in two for anything that groups by version.
	version := strings.TrimPrefix(build.Version, "v")
	telemetryDir = telemetryStateDir(cmd)
	telemetryClient = telemetry.Init(telemetry.Config{
		StoreDir:  telemetryDir,
		Version:   version,
		OSVersion: telemetry.HostOS(),
		Uname:     telemetry.HostUname(),
		// CI counts as non-interactive (the conventional CI env var,
		// set by GitHub runners and most others): never prompt there,
		// even when the harness allocates a pty.
		Interactive: os.Getenv("CI") == "" && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())),
		Unattended:  cmd.Bool("unattended"),
		DNT:         cmd.Bool("dnt"),
		Stdin:       os.Stdin,
		Stderr:      os.Stderr,
	})
	if telemetryClient.Enabled() {
		log.Debug("telemetry enabled")
	}
	uploadQueued()
}

// uploadQueued starts the upload of what earlier commands left in the queues.
//
// Crashes are uploaded on the invocation after they happen, so the report
// survives even when the crash killed networking or skipped every defer. The
// uploader is a process of its own, so that neither init nor the exit path
// waits for it. Debug mode prints the queues to this invocation's stderr,
// which the uploader does not have.
//
// It does not wait for the exit of the command, which can be hours away for
// a run. A command that then queues its own event starts a second uploader
// when it exits. The two claim each file by rename, so none is sent twice.
func uploadQueued() {
	if telemetryClient.Debug() {
		telemetryClient.UploadPendingAsync()
	} else if telemetryClient.Pending() {
		startUploader()
	}
}

// telemetryStateDir is where this invocation keeps its telemetry state: next
// to the default store rather than inside it, and inside any other
// --store-dir as before. See telemetry.DefaultStateDir for why.
func telemetryStateDir(cmd *cli.Command) string {
	store := cmd.String("store-dir")
	if def := defaultStoreDir(); def != "" && absClean(store) == absClean(def) {
		if dir := telemetry.DefaultStateDir(); dir != "" {
			return dir
		}
	}
	return store
}

// absClean returns dir as an absolute, cleaned path, so a trailing slash or a
// relative spelling of the default store still names it.
func absClean(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}

// telemetryBackend is set at backend resolution in run.go so a crash
// report can say which VMM was in play.
var telemetryBackend string

// handlePanic is deferred first thing in main: it queues a crash report
// (panic type and scrubbed stack only), then preserves the familiar
// crash behavior -- stack on stderr, exit 2. Only main-goroutine panics
// arrive here; a panic on another goroutine still crashes uncaught.
func handlePanic(recovered any, stack []byte) {
	queueCrash(recovered, stack)
	fmt.Fprintf(os.Stderr, "panic: %v\n\n%s", recovered, stack)
	os.Exit(2)
}

// queueCrash writes the crash report for handlePanic.
func queueCrash(recovered any, stack []byte) {
	telemetryClient.CapturePanic(recovered, stack, telemetryCmdName, knownBackend(telemetryBackend))
}

// knownBackend returns backend when it is one of hull's VMM backends,
// "unknown" when it is not, and "" when none was resolved. The name comes
// from --hypervisor or an image annotation, and it is recorded before it is
// validated: a crash on the way can carry whatever was written there.
func knownBackend(backend string) string {
	switch backend {
	case "", "qemu", "vz", "hvi":
		return backend
	}
	return unknownCommand
}

// sendCommandEvent reports how this invocation ended. Called from the
// two exit funnels in main.go and from the exec frame loop, whose bare
// os.Exit skips both.
//
// The event goes to the outbox and an uploader sends it after this
// process has exited. A POST to the endpoint needs a TLS handshake, and
// an exit that waited for one took a few hundred milliseconds on every
// command, `hull exec` included.
//
// The events of a run are sent from this process, so the exit path still
// grants them a bounded grace: a detached `run` must not exit before its
// start event reaches a slow endpoint. Flush returns at once when nothing
// is in flight.
func sendCommandEvent(outcome, errClass string) {
	if telemetryCmdName == "" {
		return
	}
	fields := map[string]string{
		"command": telemetryCmdName,
		"outcome": outcome,
	}
	if errClass != "" {
		fields["error_class"] = errClass
	}
	if !queueCommandEvent(fields) {
		telemetryClient.Send("command", fields)
	}
	telemetryClient.Flush(telemetry.FlushTimeout)
}

// queueCommandEvent writes the command event to the outbox, starts an
// uploader for it, and returns whether the event is in the outbox.
//
// It returns false in debug mode, where Send prints the event, and when
// the outbox cannot be written. The caller sends the event itself then.
// An event whose uploader did not start stays in the outbox for the next
// command.
func queueCommandEvent(fields map[string]string) bool {
	if telemetryClient.Debug() || telemetryClient.Queue("command", fields) == "" {
		return false
	}
	startUploader()
	return true
}

// startUploader starts `hull telemetry flush` in a session of its own, with
// no terminal and no stdio, and does not wait for it to finish. It is a
// variable so that a test can count the calls and start no process.
var startUploader = func() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := uploaderCmd(exe, telemetryDir)
	if cmd.Start() != nil {
		return
	}
	// A run can outlive its uploader by hours. Wait reaps the uploader.
	go func() { _ = cmd.Wait() }()
}

// uploaderCmd returns the command startUploader starts.
func uploaderCmd(exe, stateDir string) *exec.Cmd {
	cmd := exec.Command(exe, "telemetry", "flush", "--state-dir", stateDir)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// flushTelemetry uploads the queues of stateDir and returns when it is done.
// It is the body of `hull telemetry flush`.
//
// The consent decision is read again here and never asked: the process has
// no terminal. It inherits the environment of the command that started it,
// so an opt-out or a suppress list of that command holds here too.
func flushTelemetry(stateDir string) {
	telemetry.Init(telemetry.Config{
		StoreDir:   stateDir,
		Version:    strings.TrimPrefix(build.Version, "v"),
		Unattended: true,
	}).UploadPending()
}

// errorClass buckets a command failure into the coarse, stable classes
// the schema documents -- Go error semantics only, never message text.
func errorClass(err error) string {
	var netErr net.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, os.ErrNotExist):
		return "not-found"
	case errors.Is(err, os.ErrPermission):
		return "permission"
	case errors.As(err, &netErr):
		return "network"
	default:
		return "other"
	}
}

// telemetryBackendSource records how the backend was chosen (flag,
// annotation or default), set at resolution in run.go.
var telemetryBackendSource string

// sendStartEvent reports a VMM launch attempt: which backend, how it
// was chosen, and whether the process started.
func sendStartEvent(backend string, started bool) {
	boot := "ok"
	if !started {
		boot = "fail"
	}
	telemetryClient.Send("start", map[string]string{
		"backend":        knownBackend(backend),
		"backend_source": telemetryBackendSource,
		"boot":           boot,
	})
}

// sendEndEvent reports the instance lifetime.
func sendEndEvent(backend string, lifetime time.Duration) {
	telemetryClient.Send("end", map[string]string{
		"backend":    knownBackend(backend),
		"duration_s": strconv.FormatInt(int64(lifetime.Seconds()), 10),
	})
}

// sendEndOnce emits the `end` event for an instance exactly once. The
// guard is persisted in InstanceState, so the foreground exit path and
// a `stop` (or a retried stop) never double-report the same VM.
func sendEndOnce(s *store.Store, state *store.InstanceState) {
	if state == nil || state.TelemetryEndSent {
		return
	}
	state.TelemetryEndSent = true
	_ = s.SaveInstance(state)
	end := state.ExitedAt
	if end.IsZero() {
		end = time.Now()
	}
	var dur time.Duration
	if !state.StartTime.IsZero() {
		dur = end.Sub(state.StartTime)
	}
	sendEndEvent(state.Backend, dur)
}

// Metrics sampling cadence. A rate needs two readings, so the first tick
// only takes a baseline; both of the first two come from the short warm-up
// rather than the full interval. A VM or an exec session that ended inside
// thirty seconds used to emit nothing at all, which biased everything we
// collected towards long-lived, mostly idle VMs.
//
// Variables rather than constants so a test can drive the sampler through
// both ticks without spending thirty-five seconds doing it.
var (
	metricsInterval       = 30 * time.Second
	metricsWarmupInterval = 5 * time.Second
)

// vmmCPUSample is one reading of a VMM process' cumulative CPU time, with
// the clock at the moment it was taken and the PID it came from.
//
// Utilization is the difference between two of these over the real time
// that passed. A single reading is not one: hull used to forward `ps -o
// %cpu` as `cpu_pct`, and that column is a decaying average over up to a
// minute, summed over the process' threads -- so four busy vCPUs read
// about 400, not 100, over a window that overlapped the next sample's.
type vmmCPUSample struct {
	pid  int
	cpu  time.Duration
	when time.Time
}

// sampleVMMProcess reads one process' RSS and cumulative CPU time.
func sampleVMMProcess(pid int) (rssKB string, cpu time.Duration, err error) {
	out, err := exec.Command("ps", "-o", "rss=,time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return "", 0, fmt.Errorf("ps: short output for pid %d", pid)
	}
	cpu, err = parsePSCPUTime(fields[1])
	if err != nil {
		return "", 0, err
	}
	return fields[0], cpu, nil
}

// parsePSCPUTime parses the `ps -o time=` column: CPU time accumulated
// across a process' threads, written as [minutes:]seconds.hundredths.
//
// The minutes field is unbounded -- Darwin never rolls it up into hours,
// so a VM with 41 hours on the clock reads "2463:28.96", not "41:03:28.96".
// (The day-and-hour shape belongs to `etime`, which is elapsed real time,
// not CPU time.) Reading from the last colon keeps this correct whatever
// the magnitude, and the hundredths survive at every size.
//
// A comma is accepted as the decimal separator. `time` is not localised
// today, but its neighbour is: under a comma-decimal locale `ps -o %cpu=`
// prints "198,8", and that is how it reached telemetry when hull forwarded
// the column verbatim -- as a string LogQL's `unwrap` cannot parse, so
// those samples were dropped at query time rather than merely being wrong.
// If `time` ever follows, the cost of not handling it is the same silence,
// and the cost of handling it is this line.
func parsePSCPUTime(s string) (time.Duration, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
	secs := s
	var mins float64
	if i := strings.LastIndex(s, ":"); i >= 0 {
		m, err := strconv.ParseFloat(s[:i], 64)
		if err != nil {
			return 0, fmt.Errorf("ps time %q: %w", s, err)
		}
		mins, secs = m, s[i+1:]
	}
	sec, err := strconv.ParseFloat(secs, 64)
	if err != nil {
		return 0, fmt.Errorf("ps time %q: %w", s, err)
	}
	return time.Duration((mins*60 + sec) * float64(time.Second)), nil
}

// cpuPercent turns two readings into the share of the guest's vCPUs that
// were busy between them, so 100 means every vCPU fully busy for the whole
// interval. The bool reports whether the two are comparable at all.
//
// Each rejection has a real path to it. Differing PIDs mean the vz helper
// cycled or a PID was reused, so the readings belong to two processes and
// their difference is meaningless (and frequently negative). An unknown
// vCPU count must not divide -- in Go that produces +Inf, and since
// cpu_pct ships as a string, "+Inf" would land in the data unremarked. A
// negative delta means the same thing a PID change does, arrived at
// without our noticing. None of these could happen while the sampler
// forwarded a string and did no arithmetic at all.
func cpuPercent(prev, cur vmmCPUSample, vcpus int) (float64, bool) {
	if prev.pid == 0 || prev.pid != cur.pid || vcpus <= 0 {
		return 0, false
	}
	elapsed := cur.when.Sub(prev.when).Seconds()
	if elapsed <= 0 {
		return 0, false
	}
	pct := (cur.cpu - prev.cpu).Seconds() / elapsed * 100 / float64(vcpus)
	if pct < 0 {
		return 0, false
	}
	return pct, true
}

// vcpusFromCmdLine reads the guest's vCPU count out of the VMM argv.
//
// The count is not a field on the instance record, but the argv that
// launched the VM is, and every backend carries the number in it: qemu
// takes `-smp`, vz and hvi take `--cpus`. Reading it from there rather
// than adding a field means an instance that was already running when hull
// was upgraded still normalises correctly, and it keeps the telemetry
// event's field list unchanged -- widening that list is what re-opens the
// consent question, and a vCPU count is not worth re-asking the world.
func vcpusFromCmdLine(argv []string) int {
	for i, a := range argv {
		var v string
		switch {
		case a == "-smp" || a == "--cpus":
			if i+1 < len(argv) {
				v = argv[i+1]
			}
		case strings.HasPrefix(a, "--cpus="):
			v = strings.TrimPrefix(a, "--cpus=")
		case strings.HasPrefix(a, "-smp="):
			v = strings.TrimPrefix(a, "-smp=")
		default:
			continue
		}
		if n, ok := parseCPUCount(v); ok {
			return n
		}
	}
	return 0
}

// parseCPUCount reads a vCPU count from a flag value. urunc always writes a
// bare integer, but qemu's own -smp accepts `cpus=4,sockets=1` too, so read
// that shape rather than silently taking zero from it.
func parseCPUCount(v string) (int, bool) {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n, true
	}
	for _, part := range strings.Split(v, ",") {
		if after, ok := strings.CutPrefix(part, "cpus="); ok {
			if n, err := strconv.Atoi(after); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// startVMMMetricsSampler samples the VMM process while a CLI is attached to
// it -- the foreground `run`, or an `exec` session on a detached VM (which
// is how a wrapped sandbox gets sampled while an agent session is active).
// startTime is the VM's launch time, so uptime is the VM's and not the
// sampler's; vcpus normalises the CPU reading and comes from the argv. A
// non-blocking per-instance flock keeps it to one sampler per VM, so a
// second attach never double-counts. Sampling stops when the returned stop
// is called, when the flock is dropped with the process, or when the VMM
// PID disappears.
//
// No sample is sent once stop has returned. The tick checks for stop and
// sends under the same mutex stop takes, so a tick still in its ps when the
// attach ends drops its sample. stop does not wait for that ps to finish.
// The client is read once here, so the goroutine never reads the global a
// test may be restoring.
func startVMMMetricsSampler(launcherPID int, backend string, vcpus int, startTime time.Time, instanceDir string) (stop func()) {
	client := telemetryClient
	if !client.Sends("metrics") {
		return func() {}
	}
	lock, err := os.OpenFile(filepath.Join(instanceDir, ".metrics.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		// Another attach already samples this instance.
		_ = lock.Close()
		return func() {}
	}
	var mu sync.Mutex
	stopped := false
	done := make(chan struct{})
	stop = func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			stopped = true
			close(done)
		}
	}
	go func() {
		defer func() {
			_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
			_ = lock.Close()
		}()
		// The warm-up also covers a vz helper that is not resolvable the
		// instant we attach: we retry every few seconds rather than every
		// thirty, and only settle to the full interval once a sample has
		// actually gone out.
		//
		// Both are read once here rather than per tick, so the goroutine
		// never races a test that is restoring them.
		warmup, steady := metricsWarmupInterval, metricsInterval
		interval := warmup
		timer := time.NewTimer(interval)
		defer timer.Stop()
		var prev vmmCPUSample
		vzHelper := 0

		// tick takes one sample and reports whether sampling continues. It
		// is a closure rather than the body of the select so that the timer
		// is rearmed exactly once per tick, after interval may have changed:
		// rearming before that kept the sampler on the warm-up cadence for
		// one extra sample, and rearming after an early `continue` would
		// have left the timer dead and the sampler silent.
		tick := func() bool {
			// Which PID actually is the VM? qemu and hvi run the guest
			// in-process, so the launcher is it. vz (Apple
			// Virtualization.framework) runs the guest in a separate
			// launchd-owned XPC helper -- the launcher is a thin wrapper
			// reading ~0% CPU -- so find the helper holding this
			// instance's files open and sample that.
			pid := launcherPID
			if backend == "vz" {
				if vzHelper == 0 || !pidAlive(vzHelper) {
					vzHelper = resolveVzHelper(instanceDir)
				}
				if vzHelper == 0 {
					return pidAlive(launcherPID) // helper not up yet, or VM gone
				}
				pid = vzHelper
			}
			rssKB, cpu, err := sampleVMMProcess(pid)
			if err != nil {
				if backend == "vz" {
					vzHelper = 0 // helper cycled; re-resolve next tick
				}
				// One ps failure is not the end of the VM. Only a PID that
				// is actually gone ends the sampler: qemu and hvi used to
				// return here and stop sampling for the rest of the attach,
				// where vz alone recovered.
				return pidAlive(launcherPID)
			}
			cur := vmmCPUSample{pid: pid, cpu: cpu, when: time.Now()}
			pct, ok := cpuPercent(prev, cur, vcpus)
			prev = cur
			if !ok {
				return true // baseline taken, or the two are not comparable
			}
			// A ps takes a while, over a second under -race. An attach that
			// ended meanwhile sends nothing.
			mu.Lock()
			defer mu.Unlock()
			if stopped {
				return false
			}
			client.Send("metrics", map[string]string{
				"backend":  knownBackend(backend),
				"rss_kb":   rssKB,
				"cpu_pct":  strconv.FormatFloat(pct, 'f', 1, 64),
				"uptime_s": strconv.FormatInt(int64(time.Since(startTime).Seconds()), 10),
			})
			interval = steady
			return true
		}

		for {
			select {
			case <-done:
				return
			case <-timer.C:
				if !tick() {
					return
				}
				timer.Reset(interval)
			}
		}
	}()
	return stop
}

// resolveVzHelper finds the com.apple.Virtualization.VirtualMachine XPC
// helper process that runs this instance's guest -- the one holding the
// instance's files open. Returns 0 if none is found (VM not up yet, or
// gone). Correlating on the instance dir is what keeps concurrent vz VMs
// mapped to the right helper, since the helpers are all reparented to
// launchd and cannot be told apart by ppid.
func resolveVzHelper(instanceDir string) int {
	out, err := exec.Command("pgrep", "-f", "com.apple.Virtualization.VirtualMachine").Output()
	if err != nil {
		return 0
	}
	for _, f := range strings.Fields(string(out)) {
		pid, perr := strconv.Atoi(f)
		if perr != nil || pid <= 0 {
			continue
		}
		files, ferr := exec.Command("lsof", "-p", f, "-Fn").Output()
		if ferr != nil {
			continue
		}
		if strings.Contains(string(files), instanceDir) {
			return pid
		}
	}
	return 0
}

// pidAlive reports whether pid is a live process (signal 0 probe).
func pidAlive(pid int) bool {
	return pid > 0 && unix.Kill(pid, 0) == nil
}

func telemetryCommand() *cli.Command {
	return &cli.Command{
		Name:  "telemetry",
		Usage: "control anonymous usage and crash telemetry (see docs/telemetry.md)",
		Commands: []*cli.Command{
			{
				Name:  "on",
				Usage: "enable telemetry",
				Action: func(_ context.Context, cmd *cli.Command) error {
					if err := telemetry.SetConsent(telemetryStateDir(cmd), true); err != nil {
						return fmt.Errorf("failed to record telemetry consent: %w", err)
					}
					fmt.Println("telemetry enabled")
					return nil
				},
			},
			{
				Name:  "off",
				Usage: "disable telemetry",
				Action: func(_ context.Context, cmd *cli.Command) error {
					if err := telemetry.SetConsent(telemetryStateDir(cmd), false); err != nil {
						return fmt.Errorf("failed to record telemetry opt-out: %w", err)
					}
					fmt.Println("telemetry disabled")
					return nil
				},
			},
			{
				Name:  "status",
				Usage: "show the effective telemetry state",
				Action: func(_ context.Context, cmd *cli.Command) error {
					fmt.Printf("telemetry: %s\n", telemetry.Status(telemetryStateDir(cmd)))
					return nil
				},
			},
			{
				// startUploader runs it. A person has no reason to.
				Name:   "flush",
				Usage:  "upload the queued telemetry events and crash reports",
				Hidden: true,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "state-dir", Usage: "telemetry state directory"},
				},
				Action: func(_ context.Context, cmd *cli.Command) error {
					dir := cmd.String("state-dir")
					if dir == "" {
						dir = telemetryStateDir(cmd)
					}
					flushTelemetry(dir)
					return nil
				},
			},
		},
	}
}
