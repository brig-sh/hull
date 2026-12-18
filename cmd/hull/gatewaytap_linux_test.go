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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/internal/cni"
	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/containerd/containerdtest"
	"github.com/brig-sh/hull/internal/netgw"
)

// The runtime runs the network hook as the executable that ran hull run,
// which under go test is this test binary. Run so, it is the hook, as hull
// would be, and never reaches the tests.
func init() {
	if len(os.Args) > 2 && os.Args[1] == "internal" && os.Args[2] == "oci-hook" {
		err := newApp().Run(context.Background(), os.Args)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// listenGatewayControl listens on a control socket, as a gateway does, and
// returns its path.
func listenGatewayControl(t *testing.T) string {
	t.Helper()
	control := filepath.Join(ownerOnlyTempDir(t), "gw.sock")
	l, err := net.Listen("unix", control)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return control
}

// A process instance joins the gateway through the hook, which is given
// the control socket, the address and the gateway's; the run refuses what
// the hook could not use before the daemon is dialled.
func TestProcessGatewayNetworkFlags(t *testing.T) {
	privateLogDirs(t)
	control := listenGatewayControl(t)
	t.Setenv("ROOTLESSKIT_STATE_DIR", "")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	n, err := processGatewayNetwork("shared", control, "10.87.0.10/24", "hull", "proc")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := instanceNetDir("hull", "proc")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{exe, "internal", "oci-hook",
		"--dir", dir,
		"--gateway-sock", control,
		"--gateway-cidr", "10.87.0.10/24",
		"--gateway-ip", "10.87.0.1",
	}
	if n.Mode != gatewayMode || n.GatewaySocket != control || n.Dir != dir ||
		string(n.ResolvConf) != "nameserver 10.87.0.1\n" {
		t.Errorf("network = %+v, want the gateway's, resolving through 10.87.0.1", n)
	}
	if n.Hook.Path != exe || !reflect.DeepEqual(n.Hook.Args, wantArgs) {
		t.Errorf("hook = %s %q, want %q", n.Hook.Path, n.Hook.Args, wantArgs)
	}
	if len(n.Hook.Env) != 1 || !strings.HasPrefix(n.Hook.Env[0], "PATH=") {
		t.Errorf("hook env = %q, want a PATH", n.Hook.Env)
	}

	// A relative socket is made absolute: the hook runs in the runtime's
	// working directory.
	t.Chdir(filepath.Dir(control))
	n, err = processGatewayNetwork("shared", filepath.Base(control), "10.87.0.10/24", "hull", "proc")
	if err != nil || n.GatewaySocket != control {
		t.Errorf("relative socket: network %+v, %v; want %s", n, err, control)
	}

	notSocket := filepath.Join(t.TempDir(), "file")
	err = os.WriteFile(notSocket, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(ownerOnlyTempDir(t), "gw.sock")
	closed, err := net.Listen("unix", gone)
	if err != nil {
		t.Fatal(err)
	}
	// Close leaves the file behind, as a killed gateway does.
	closed.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = closed.Close()

	for _, tc := range []struct {
		name, net, sock, cidr, want string
	}{
		{"net none", "none", control, "10.87.0.10/24", "--net none cannot be combined with --gateway-sock"},
		{"no cidr", "shared", control, "", "must be used together"},
		{"no socket", "shared", "", "10.87.0.10/24", "must be used together"},
		{"bad net", "host", control, "10.87.0.10/24", `invalid --net "host"`},
		{"gateway's own address", "shared", control, "10.87.0.1/24", "the gateway's own address"},
		{"missing socket", "shared", filepath.Join(t.TempDir(), "none.sock"), "10.87.0.10/24", "no gateway listens"},
		{"not a socket", "shared", notSocket, "10.87.0.10/24", "it is not a socket"},
		{"nobody answers", "shared", gone, "10.87.0.10/24", "connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := processGatewayNetwork(tc.net, tc.sock, tc.cidr, "hull", "proc")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// tapStubs stands in for the hook's privileged steps and records them.
type tapStubs struct {
	calls   []string
	joinErr error
	tap     *os.File
}

func stubTapSeams(t *testing.T, s *tapStubs) {
	t.Helper()
	oldPin, oldPinned := pinNetns, netnsPinned
	oldCreate, oldDelete, oldJoin := createTap, deleteLink, gatewayJoin
	t.Cleanup(func() {
		pinNetns, netnsPinned = oldPin, oldPinned
		createTap, deleteLink, gatewayJoin = oldCreate, oldDelete, oldJoin
	})
	pinNetns = func(netns, target string) error {
		s.calls = append(s.calls, "pin "+netns+" "+target)
		return os.WriteFile(target, nil, 0o444)
	}
	netnsPinned = func(target string) bool {
		_, err := os.Stat(target)
		return err == nil
	}
	createTap = func(netns, name string, addr netip.Prefix, gw netip.Addr) (*os.File, string, error) {
		s.calls = append(s.calls, fmt.Sprintf("create %s %s %s %s", netns, name, addr, gw))
		r, w, err := os.Pipe()
		if err != nil {
			return nil, "", err
		}
		_ = w.Close()
		s.tap = r
		return r, "02:00:00:00:00:01", nil
	}
	deleteLink = func(netns, name string) error {
		s.calls = append(s.calls, "delete "+netns+" "+name)
		return nil
	}
	gatewayJoin = func(control string, tap *os.File) error {
		same := "other"
		if tap == s.tap {
			same = "tap"
		}
		s.calls = append(s.calls, "join "+control+" "+same)
		return s.joinErr
	}
}

// runTapHook runs `hull internal oci-hook` as the runtime would for a process
// instance on the gateway.
func runTapHookCommand(t *testing.T, dir, control, event, state string) error {
	t.Helper()
	app := newApp()
	app.Reader = strings.NewReader(state)
	app.Writer = &bytes.Buffer{}
	return app.Run(context.Background(), []string{"hull", "internal", "oci-hook",
		"--dir", dir,
		"--gateway-sock", control,
		"--gateway-cidr", "10.87.0.10/24",
		"--gateway-ip", "10.87.0.1",
		event,
	})
}

// The hook pins the namespace, creates the tap there, hands it to the
// gateway and records the static address; postStop deletes the tap and
// releases the pin; a gateway that cannot take the tap leaves neither.
func TestOCIHookTapPath(t *testing.T) {
	stubs := &tapStubs{}
	stubTapSeams(t, stubs)
	dir := t.TempDir()
	control := "/run/gw.sock"
	pin := filepath.Join(dir, containerd.NetnsPinFile)
	result := filepath.Join(dir, networkResultFile)
	state := `{"ociVersion":"1.2.0","id":"proc","status":"creating","pid":4242,"bundle":"/b"}`

	err := runTapHookCommand(t, dir, control, "createRuntime", state)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"pin /proc/4242/ns/net " + pin,
		"create " + pin + " eth0 10.87.0.10/24 10.87.0.1",
		"join " + control + " tap",
	}
	if !reflect.DeepEqual(stubs.calls, want) {
		t.Errorf("createRuntime calls = %q, want %q", stubs.calls, want)
	}
	got, err := os.ReadFile(result)
	if err != nil || string(got) != `{"ip":"10.87.0.10","mac":"02:00:00:00:00:01","gateway":"10.87.0.1"}` {
		t.Errorf("%s = %s, %v; want the static address and the tap's MAC", networkResultFile, got, err)
	}
	// The hook's copy of the descriptor is closed: the gateway's is the one
	// that keeps the tap.
	_, err = stubs.tap.Stat()
	if !errors.Is(err, os.ErrClosed) {
		t.Errorf("the hook's tap after the join: %v, want it closed", err)
	}

	stubs.calls = nil
	err = runTapHookCommand(t, dir, control, "postStop", `{"ociVersion":"1.2.0","id":"proc","status":"stopped","bundle":"/b"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stubs.calls, []string{"delete " + pin + " eth0"}) {
		t.Errorf("postStop calls = %q, want the tap deleted", stubs.calls)
	}
	for _, path := range []string{pin, result} {
		_, err = os.Stat(path)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after postStop: %v, want it removed", filepath.Base(path), err)
		}
	}

	// A detach with nothing pinned, as hull rm runs after a postStop that
	// worked, deletes nothing and succeeds.
	stubs.calls = nil
	err = runTapHookCommand(t, dir, control, "detach", `{"ociVersion":"1.2.0","id":"proc","status":"stopped"}`)
	if err != nil || len(stubs.calls) != 0 {
		t.Errorf("detach with nothing pinned: calls %q, %v; want none", stubs.calls, err)
	}

	stubs.calls = nil
	stubs.joinErr = errors.New("reach the network gateway at /run/gw.sock: connection refused")
	err = runTapHookCommand(t, dir, control, "createRuntime", state)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("createRuntime with no gateway: error = %v, want the join's", err)
	}
	want = []string{
		"pin /proc/4242/ns/net " + pin,
		"create " + pin + " eth0 10.87.0.10/24 10.87.0.1",
		"join " + control + " tap",
		"delete " + pin + " eth0",
	}
	if !reflect.DeepEqual(stubs.calls, want) {
		t.Errorf("failed join calls = %q, want %q", stubs.calls, want)
	}
	for _, path := range []string{pin, result} {
		_, err = os.Stat(path)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after a failed join: %v, want none", filepath.Base(path), err)
		}
	}
	if reason := hookError(t, dir); !strings.Contains(reason, "connection refused") {
		t.Errorf("hook error = %q, want the join's for hull run to report", reason)
	}
}

// joinGatewayTap hands the descriptor itself to the gateway, which the
// gateway can read the device through after the hook has closed its own.
func TestJoinGatewayTapSendsTheDescriptor(t *testing.T) {
	control := filepath.Join(ownerOnlyTempDir(t), "gw.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: control, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	got := make(chan int, 1)
	go func() {
		conn, err := l.AcceptUnix()
		if err != nil {
			got <- -1
			return
		}
		defer func() { _ = conn.Close() }()
		_, fd, err := recvJoin(conn)
		if err != nil {
			fd = -1
		}
		got <- fd
	}()
	err = joinGatewayTap(control, w)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	fd := <-got
	if fd < 0 {
		t.Fatal("the gateway received no descriptor")
	}
	received := os.NewFile(uintptr(fd), "received")
	_, err = received.Write([]byte("frame"))
	_ = received.Close()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_, err = r.Read(buf)
	if err != nil || string(buf) != "frame" {
		t.Errorf("read %q, %v; want what the received descriptor wrote", buf, err)
	}

	err = joinGatewayTap(filepath.Join(t.TempDir(), "none.sock"), r)
	if err == nil || !strings.Contains(err.Error(), "reach the network gateway") {
		t.Errorf("join with no gateway: %v, want it refused", err)
	}
}

// gatewayMembers asks the gateway's API for its members.
func gatewayMembers(client *http.Client) ([]netgw.Member, error) {
	resp, err := client.Get("http://gateway/members")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var members []netgw.Member
	err = json.NewDecoder(resp.Body).Decode(&members)
	return members, err
}

// startTestGateway runs a network gateway in this process, with the gateway
// flags extra, and returns its control socket and a function that waits
// until the gateway lists want members.
func startTestGateway(t *testing.T, extra ...string) (string, func(want int, within time.Duration) []netgw.Member) {
	t.Helper()
	dir := shortSocketDir(t)
	sock := socketPath(t, dir, "gw.sock")
	api := socketPath(t, dir, "gw.api")
	ctx, cancel := context.WithCancel(context.Background())
	// Closed when the gateway returns, so both a wait that sees it exit
	// and the cleanup can tell.
	exited := make(chan struct{})
	var runErr error
	go func() {
		argv := []string{"hull", "network-gateway", "--socket", sock, "--api", api}
		runErr = newApp().Run(ctx, append(argv, extra...))
		close(exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", api)
		},
	}}
	awaitMembers := func(want int, within time.Duration) []netgw.Member {
		t.Helper()
		deadline := time.Now().Add(within)
		for {
			members, err := gatewayMembers(client)
			if err == nil && len(members) == want {
				return members
			}
			select {
			case <-exited:
				t.Fatalf("the gateway exited: %v", runErr)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("the gateway lists %+v (%v), want %d members", members, err, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return sock, awaitMembers
}

// A process instance on the gateway, against a daemon that runs runc: the
// gateway lists its tap, inspect shows the static address, the gateway
// answers from inside, and rm takes the member away.
func TestRunProcessOnGatewayThroughDaemon(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating a tap in the container's network namespace needs root")
	}
	privateFIFODir(t)
	privateLogDirs(t)
	noBundle(t)
	t.Setenv("HULL_BOOT_ASSETS", "")
	f := newInstanceFixture(t)
	sock, awaitMembers := startTestGateway(t)
	// As root, which keeps CAP_NET_RAW for busybox's ping: run under sudo,
	// the instance would run as the caller, with no capabilities.
	stubCaller(t, containerd.Caller{})
	awaitMembers(0, 5*time.Second)

	out, err := f.run(f.ns, "run", "-d", "--name", "gwproc", "--isolation", "process", "--userns", "off",
		"--init", "none", "--net", "shared", "--gateway-sock", sock, "--gateway-cidr", "10.87.0.10/24",
		containerdtest.TaskImage, "sleep", "60")
	t.Cleanup(func() { _, _ = f.run(f.ns, "rm", "--force", "gwproc") })
	if err != nil || out != "gwproc\n" {
		t.Fatalf("run = %q, %v; want the name", out, err)
	}

	members := awaitMembers(1, 10*time.Second)
	if members[0].Transport != "tap" {
		t.Errorf("member = %+v, want a tap", members[0])
	}

	out, err = f.run(f.ns, "inspect", "--json", "gwproc")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	var rec struct {
		IP      string `json:"ip"`
		Network string `json:"network"`
	}
	err = json.Unmarshal([]byte(out), &rec)
	if err != nil {
		t.Fatalf("inspect printed %q: %v", out, err)
	}
	if rec.IP != "10.87.0.10" || rec.Network != gatewayMode {
		t.Errorf("inspect = %+v, want 10.87.0.10 on the gateway", rec)
	}

	// The gateway's netstack answers its own address.
	stdout, stderr, err := f.runExec("", "gwproc", "--", "ping", "-c", "1", "-W", "2", "10.87.0.1")
	if err != nil {
		t.Errorf("ping the gateway: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}

	_, err = f.run(f.ns, "rm", "--force", "gwproc")
	if err != nil {
		t.Fatalf("rm --force: %v", err)
	}
	awaitMembers(0, 5*time.Second)
}

// pinTestNetns pins a fresh network namespace under a temporary directory
// and returns the path, or skips the test when this process cannot make
// one. The thread that makes it goes back to the test's namespace, so no
// thread of the test holds the new one.
func pinTestNetns(t *testing.T) string {
	t.Helper()
	pin := filepath.Join(t.TempDir(), "netns")
	type result struct{ pin, back error }
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			done <- result{pin: err}
			return
		}
		defer func() { _ = self.Close() }()
		var r result
		r.pin = unix.Unshare(unix.CLONE_NEWNET)
		if r.pin == nil {
			r.pin = cni.PinNetns("/proc/thread-self/ns/net", pin)
		}
		r.back = unix.Setns(int(self.Fd()), unix.CLONE_NEWNET)
		if r.back == nil {
			runtime.UnlockOSThread()
		}
		done <- r
	}()
	r := <-done
	if r.pin == nil {
		t.Cleanup(func() { _ = cni.UnpinNetns(pin) })
	}
	if r.back != nil {
		t.Fatalf("return to the test's network namespace: %v", r.back)
	}
	if r.pin != nil {
		t.Skipf("cannot pin a fresh network namespace: %v", r.pin)
	}
	return pin
}

// tunDescriptors counts this process's open descriptors of /dev/net/tun.
func tunDescriptors(t *testing.T) int {
	t.Helper()
	fds, err := filepath.Glob("/proc/self/fd/*")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range fds {
		l, err := os.Readlink(p)
		if err == nil && l == "/dev/net/tun" {
			n++
		}
	}
	return n
}

// The gateway drops a tap member whose namespace goes when nobody deleted
// the tap, as when the hook's postStop never runs, and keeps no descriptor
// of it: the descriptor it holds does not keep the namespace, so the kernel
// unregisters the tap and the gateway's read on it fails. Round after round,
// the gateway's tun descriptors go back to none.
func TestGatewayDropsTheTapOfAReleasedNetns(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating a network namespace and a tap needs root")
	}
	sock, awaitMembers := startTestGateway(t)
	awaitMembers(0, 5*time.Second)
	before := tunDescriptors(t)
	for round := range 3 {
		pin := pinTestNetns(t)
		tap, err := cni.CreateTap(pin, tapName, netip.MustParsePrefix("10.87.0.10/24"),
			netip.MustParseAddr("10.87.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		err = joinGatewayTap(sock, tap)
		_ = tap.Close()
		if err != nil {
			t.Fatal(err)
		}
		awaitMembers(1, 5*time.Second)
		if n := tunDescriptors(t); n != before+1 {
			t.Errorf("round %d: %d tun descriptors open with one member, want %d", round, n, before+1)
		}
		err = cni.UnpinNetns(pin)
		if err != nil {
			t.Fatal(err)
		}
		awaitMembers(0, 10*time.Second)
		deadline := time.Now().Add(5 * time.Second)
		for tunDescriptors(t) != before && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if n := tunDescriptors(t); n != before {
			t.Errorf("round %d: %d tun descriptors open after the member went, want %d", round, n, before)
		}
	}
}
