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
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/internal/netgw"
	"github.com/brig-sh/hull/pkg/store"
)

// listenKeepingFile listens on path and returns a listener whose socket file
// stays when it is closed, as the file of a gateway that was killed does.
func listenKeepingFile(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	l.SetUnlinkOnClose(false)
	return l
}

// serveAndClose accepts connections on l and closes each, until l is closed.
func serveAndClose(l net.Listener) {
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

func TestWindowsClaimUnixSocketCreatesAMissingSocket(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	l, err := claimUnixSocket(path)
	if err != nil {
		t.Fatalf("claim of a free path: %v", err)
	}
	defer func() { _ = l.Close() }()
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("path after the claim: %v, %v; want an AF_UNIX socket", info, err)
	}
}

func TestWindowsClaimUnixSocketRefusesALiveListener(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	live, err := claimUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Close() }()
	serveAndClose(live)

	_, err = claimUnixSocket(path)
	if err == nil || !strings.Contains(err.Error(), "in use by a running gateway") {
		t.Fatalf("claim of a live socket: %v, want one saying it is in use by a running gateway", err)
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Fatalf("the live gateway no longer answers at %s: %v", path, err)
	} else {
		_ = c.Close()
	}
}

func TestWindowsClaimUnixSocketClearsAStaleSocket(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	dead := listenKeepingFile(t, path)
	_ = dead.Close()
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("setup: the stale socket file is %v, %v", info, err)
	}

	l, err := claimUnixSocket(path)
	if err != nil {
		t.Fatalf("claim of a stale socket: %v", err)
	}
	defer func() { _ = l.Close() }()
	serveAndClose(l)
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("the new listener does not answer: %v", err)
	}
	_ = c.Close()
}

func TestWindowsClaimUnixSocketRefusesAFileThatIsNotASocket(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := claimUnixSocket(path)
	if err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("claim over a file: %v, want a refusal saying it is not a socket", err)
	}
	if b, rerr := os.ReadFile(path); rerr != nil || string(b) != "mine" {
		t.Fatalf("the file was touched: %q, %v", b, rerr)
	}
}

// aclTrustees returns the principals of the allow entries in the DACL of
// path, read back from the file system as SDDL.
func aclTrustees(t *testing.T, path string) (sddl string, trustees []*windows.SID) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read the access list of %s: %v", path, err)
	}
	sddl = sd.String()
	for _, m := range regexp.MustCompile(`\(A;[^;]*;[^;]*;[^;]*;[^;]*;([^)]+)\)`).FindAllStringSubmatch(sddl, -1) {
		sid, err := windows.StringToSid(m[1])
		if err != nil {
			t.Fatalf("trustee %q in %s: %v", m[1], sddl, err)
		}
		trustees = append(trustees, sid)
	}
	return sddl, trustees
}

// The API socket takes the owner-only list of the directory it is bound in:
// entries for the user, SYSTEM and Administrators, and none for Everyone,
// Users or Authenticated Users.
func TestWindowsAPISocketDACLIsOwnerOnly(t *testing.T) {
	dir := socketPath(t, shortSocketDir(t), "api")
	path := filepath.Join(dir, "gw.api")
	l, err := claimOwnerOnlyUnixSocket(path)
	if err != nil {
		t.Fatalf("claim of an API socket in a new directory: %v", err)
	}
	defer func() { _ = l.Close() }()

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	allowed := []*windows.SID{user.User.Sid}
	for _, s := range []string{"SY", "BA"} {
		sid, err := windows.StringToSid(s)
		if err != nil {
			t.Fatal(err)
		}
		allowed = append(allowed, sid)
	}
	forbidden := map[string]string{"WD": "Everyone", "BU": "Users", "AU": "Authenticated Users"}

	for _, p := range []string{dir, path} {
		sddl, trustees := aclTrustees(t, p)
		t.Logf("DACL of %s: %s", p, sddl)
		if len(trustees) == 0 {
			t.Errorf("%s has no allow entries", p)
		}
		for _, tr := range trustees {
			ok := false
			for _, a := range allowed {
				ok = ok || windows.EqualSid(tr, a)
			}
			if !ok {
				t.Errorf("%s has an entry for %s", p, tr)
			}
			for abbr, name := range forbidden {
				if want, err := windows.StringToSid(abbr); err == nil && windows.EqualSid(tr, want) {
					t.Errorf("%s has an entry for %s", p, name)
				}
			}
		}
	}
}

// A parent hull cannot verify is refused before anything is bound, and the
// error names it.
func TestWindowsAPISocketRefusesADirectoryOpenToUsers(t *testing.T) {
	dir := shortSocketDir(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// A protected list that grants BUILTIN\Users beside the owner.
	setDirDACL(t, dir, "D:PAI(A;OICI;FA;;;BU)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	path := filepath.Join(dir, "gw.api")
	l, err := claimOwnerOnlyUnixSocket(path)
	if err == nil {
		_ = l.Close()
		t.Fatal("an API socket was bound in a directory open to Users")
	}
	for _, want := range []string{dir, "owner-only directory", "BUILTIN\\Users"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if _, serr := os.Lstat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("a socket file exists after the refusal: %v", serr)
	}
}

func TestWindowsAPISocketRefusesAnUnprotectedDirectory(t *testing.T) {
	dir := socketPath(t, shortSocketDir(t), "inherits")
	if err := os.Mkdir(dir, 0o700); err != nil { // inherits the parent's entries
		t.Fatal(err)
	}
	// Whatever the parent grants, an unprotected list is not one hull made.
	l, err := claimOwnerOnlyUnixSocket(filepath.Join(dir, "gw.api"))
	if err == nil {
		_ = l.Close()
		t.Fatal("an API socket was bound in a directory that inherits its access list")
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("error %q does not name %s", err, dir)
	}
}

func setDirDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

// The forwards and members endpoints answer a client that dials the API
// socket the way brig and hull do.
func TestWindowsAPISocketServesForwardsAndMembers(t *testing.T) {
	path := filepath.Join(socketPath(t, shortSocketDir(t), "api"), "gw.api")
	l, err := claimOwnerOnlyUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/forwards", forwardsHandler(&fakeForwards{}))
	joined := time.Now().UTC().Truncate(time.Second)
	mux.Handle("GET /members", membersHandler(fakeMembers{{Transport: "qemu", JoinedAt: joined}}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()

	client := &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}},
		Timeout: 5 * time.Second,
	}
	defer client.CloseIdleConnections()

	resp, err := client.Get("http://gateway/members")
	if err != nil {
		t.Fatalf("GET /members: %v", err)
	}
	var members []netgw.Member
	err = json.NewDecoder(resp.Body).Decode(&members)
	_ = resp.Body.Close()
	if err != nil || len(members) != 1 || members[0].Transport != "qemu" {
		t.Fatalf("members = %+v, %v; want one qemu member", members, err)
	}

	resp, err = client.Post("http://gateway/forwards", "application/json",
		strings.NewReader(`{"protocol":"tcp","local":"127.0.0.1:18080","remote":"10.87.0.10:80"}`))
	if err != nil {
		t.Fatalf("POST /forwards: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /forwards: status %d, body %s", resp.StatusCode, body)
	}
	resp, err = client.Get("http://gateway/forwards")
	if err != nil {
		t.Fatalf("GET /forwards: %v", err)
	}
	var fwds []netgw.Forward
	err = json.NewDecoder(resp.Body).Decode(&fwds)
	_ = resp.Body.Close()
	if err != nil || len(fwds) != 1 || fwds[0].Remote != "10.87.0.10:80" {
		t.Fatalf("forwards = %+v, %v", fwds, err)
	}
}

// A connection to the control socket is closed, and the log says why.
func TestWindowsControlSocketClosesAConnectionWithAReason(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	l, err := claimUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	got := captureWarnings(t, func() {
		go func() {
			c, err := l.Accept()
			if err == nil {
				handleGatewayMember(context.Background(), nil, c.(*net.UnixConn))
			}
		}()
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Error("the control connection stayed open")
		}
		time.Sleep(100 * time.Millisecond)
	})
	if !strings.Contains(got, "descriptor passing") || !strings.Contains(got, ".qemu") {
		t.Fatalf("log %q does not say that the join needs descriptor passing and where members join", got)
	}
}

var procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// restrictedImpersonationToken makes a token for the current user with every
// privilege dropped and BUILTIN\Users as its only restricting SID. Access
// checks on it pass only where the list admits both the user's SIDs and
// BUILTIN\Users.
func restrictedImpersonationToken(t *testing.T) windows.Token {
	t.Helper()
	users, err := windows.StringToSid("S-1-5-32-545")
	if err != nil {
		t.Fatal(err)
	}
	restrict := windows.SIDAndAttributes{Sid: users}
	const disableMaxPrivilege = 0x1
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer func() { _ = self.Close() }()
	var restricted windows.Token
	r, _, callErr := procCreateRestrictedToken.Call(
		uintptr(self), disableMaxPrivilege,
		0, 0, 0, 0,
		1, uintptr(unsafe.Pointer(&restrict)),
		uintptr(unsafe.Pointer(&restricted)))
	if r == 0 {
		t.Fatalf("CreateRestrictedToken: %v", callErr)
	}
	defer func() { _ = restricted.Close() }()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE,
		nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		t.Fatalf("DuplicateTokenEx: %v", err)
	}
	return imp
}

// asRestricted runs f on a locked OS thread that impersonates tok, so a raw
// Winsock call inside f is made on that thread.
func asRestricted(t *testing.T, tok windows.Token, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := windows.SetThreadToken(nil, tok); err != nil {
			t.Errorf("SetThreadToken: %v", err)
			return
		}
		defer func() {
			if err := windows.RevertToSelf(); err != nil {
				t.Errorf("RevertToSelf: %v", err)
			}
		}()
		f()
	}()
	<-done
}

// rawConnect connects an AF_UNIX stream socket to path with Winsock, on the
// calling thread.
func rawConnect(path string) error {
	fd, err := windows.Socket(windows.AF_UNIX, windows.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.Closesocket(fd) }()
	return windows.Connect(fd, &windows.SockaddrUnix{Name: path})
}

// The negative test for the API socket. The principal is the current user
// restricted to BUILTIN\Users, which the default list of an ordinary
// directory admits, so the same principal is checked against a control: it
// connects to a control socket in a directory with a list that admits it,
// is denied on the API socket, and the owner connects after RevertToSelf.
//
// Whether AF_UNIX connect honours the impersonating thread is not assumed.
// If the control connect fails as well, or the API connect succeeds while a
// file-level open of the socket path is denied, the test says so and relies
// on the access list read back and on that file-level denial alone.
func TestWindowsRestrictedPrincipalIsDeniedOnTheAPISocket(t *testing.T) {
	ctlDir, err := os.MkdirTemp("", "hull-gwc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ctlDir) })
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// The control directory admits Users as well as the owner, so the
	// restricted principal is one the list lets in.
	setDirDACL(t, ctlDir, "D:PAI(A;OICI;FA;;;BU)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	ctlPath := filepath.Join(ctlDir, "gw.sock")
	// Bound directly: claimUnixSocket refuses a directory that admits
	// Users, and this one is the control the API socket is compared with.
	ctl, err := net.Listen("unix", ctlPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctl.Close() }()
	serveAndClose(ctl)

	apiPath := filepath.Join(socketPath(t, shortSocketDir(t), "api"), "gw.api")
	api, err := claimOwnerOnlyUnixSocket(apiPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = api.Close() }()
	serveAndClose(api)

	tok := restrictedImpersonationToken(t)
	defer func() { _ = tok.Close() }()

	var ctlErr, apiErr, ctlStatErr, apiStatErr error
	asRestricted(t, tok, func() {
		ctlErr = rawConnect(ctlPath)
		apiErr = rawConnect(apiPath)
		// The file-level check of the same socket paths: Lstat opens the
		// reparse point itself, for attributes only.
		_, ctlStatErr = os.Lstat(ctlPath)
		_, apiStatErr = os.Lstat(apiPath)
	})
	t.Logf("restricted principal, control socket: connect error = %v; lstat error = %v", ctlErr, ctlStatErr)
	t.Logf("restricted principal, API socket: connect error = %v; lstat error = %v", apiErr, apiStatErr)

	denied := func(err error) bool {
		return errors.Is(err, windows.WSAEACCES) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	switch {
	case ctlErr == nil && denied(apiErr):
		t.Log("result: connect honours the impersonated token: allowed on the control socket, " +
			"access denied on the API socket")
	case ctlErr == nil && apiErr == nil && denied(apiStatErr) && ctlStatErr == nil:
		t.Log("result: AF_UNIX connect did NOT honour the impersonating thread (the API connect succeeded " +
			"although Lstat of the same path is denied); the proof is the access list read back and the " +
			"file-level denial only")
	case ctlErr != nil && denied(apiStatErr) && ctlStatErr == nil:
		t.Logf("result: the control connect failed as well (%v), so AF_UNIX connect here does not admit "+
			"the restricted principal even where the list does; the proof is the access list read back "+
			"and the file-level denial only", ctlErr)
	default:
		t.Fatalf("the restricted principal was not denied on the API socket and allowed on the control "+
			"socket: control connect %v, API connect %v, control lstat %v, API lstat %v",
			ctlErr, apiErr, ctlStatErr, apiStatErr)
	}

	// The owner connects, which shows the denial is the list and not a
	// socket nobody serves.
	c, err := net.Dial("unix", apiPath)
	if err != nil {
		t.Fatalf("the owner cannot connect to the API socket: %v", err)
	}
	_ = c.Close()
}

// A gateway whose API socket cannot be given an owner-only directory stops
// before it binds anything, so no control socket is left behind.
func TestWindowsGatewayRefusesAnAPIDirectoryOpenToUsersBeforeBinding(t *testing.T) {
	dir := shortSocketDir(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setDirDACL(t, dir, "D:PAI(A;OICI;FA;;;BU)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	sock := filepath.Join(dir, "gw.sock")
	root := &cli.Command{Name: "hull", Commands: []*cli.Command{networkGatewayCommand()}}
	err = root.Run(context.Background(), []string{"hull", "network-gateway",
		"--socket", sock, "--api", filepath.Join(dir, "gw.api")})
	if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "owner-only directory") {
		t.Fatalf("error %v, want one naming %s and an owner-only directory", err, dir)
	}
	for _, p := range []string{sock, sock + ".qemu", filepath.Join(dir, "gw.api")} {
		if _, serr := os.Lstat(p); !errors.Is(serr, os.ErrNotExist) {
			t.Errorf("%s exists after the refusal: %v", p, serr)
		}
	}
}

// The control socket and the stream socket hvi members join are claimed only
// in an owner-only directory, as the API socket is, and nothing is bound
// when the directory is open to Users or inherits its list.
func TestWindowsGatewaySocketsRefuseADirectoryOpenToOthers(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	open := shortSocketDir(t)
	setDirDACL(t, open, "D:PAI(A;OICI;FA;;;BU)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	inherits := socketPath(t, shortSocketDir(t), "inherits")
	if err := os.Mkdir(inherits, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{open, inherits} {
		for _, name := range []string{"gw.sock", "gw.sock.qemu"} {
			path := filepath.Join(dir, name)
			l, err := claimUnixSocket(path)
			if err == nil {
				_ = l.Close()
				t.Fatalf("%s was bound in %s", name, dir)
			}
			if !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "owner-only directory") {
				t.Errorf("error %q does not name %s and an owner-only directory", err, dir)
			}
			if _, serr := os.Lstat(path); !errors.Is(serr, os.ErrNotExist) {
				t.Errorf("a socket file exists after the refusal: %v", serr)
			}
		}
	}
}

// A missing directory is made owner-only, and the sockets bound in it can
// be reached by the owner.
func TestWindowsGatewaySocketsMakeAMissingDirectoryOwnerOnly(t *testing.T) {
	dir := socketPath(t, shortSocketDir(t), "gw")
	l, err := claimUnixSocket(filepath.Join(dir, "gw.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := store.VerifyOwnerOnly(dir); err != nil {
		t.Fatalf("the directory the claim made: %v", err)
	}
}

// The joining side refuses a socket in a directory that is not owner-only,
// and accepts one in a directory the gateway made.
func TestWindowsJoinRefusesAGatewaySocketInAnOpenDirectory(t *testing.T) {
	good := shortSocketDir(t)
	l, err := claimUnixSocket(filepath.Join(good, "gw.sock.qemu"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := verifyGatewaySocket(filepath.Join(good, "gw.sock.qemu")); err != nil {
		t.Fatalf("a socket the gateway made: %v", err)
	}

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	open := shortSocketDir(t)
	path := filepath.Join(open, "gw.sock.qemu")
	ol, err := claimUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ol.Close() }()
	setDirDACL(t, open, "D:PAI(A;OICI;FA;;;WD)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	err = verifyGatewaySocket(path)
	if err == nil || !strings.Contains(err.Error(), "not owner-only") {
		t.Fatalf("verifyGatewaySocket in a directory open to Everyone = %v, want a refusal", err)
	}
	t.Logf("refusal: %v", err)
}

// A gateway given a socket directory that is open to Users stops before it
// binds anything, with or without an API socket.
func TestWindowsGatewayRefusesAControlDirectoryOpenToUsersBeforeBinding(t *testing.T) {
	dir := shortSocketDir(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setDirDACL(t, dir, "D:PAI(A;OICI;FA;;;BU)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	sock := filepath.Join(dir, "gw.sock")
	root := &cli.Command{Name: "hull", Commands: []*cli.Command{networkGatewayCommand()}}
	err = root.Run(context.Background(), []string{"hull", "network-gateway", "--socket", sock})
	if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "owner-only directory") {
		t.Fatalf("error %v, want one naming %s and an owner-only directory", err, dir)
	}
	for _, p := range []string{sock, sock + ".qemu"} {
		if _, serr := os.Lstat(p); !errors.Is(serr, os.ErrNotExist) {
			t.Errorf("%s exists after the refusal: %v", p, serr)
		}
	}
}

// The claim is held for as long as the listener is open: a second claimant
// is refused by the lock alone, even when the socket file is gone, and the
// claim file stays for the next gateway when the first one closes.
func TestWindowsSocketClaimIsHeldUntilTheListenerCloses(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	l, err := claimUnixSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*claimedListener).SetUnlinkOnClose(false)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove the socket file under the held claim: %v", err)
	}
	if _, err := claimUnixSocket(path); err == nil || !strings.Contains(err.Error(), "in use by a running gateway") {
		t.Fatalf("claim of a path whose claim is held: %v, want one saying it is in use by a running gateway", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(path + socketClaimSuffix); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the claim file after the close: %v, %v; want a regular file left in place", fi, err)
	}
	again, err := claimUnixSocket(path)
	if err != nil {
		t.Fatalf("claim once the first listener closed: %v", err)
	}
	_ = again.Close()
}

// A claim file that is not a regular file is not locked, and nothing is
// bound.
func TestWindowsSocketClaimRefusesADirectory(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "gw.sock")
	if err := os.Mkdir(path+socketClaimSuffix, 0o700); err != nil {
		t.Fatal(err)
	}
	if l, err := claimUnixSocket(path); err == nil {
		_ = l.Close()
		t.Fatal("a claim through a directory at <socket>.claim succeeded")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a refused claim bound the socket: %v", err)
	}
}
