// Copyright 2026 The hull Authors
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

//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/netgw"
	"github.com/urfave/cli/v3"
)

// fakeForwards is a gateway's forwards without a gateway: the bookkeeping the
// endpoint drives, and none of the netstack underneath it.
//
// A real netgw.Network would start the DHCP and DNS servers and their
// goroutines, and those outlive the test that built them. Enough of them in
// this package perturbed the sampler test, which measures elapsed time. The
// netstack itself is covered where it belongs, in internal/netgw.
type fakeForwards struct {
	set []netgw.Forward
}

func (f *fakeForwards) Expose(fwd netgw.Forward) (netgw.Forward, error) {
	// Read through netgw rather than a second copy of the rule, and what it
	// returns is what gets stored. Storing the caller's forward instead let
	// this fake answer for a spelling netgw normalizes: `:8080` came back as
	// itself and a later `127.0.0.1:8080` read as a different address.
	//
	// Two calls because one will not do it. ParseTarget reads the protocol
	// and the local address, and ParseForward reads the remote -- but only
	// through a rendered spec, and Forward.String renders a protocol it does
	// not know as tcp, so an sctp forward would come back accepted.
	protocol, local, err := netgw.ParseTarget(fwd.Protocol, fwd.Local)
	if err != nil {
		return netgw.Forward{}, err
	}
	parsed, err := netgw.ParseForward(netgw.Forward{Protocol: protocol, Local: local, Remote: fwd.Remote}.String())
	if err != nil {
		return netgw.Forward{}, err
	}
	for _, have := range f.set {
		if have.Local == parsed.Local && have.Protocol == parsed.Protocol {
			return netgw.Forward{}, fmt.Errorf("%w: %s/%s carries %s", netgw.ErrForwardExists,
				have.Protocol, have.Local, have.Remote)
		}
	}
	f.set = append(f.set, parsed)
	return parsed, nil
}

func (f *fakeForwards) Unexpose(protocol, local string) (netgw.Forward, error) {
	// netgw's own grammar, so this fake tells an argument it cannot read
	// apart from a forward nothing holds, the way the gateway does.
	protocol, local, err := netgw.ParseTarget(protocol, local)
	if err != nil {
		return netgw.Forward{}, err
	}
	for i, have := range f.set {
		if have.Local == local && have.Protocol == protocol {
			f.set = append(f.set[:i], f.set[i+1:]...)
			return have, nil
		}
	}
	return netgw.Forward{}, fmt.Errorf("%w: %s/%s", netgw.ErrForwardNotFound, protocol, local)
}

func (f *fakeForwards) Forwards() []netgw.Forward {
	if f.set == nil {
		return []netgw.Forward{}
	}
	return f.set
}

func forwardAPI(t *testing.T) http.Handler {
	t.Helper()
	return forwardsHandler(&fakeForwards{})
}

// hostPort is a distinct local address per call. Nothing binds it: the fake
// records a forward rather than listening, so these never touch the host.
var portCounter = 20000

func hostPort(t *testing.T) string {
	t.Helper()
	portCounter++
	return "127.0.0.1:" + strconv.Itoa(portCounter)
}

func call(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestForwardsAPIPublishesListsAndWithdraws(t *testing.T) {
	h := forwardAPI(t)
	local := hostPort(t)

	if w := call(t, h, http.MethodGet, "/forwards", ""); w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body)
	} else if got := strings.TrimSpace(w.Body.String()); got != "[]" {
		t.Fatalf("a gateway with nothing published answers %q", got)
	}

	w := call(t, h, http.MethodPost, "/forwards",
		`{"protocol":"tcp","local":"`+local+`","remote":"10.87.0.2:3000"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}

	var have []netgw.Forward
	if err := json.NewDecoder(call(t, h, http.MethodGet, "/forwards", "").Body).Decode(&have); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(have) != 1 || have[0].Local != local || have[0].Remote != "10.87.0.2:3000" {
		t.Fatalf("GET after POST: %+v", have)
	}

	if w := call(t, h, http.MethodDelete, "/forwards?protocol=tcp&local="+local, ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if got := strings.TrimSpace(call(t, h, http.MethodGet, "/forwards", "").Body.String()); got != "[]" {
		t.Fatalf("after DELETE: %q", got)
	}
}

func TestForwardsAPITellsTheFailuresApart(t *testing.T) {
	h := forwardAPI(t)
	local := hostPort(t)
	if w := call(t, h, http.MethodPost, "/forwards",
		`{"local":"`+local+`","remote":"10.87.0.2:80"}`); w.Code != http.StatusCreated {
		t.Fatalf("first POST: %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct {
		what   string
		method string
		target string
		body   string
		want   int
	}{
		{"a local address already published", http.MethodPost, "/forwards",
			`{"local":"` + local + `","remote":"10.87.0.3:80"}`, http.StatusConflict},
		{"a port nothing published", http.MethodDelete, "/forwards?local=127.0.0.1:9", "", http.StatusNotFound},
		{"an address with no port", http.MethodPost, "/forwards",
			`{"local":"127.0.0.1","remote":"10.87.0.2:80"}`, http.StatusBadRequest},
		{"a guest named rather than addressed", http.MethodPost, "/forwards",
			`{"local":"127.0.0.1:1","remote":"web:80"}`, http.StatusBadRequest},
		{"a protocol this gateway does not forward", http.MethodPost, "/forwards",
			`{"protocol":"sctp","local":"127.0.0.1:1","remote":"10.87.0.2:80"}`, http.StatusBadRequest},
		{"a host named rather than addressed", http.MethodPost, "/forwards",
			`{"local":"localhost:1","remote":"10.87.0.2:80"}`, http.StatusBadRequest},
		{"a port outside the range a forward carries", http.MethodPost, "/forwards",
			`{"local":"127.0.0.1:0","remote":"10.87.0.2:80"}`, http.StatusBadRequest},
		{"a socket named by a relative path", http.MethodPost, "/forwards",
			`{"protocol":"unix","local":"db.sock","remote":"10.87.0.2:80"}`, http.StatusBadRequest},
		// A DELETE the gateway cannot read is the invalid it is on POST. As a
		// 404 it reads as "that forward is gone", and a caller retries a typo.
		{"a DELETE naming a protocol this gateway does not forward", http.MethodDelete,
			"/forwards?protocol=sctp&local=127.0.0.1:1", "", http.StatusBadRequest},
		{"a DELETE naming no local address", http.MethodDelete, "/forwards", "", http.StatusBadRequest},
		{"a DELETE naming an address with no port", http.MethodDelete,
			"/forwards?local=garbage", "", http.StatusBadRequest},
		{"a body that is not JSON", http.MethodPost, "/forwards", "{", http.StatusBadRequest},
		{"a verb the endpoint has no meaning for", http.MethodPut, "/forwards", "{}", http.StatusMethodNotAllowed},
	} {
		if w := call(t, h, tc.method, tc.target, tc.body); w.Code != tc.want {
			t.Fatalf("%s: got %d, want %d (%s)", tc.what, w.Code, tc.want, w.Body)
		}
	}
}

// A POST answers with the forward as installed, not as asked for. A request
// that omits the protocol is answered "tcp", which is what a later GET says
// about the same forward -- the two must not describe it differently.
func TestForwardsAPIAnswersWithWhatItInstalled(t *testing.T) {
	h := forwardAPI(t)
	local := hostPort(t)
	w := call(t, h, http.MethodPost, "/forwards",
		`{"local":"`+local+`","remote":"10.87.0.2:80"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	var posted netgw.Forward
	if err := json.NewDecoder(w.Body).Decode(&posted); err != nil {
		t.Fatalf("decode the POST response: %v", err)
	}
	if posted.Protocol != "tcp" {
		t.Fatalf("POST answered protocol %q, want the tcp it installed", posted.Protocol)
	}
	var listed []netgw.Forward
	if err := json.NewDecoder(call(t, h, http.MethodGet, "/forwards", "").Body).Decode(&listed); err != nil {
		t.Fatalf("decode the GET: %v", err)
	}
	if len(listed) != 1 || listed[0] != posted {
		t.Fatalf("GET says %+v, POST said %+v", listed, posted)
	}
}

// The protocol is optional everywhere, because tcp is what a published port
// almost always is.
func TestForwardsAPIDefaultsToTCP(t *testing.T) {
	h := forwardAPI(t)
	local := hostPort(t)
	if w := call(t, h, http.MethodPost, "/forwards",
		`{"local":"`+local+`","remote":"10.87.0.2:80"}`); w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	if w := call(t, h, http.MethodDelete, "/forwards?local="+local, ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
}

// fakeMembers is a gateway's members without a gateway, for the reason
// fakeForwards gives.
type fakeMembers []netgw.Member

func (f fakeMembers) Members() []netgw.Member { return f }

// GET /members answers the members as JSON, and other methods are refused,
// since the list is the gateway's to keep.
func TestMembersAPIListsTheGuests(t *testing.T) {
	joined := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	mux := http.NewServeMux()
	mux.Handle("GET /members", membersHandler(fakeMembers{{Transport: "qemu", JoinedAt: joined}}))

	w := call(t, mux, http.MethodGet, "/members", "")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET /members = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	want := `[{"transport":"qemu","joinedAt":"2026-11-16T12:00:00Z"}]`
	got := strings.TrimSpace(w.Body.String())
	if got != want {
		t.Errorf("GET /members = %s, want %s", got, want)
	}
	w = call(t, mux, http.MethodPost, "/members", "{}")
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /members = %d, want 405", w.Code)
	}
}

// unixPair is a connection to a Unix socket and the gateway's end of it, as
// the QEMU socket's listener accepts it. net.Pipe will not do: it refuses a
// read deadline once the other end has closed, where a socket does not.
func unixPair(t *testing.T) (client, gw net.Conn) {
	t.Helper()
	// A unix socket path is capped at 104 bytes on macOS, which t.TempDir's
	// test-named directories exceed.
	dir, err := os.MkdirTemp("/tmp", "hull-member-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	client, err = net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	gw, err = l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(); _ = gw.Close() })
	return client, gw
}

// A connection that closes before sending anything is a readiness probe and
// never reaches the switch. A member's first bytes reach the switch intact,
// and so does a member that stays silent past the window.
func TestMemberConnTellsAProbeFromAMember(t *testing.T) {
	probe, gw := unixPair(t)
	_ = probe.Close()
	_, ok := memberConn(gw, time.Second)
	if ok {
		t.Error("a connection closed before its first byte was taken for a member")
	}

	vmm, gw := unixPair(t)
	_, err := vmm.Write([]byte{0, 0, 0, 2, 'h', 'i'})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := memberConn(gw, time.Second)
	if !ok {
		t.Fatal("a connection that sent a frame was taken for a probe")
	}
	// A byte lost to the read-ahead would leave the read waiting for it.
	_ = m.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, 6)
	_, err = io.ReadFull(m, got)
	if err != nil || string(got) != "\x00\x00\x00\x02hi" {
		t.Errorf("the switch reads %q, %v; want the frame as sent", got, err)
	}

	silent, gw := unixPair(t)
	m, ok = memberConn(gw, 50*time.Millisecond)
	if !ok {
		t.Fatal("a connection that sent nothing within the window was taken for a probe")
	}
	_, err = silent.Write([]byte("late"))
	if err != nil {
		t.Fatal(err)
	}
	_ = m.SetReadDeadline(time.Now().Add(5 * time.Second))
	got = make([]byte, 4)
	_, err = io.ReadFull(m, got)
	if err != nil || string(got) != "late" {
		t.Errorf("after the window the switch reads %q, %v; want what the member sent", got, err)
	}
}

// A socket's file outlives the process, so a gateway that stops removes those
// of its forwards: the ones it started with and the ones asked for since. The
// command is run whole, because its flag parsing is what would cut the first
// path short at the comma.
func TestGatewayRemovesItsForwardSocketsWhenItStops(t *testing.T) {
	dir := shortSocketDir(t)
	api := socketPath(t, dir, "api")
	started := socketPath(t, dir, "a,b")
	asked := socketPath(t, dir, "asked")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		root := &cli.Command{Name: "hull", Commands: []*cli.Command{networkGatewayCommand()}}
		done <- root.Run(ctx, []string{"hull", "network-gateway", "--socket", socketPath(t, dir, "gw"),
			"--api", api, "--forward", "unix:" + started + "=10.87.0.2:80"})
	}()

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", api)
		},
	}}
	defer client.CloseIdleConnections()
	post := func(path string) (int, error) {
		resp, err := client.Post("http://gateway/forwards", "application/json",
			strings.NewReader(`{"protocol":"unix","local":"`+path+`","remote":"10.87.0.2:81"}`))
		if err != nil {
			return 0, err
		}
		return resp.StatusCode, resp.Body.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, err := post(asked)
		if err == nil && code == http.StatusCreated {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the gateway did not start: %v", err)
		default:
		}
		if err == nil || time.Now().After(deadline) {
			t.Fatalf("POST of a unix forward: %d, %v", code, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, err := post(socketPath(t, dir, "none/s")); err != nil || code != http.StatusBadRequest {
		t.Errorf("a socket in a missing directory: %d, %v, want 400", code, err)
	}
	for _, path := range []string{started, asked} {
		if fi, err := os.Lstat(path); err != nil || fi.Mode().Type() != os.ModeSocket {
			t.Fatalf("no socket at %s while the gateway runs: %v", path, err)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("the gateway: %v", err)
	}
	for _, path := range []string{started, asked} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
}
