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

// Live proof of the profile's remaining denies. Each test runs a probe
// outside the sandbox first, to show the thing is reachable, and then under
// the real sandbox-exec, where it must not be. A deny that only appears in
// the profile text, such as a mistyped service name, passes the golden test
// and fails here.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// probeSource is a small C program the tests compile once and run inside and
// outside the sandbox. It prints key=value lines.
//
//	lookup NAME  bootstrap_look_up of a mach service: kr=<kern_return_t>
//	tiocsti      TIOCSTI on /dev/null: an errno of the device (ENODEV) when the kernel lets it through, 1 (EPERM) when denied
//	open <path>  read open of path: errno 0 when it opens
//	shm NAME     shm_open of a segment: errno 0 when it opens
//	shmmk NAME   create the segment and leave it; shmrm NAME unlinks it
//	msgmk KEY    create the SysV message queue and leave it; msgrm KEY removes it; msg KEY msgget: errno 0 when it opens
//	semmk KEY    the same for a SysV semaphore set (semrm, sem)
//	psemmk NAME  the same for a POSIX named semaphore (psemrm, psem)
//	bpf          open of /dev/bpf0: errno=13 (EACCES) as a user, 1 (EPERM) when the sandbox denies it
const probeSource = `
#include <errno.h>
#include <fcntl.h>
#include <servers/bootstrap.h>
#include <stdio.h>
#include <string.h>
#include <sys/ioctl.h>
#include <semaphore.h>
#include <sys/ipc.h>
#include <sys/mman.h>
#include <sys/msg.h>
#include <sys/sem.h>
#include <stdlib.h>
#include <unistd.h>
int main(int argc, char **argv) {
	if (argc == 3 && strcmp(argv[1], "lookup") == 0) {
		mach_port_t p;
		kern_return_t kr = bootstrap_look_up(bootstrap_port, argv[2], &p);
		printf("kr=%d\n", kr);
		return 0;
	}
	if (argc == 2 && strcmp(argv[1], "tiocsti") == 0) {
		int fd = open("/dev/null", O_RDWR);
		char c = 'x';
		int rc = ioctl(fd, TIOCSTI, &c);
		printf("errno=%d\n", rc == 0 ? 0 : errno);
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "open") == 0) {
		int fd = open(argv[2], O_RDONLY | O_NONBLOCK);
		printf("errno=%d\n", fd >= 0 ? 0 : errno);
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "shm") == 0) {
		int fd = shm_open(argv[2], O_RDWR);
		printf("errno=%d\n", fd >= 0 ? 0 : errno);
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "shmmk") == 0) {
		int fd = shm_open(argv[2], O_RDWR | O_CREAT, 0600);
		if (fd < 0 || ftruncate(fd, 4096) != 0) return 3;
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "shmrm") == 0) {
		return shm_unlink(argv[2]) == 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "msgmk") == 0) {
		return msgget((key_t)strtol(argv[2], 0, 0), IPC_CREAT | 0600) >= 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "msgrm") == 0) {
		int id = msgget((key_t)strtol(argv[2], 0, 0), 0);
		return id >= 0 && msgctl(id, IPC_RMID, 0) == 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "msg") == 0) {
		int id = msgget((key_t)strtol(argv[2], 0, 0), 0);
		printf("errno=%d\n", id >= 0 ? 0 : errno);
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "semmk") == 0) {
		return semget((key_t)strtol(argv[2], 0, 0), 1, IPC_CREAT | 0600) >= 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "semrm") == 0) {
		int id = semget((key_t)strtol(argv[2], 0, 0), 0, 0);
		return id >= 0 && semctl(id, 0, IPC_RMID) == 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "sem") == 0) {
		int id = semget((key_t)strtol(argv[2], 0, 0), 0, 0);
		printf("errno=%d\n", id >= 0 ? 0 : errno);
		return 0;
	}
	if (argc == 3 && strcmp(argv[1], "psemmk") == 0) {
		return sem_open(argv[2], O_CREAT, 0600, 1) != SEM_FAILED ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "psemrm") == 0) {
		return sem_unlink(argv[2]) == 0 ? 0 : 3;
	}
	if (argc == 3 && strcmp(argv[1], "psem") == 0) {
		sem_t *h = sem_open(argv[2], 0);
		printf("errno=%d\n", h != SEM_FAILED ? 0 : errno);
		return 0;
	}
	if (argc == 2 && strcmp(argv[1], "bpf") == 0) {
		int fd = open("/dev/bpf0", O_RDONLY);
		printf("errno=%d\n", fd >= 0 ? 0 : errno);
		return 0;
	}
	return 2;
}
`

// buildProbe compiles the probe into a directory outside the home, which the
// sandbox can read, and returns its path.
func buildProbe(t *testing.T) string {
	t.Helper()
	bin, err := buildC(t, "probe", probeSource)
	if err != nil {
		t.Skip(err)
	}
	return bin
}

// aeProbeSource sends one Apple event, ascr/gdte (get dynamic terminology),
// which reads only and needs no automation consent, to the application with
// the bundle id in argv[1], and prints the status: send=0 when the event was
// delivered and answered. It never waits on the user.
const aeProbeSource = `
#include <CoreServices/CoreServices.h>
#include <stdio.h>
#include <string.h>
int main(int argc, char **argv) {
	if (argc != 2) return 2;
	AEAddressDesc target;
	AppleEvent ev, reply;
	if (AECreateDesc(typeApplicationBundleID, argv[1], strlen(argv[1]), &target)) return 3;
	if (AECreateAppleEvent('ascr', 'gdte', &target, kAutoGenerateReturnID, kAnyTransactionID, &ev)) return 3;
	SInt32 version = 0x0101;
	AEPutParamPtr(&ev, keyDirectObject, typeSInt32, &version, sizeof(version));
	printf("send=%d\n", (int)AESendMessage(&ev, &reply, kAEWaitReply | kAENeverInteract, 300));
	return 0;
}
`

// buildC compiles src, with any extra compiler arguments, into a directory
// outside the home, which the sandbox can read, and returns the binary.
func buildC(t *testing.T, name, src string, extra ...string) (string, error) {
	t.Helper()
	cc, err := exec.LookPath("cc")
	if err != nil {
		return "", fmt.Errorf("no C compiler to build the %s", name)
	}
	dir, err := os.MkdirTemp("/tmp", "hull-probe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	srcPath := filepath.Join(dir, name+".c")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, name)
	// A Command Line Tools install can carry an SDK the linker cannot read, so
	// the default is tried first and every installed SDK after it.
	sdks, _ := filepath.Glob("/Library/Developer/CommandLineTools/SDKs/MacOSX*.sdk")
	var out []byte
	for _, sdk := range append([]string{""}, sdks...) {
		c := exec.Command(cc, slices.Concat([]string{"-o", bin, srcPath}, extra)...)
		if sdk != "" {
			c.Env = append(os.Environ(), "SDKROOT="+sdk)
		}
		if out, err = c.CombinedOutput(); err == nil {
			return bin, nil
		}
	}
	return "", fmt.Errorf("cannot build the %s: %v\n%s", name, err, out)
}

// probeOutside runs the probe in the test's own process tree.
func probeOutside(t *testing.T, bin string, args ...string) map[string]string {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("probe %v outside the sandbox: %v\n%s", args, err, out)
	}
	return logValues(string(out))
}

func TestLiveMachServicesDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	bin := buildProbe(t)
	for _, name := range []string{
		"com.apple.SecurityServer",
		"com.apple.pasteboard.1",
		"com.apple.nsurlsessiond",
		"com.apple.DiskArbitration.diskarbitrationd",
	} {
		t.Run(name, func(t *testing.T) {
			if got := probeOutside(t, bin, "lookup", name); got["kr"] != "0" {
				t.Skipf("%s is not reachable outside the sandbox either (kr=%s)", name, got["kr"])
			}
			id := "mach-" + strings.ReplaceAll(strings.TrimPrefix(name, "com.apple."), ".", "-")
			_, _, log, _ := liveScript(t, storeDir, id, nil, `"$1" lookup "$2"`, bin, name)
			if kr := logValues(log)["kr"]; kr == "" || kr == "0" {
				t.Errorf("bootstrap_look_up %s inside the sandbox: kr %q, want a failure:\n%s", name, kr, log)
			}
		})
	}
}

func TestLiveTIOCSTIAndBPFDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	bin := buildProbe(t)

	if got := probeOutside(t, bin, "tiocsti"); got["errno"] == "1" || got["errno"] == "0" {
		t.Skipf("TIOCSTI on /dev/null gives errno %s outside the sandbox", got["errno"])
	}
	_, _, log, _ := liveScript(t, storeDir, "sti", nil, `"$1" tiocsti`, bin)
	if got := logValues(log)["errno"]; got != "1" {
		t.Errorf("TIOCSTI inside the sandbox: errno %q, want 1 (EPERM from the profile):\n%s", got, log)
	}

	if _, err := os.Stat("/dev/bpf0"); err != nil {
		t.Skip("no /dev/bpf0 on this Mac")
	}
	if got := probeOutside(t, bin, "bpf"); got["errno"] == "1" {
		t.Skip("/dev/bpf0 is denied outside the sandbox too")
	}
	_, _, log, _ = liveScript(t, storeDir, "bpf", nil, `"$1" bpf`, bin)
	if got := logValues(log)["errno"]; got != "1" {
		t.Errorf("open /dev/bpf0 inside the sandbox: errno %q, want 1 (EPERM from the profile):\n%s", got, log)
	}
}

// open(1) and Apple events hand work to a process outside the sandbox. Both
// must fail inside it; the test skips only when sandbox-exec cannot run.
//
// `osascript -e 'tell application "Finder" to get name'` is no test of the
// rule: AppleScript answers the name of an application from its bundle and
// sends no event, inside the sandbox or out. A real event is sent here, by
// osascript and by a probe that reports the send's status.
func TestLiveLsopenAndAppleEventsDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	for i, open := range []string{
		// -j keeps Finder, which is always running, from coming to the front.
		`/usr/bin/open -g -j -b com.apple.finder >/dev/null 2>&1; echo "rc=$?"`,
		`/usr/bin/open -g -a Calculator >/dev/null 2>&1; echo "rc=$?"`,
	} {
		_, _, log, _ := liveScript(t, storeDir, "lsopen"+strconv.Itoa(i), nil, open)
		if rc := logValues(log)["rc"]; rc == "" || rc == "0" {
			t.Errorf("%s inside the sandbox: rc %q, want a failure:\n%s", open, rc, log)
		}
	}

	// The probe needs no consent and never waits on the user, so outside it
	// shows the event is delivered when nothing denies it.
	if bin, err := buildC(t, "aeprobe", aeProbeSource, "-framework", "CoreServices"); err != nil {
		t.Logf("%v; the osascript check below stands alone", err)
	} else {
		if out, err := exec.Command(bin, "com.apple.finder").CombinedOutput(); err != nil || logValues(string(out))["send"] != "0" {
			t.Logf("the probe's event is not delivered outside the sandbox either (%v): %s", err, out)
		}
		_, _, log, _ := liveScript(t, storeDir, "aeprobe", nil, `"$1" com.apple.finder; echo "rc=$?"`, bin)
		if send := logValues(log)["send"]; send == "" || send == "0" {
			t.Fatalf("an Apple event from the probe inside the sandbox: send %q, want a failure:\n%s", send, log)
		}
	}

	// A raw event, which osascript has to send. Outside, it may wait on an
	// automation prompt, so only the inside run is judged.
	const event = `/usr/bin/osascript -e 'tell application id "com.apple.finder" to «event ascrgdte» 257' >/dev/null 2>&1; ` +
		`echo "rc=$?"`
	_, _, log, _ := liveScript(t, storeDir, "events", nil, event)
	if rc := logValues(log)["rc"]; rc == "" || rc == "0" {
		t.Errorf("an Apple event from osascript inside the sandbox: rc %q, want a failure:\n%s", rc, log)
	}
}

func TestLiveInboundAndNonLoopbackDenied(t *testing.T) {
	storeDir := liveStore(t, false)

	// A listener the test owns, on every address, and the address of this Mac
	// on the network: the instance must not reach it, though the port answers
	// from outside.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	lan := ""
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
			lan = ipn.IP.String()
			break
		}
	}
	if lan == "" {
		t.Skip("this Mac has no non-loopback IPv4 address")
	}
	if out, err := exec.Command("/usr/bin/nc", "-G", "1", "-z", lan, strconv.Itoa(port)).CombinedOutput(); err != nil {
		t.Skipf("nc to %s:%d fails outside the sandbox: %v %s", lan, port, err, out)
	}
	_, _, log, _ := liveScript(t, storeDir, "lan", nil,
		`/usr/bin/nc -G 1 -z "$1" "$2" >/dev/null 2>&1; echo "lan=$?"`, lan, strconv.Itoa(port))
	if got := logValues(log)["lan"]; got == "" || got == "0" {
		t.Errorf("nc to %s:%d inside the sandbox: %q, want a refusal:\n%s", lan, port, got, log)
	}

	// Inbound: the instance listens and a client of ours sends a token. A
	// listener outside the sandbox reads it; inside it must not.
	const token = "inbound-token"
	listen := func(id string) string {
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := free.Addr().(*net.TCPAddr).Port
		_ = free.Close()
		go func() {
			deadline := time.Now().Add(6 * time.Second)
			for time.Now().Before(deadline) {
				c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(p), 200*time.Millisecond)
				if err == nil {
					_, _ = c.Write([]byte(token + "\n"))
					_ = c.Close()
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		var log string
		if id == "" {
			out, _ := exec.Command("/usr/bin/nc", "-l", "-w", "5", "127.0.0.1", strconv.Itoa(p)).CombinedOutput()
			log = string(out)
		} else {
			_, _, log, _ = liveScript(t, storeDir, id, nil,
				`/usr/bin/nc -l -w 5 127.0.0.1 "$1" 2>&1; echo "rc=$?"`, strconv.Itoa(p))
		}
		return log
	}
	if out := listen(""); !strings.Contains(out, token) {
		t.Skipf("a listener outside the sandbox did not get the token: %q", out)
	}
	if log := listen("inbound"); strings.Contains(log, token) {
		t.Errorf("a listener inside the sandbox received a connection:\n%s", log)
	}
}

func TestLiveSignalsOutsideDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	pid, done := startProcess(t, "/bin/sleep", "60")
	if err := exec.Command("/bin/kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
		t.Skipf("the test cannot signal its own sleep: %v", err)
	}
	_, _, log, _ := liveScript(t, storeDir, "sig", nil,
		`kill -TERM "$1" 2>/dev/null; echo "term=$?"; kill -0 "$1" 2>/dev/null; echo "zero=$?"`, strconv.Itoa(pid))
	got := logValues(log)
	if got["term"] == "0" || got["term"] == "" {
		t.Errorf("kill -TERM of a process outside the sandbox: %q, want a refusal:\n%s", got["term"], log)
	}
	select {
	case <-done:
		t.Errorf("the process outside the sandbox took the signal")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestLiveVolumesAndOtherInstancesUnreadable(t *testing.T) {
	storeDir := liveStore(t, true)

	if err := exec.Command("/bin/ls", "/Volumes").Run(); err != nil {
		t.Skipf("/Volumes cannot be listed outside the sandbox: %v", err)
	}
	// Another instance's files, in the same store.
	s, first, _, _ := liveScript(t, storeDir, "first", nil, `echo secret > "$HOME/token"; echo "pwd=$(pwd -P)"`)
	tokenFile := filepath.Join(realOf(t, processHomeDir(s, first.ID)), "token")
	if data, err := os.ReadFile(tokenFile); err != nil || string(data) != "secret\n" {
		t.Fatalf("the first instance's file: %q, %v", data, err)
	}
	const script = `if /bin/ls /Volumes >/dev/null 2>&1; then echo volumes=read; else echo volumes=denied; fi
if cat "$1" >/dev/null 2>&1; then echo other=read; else echo other=denied; fi
if /bin/ls "$2" >/dev/null 2>&1; then echo list=read; else echo list=denied; fi`
	_, _, log, _ := liveScript(t, storeDir, "second", nil, script, tokenFile, filepath.Dir(tokenFile))
	got := logValues(log)
	if got["volumes"] != "denied" || got["other"] != "denied" || got["list"] != "denied" {
		t.Errorf("volumes %q, another instance's file %q, its directory %q; want all denied:\n%s",
			got["volumes"], got["other"], got["list"], log)
	}
}

func TestLiveMountsDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	dir, err := os.MkdirTemp("/tmp", "hull-mount-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dmg := filepath.Join(dir, "t.dmg")
	if out, err := exec.Command("/usr/bin/hdiutil", "create", "-size", "2m", "-fs", "HFS+", "-volname", "hulltest", dmg).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create: %v\n%s", err, out)
	}
	mounted := func(mnt string) bool {
		out, _ := exec.Command("/sbin/mount").Output()
		return strings.Contains(string(out), " on "+mnt+" ")
	}
	detachAll := func(out string) {
		for line := range strings.SplitSeq(out, "\n") {
			if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "/dev/disk") {
				_ = exec.Command("/usr/bin/hdiutil", "detach", "-force", f[0]).Run()
			}
		}
	}

	// Outside the sandbox the image mounts on the directory.
	ctrl := filepath.Join(dir, "ctrl")
	if err := os.Mkdir(ctrl, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/usr/bin/hdiutil", "attach", "-nobrowse", "-mountpoint", ctrl, dmg).CombinedOutput()
	ok := err == nil && mounted(realOf(t, ctrl))
	detachAll(string(out))
	if !ok {
		t.Skipf("hdiutil does not mount the image outside the sandbox: %v\n%s", err, out)
	}
	_ = exec.Command("/usr/bin/hdiutil", "detach", "-force", ctrl).Run()

	// Inside, DiskArbitration and the mount deny keep it from mounting. The
	// attach may still map the image to a device, so the devices it printed
	// are detached afterwards.
	mnt := filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, log, _ := liveScript(t, storeDir, "mount", nil,
		`/usr/bin/hdiutil attach -nobrowse -mountpoint "$1" "$2" 2>&1; echo "rc=$?"`, mnt, dmg)
	detachAll(log)
	if mounted(realOf(t, mnt)) {
		_ = exec.Command("/usr/bin/hdiutil", "detach", "-force", mnt).Run()
		t.Errorf("the image is mounted on %s by an instance:\n%s", mnt, log)
	}
}

// TestLiveOtherTerminalsDenied holds that an instance cannot open the user's
// other terminals: a read takes the keystrokes typed there.
func TestLiveOtherTerminalsDenied(t *testing.T) {
	storeDir := liveStore(t, false)
	bin := buildProbe(t)
	matches, _ := filepath.Glob("/dev/ttys[0-9]*")
	tty := ""
	for _, m := range matches {
		if got := probeOutside(t, bin, "open", m); got["errno"] == "0" {
			tty = m
			break
		}
	}
	if tty == "" {
		t.Skip("no terminal of this user to open")
	}
	_, _, log, _ := liveScript(t, storeDir, "ttys", nil, `"$1" open "$2"`, bin, tty)
	if got := logValues(log)["errno"]; got != "1" {
		t.Errorf("open %s inside the sandbox: errno %q, want 1 (EPERM from the profile):\n%s", tty, got, log)
	}
}

// An instance makes a pseudo-terminal of its own, as script(1), expect or a
// pty library do, and still cannot open another terminal of the user's: one
// held open outside the sandbox is denied for write and for read.
func TestLiveOwnPseudoTerminal(t *testing.T) {
	storeDir := liveStore(t, false)
	if _, err := os.Stat("/usr/bin/script"); err != nil {
		t.Skip("no script(1) to make a terminal")
	}
	_, other := newPTY(t)
	if f, err := os.OpenFile(other.Name(), os.O_WRONLY|unix.O_NOCTTY, 0); err != nil {
		t.Skipf("the terminal %s does not open outside the sandbox either: %v", other.Name(), err)
	} else {
		_ = f.Close()
	}
	const script = `/usr/bin/script -q /dev/null /usr/bin/true </dev/null >/dev/null 2>&1; echo "own=$?"
if (exec 3>"$1") 2>/dev/null; then echo otherwrite=open; else echo otherwrite=denied; fi
if (exec 3<"$1") 2>/dev/null; then echo otherread=open; else echo otherread=denied; fi`
	_, _, log, _ := liveScript(t, storeDir, "ownpty", nil, script, other.Name())
	got := logValues(log)
	if got["own"] != "0" {
		t.Errorf("script(1) inside the sandbox: status %q, want 0:\n%s", got["own"], log)
	}
	if got["otherwrite"] != "denied" || got["otherread"] != "denied" {
		t.Errorf("another terminal %s inside the sandbox: write %s, read %s; want both denied:\n%s",
			other.Name(), got["otherwrite"], got["otherread"], log)
	}
}

// cfprefsd reads and writes the user's preferences for the caller, from
// outside the sandbox, so only the preference denies keep a domain from an
// instance. The same profile without them reads and changes it: the denies
// are what holds. The store is under the home, as ~/.hull is: the instance's
// HOME, which CFPreferences reads, is then under the user's home too.
func TestLivePreferencesDenied(t *testing.T) {
	storeDir := liveStore(t, true)
	domain := fmt.Sprintf("io.hull.livetest.%d", os.Getpid())
	if out, err := exec.Command("/usr/bin/defaults", "write", domain, "secret", "outside").CombinedOutput(); err != nil {
		t.Skipf("defaults write outside the sandbox: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/usr/bin/defaults", "delete", domain).Run() })
	value := func() string {
		out, _ := exec.Command("/usr/bin/defaults", "read", domain, "secret").Output()
		return strings.TrimSpace(string(out))
	}
	const script = `echo "read=$(/usr/bin/defaults read "$1" secret 2>/dev/null)"
/usr/bin/defaults write "$1" secret inside 2>/dev/null; echo "write=$?"`
	s, state, log, _ := liveScript(t, storeDir, "prefs", nil, script, domain)
	got := logValues(log)
	if got["read"] != "" || got["write"] == "0" || value() != "outside" {
		t.Errorf("preferences inside the sandbox: read %q, write status %s, value now %q; want nothing read "+
			"and the value kept:\n%s", got["read"], got["write"], value(), log)
	}

	// The control: the instance's own profile without the two denies.
	profile, err := os.ReadFile(processProfilePath(s, state.ID))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(profile), "(deny user-preference-read)\n(deny user-preference-write)\n", "", 1)
	if text == string(profile) {
		t.Fatalf("the profile has no preference denies:\n%s", profile)
	}
	bare := filepath.Join(t.TempDir(), "bare.sb")
	if err := os.WriteFile(bare, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(sandboxExecPath, "-f", bare, "/bin/sh", "-c", script, "hull-live", domain)
	c.Dir = realOf(t, processHomeDir(s, state.ID))
	c.Env = append(os.Environ(), "HOME="+c.Dir)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("the profile without the denies: %v\n%s", err, out)
	}
	if got := logValues(string(out)); got["read"] != "outside" || got["write"] != "0" || value() != "inside" {
		t.Errorf("without the denies: read %q, write status %s, value %q; want the domain reached, "+
			"or the denies prove nothing:\n%s", got["read"], got["write"], value(), out)
	}
}

// The terminal the process holds still has a name: tty(1) and ttyname(3)
// stat the node, which the profile allows, though it opens none of them.
func TestLiveOwnTerminalResolves(t *testing.T) {
	storeDir := liveStore(t, false)
	if _, err := os.Stat("/usr/bin/script"); err != nil {
		t.Skip("no script(1) to make a terminal")
	}
	s, state := liveRun(t, storeDir, "owntty", "--exec-host", "/bin/sleep", "--", "300")
	// script(1) runs the sandbox on a new pseudo-terminal, which is then its
	// controlling terminal.
	c := exec.Command("/usr/bin/script", "-q", "/dev/null", sandboxExecPath, "-f", processProfilePath(s, state.ID),
		"/bin/sh", "-c", `tty; echo "rc=$?"`)
	c.Dir = realOf(t, processHomeDir(s, state.ID))
	c.Stdin = strings.NewReader("")
	out, err := c.Output()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	got := logValues(strings.ReplaceAll(string(out), "\r", ""))
	if got["rc"] != "0" || !strings.Contains(string(out), "/dev/ttys") {
		t.Errorf("tty inside the sandbox on its own terminal: %q, want its name and rc=0", out)
	}
}
