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

// The tests here join a real process instance to an in-process gateway as a
// proxy member and reach an upstream on the host's loopback through it with
// curl, from inside the real sandbox.

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/netgw"
	gvntypes "github.com/containers/gvisor-tap-vsock/pkg/types"
)

// liveUpstreamBody is what the upstream answers every request with.
const liveUpstreamBody = "upstream-ok"

var (
	liveProxyNetOnce sync.Once
	liveProxyNet     *netgw.Network
	liveProxyNetErr  error
)

// liveProxyNetwork returns a gateway network whose egress denies by default
// and allows host=allowed.test, with --host zones allowed.test=127.0.0.1 and
// denied.test=127.0.0.1. The tests share one, as proxyTestNetwork's do.
//
// Both names are loopback addresses, which a proxy member refuses unless they
// came from the zones for a name an allow rule matches. allowed.test does and
// denied.test does not.
func liveProxyNetwork(t *testing.T) *netgw.Network {
	t.Helper()
	liveProxyNetOnce.Do(func() {
		var policy *netgw.Policy
		policy, liveProxyNetErr = netgw.ParseEgressPolicy("deny", []string{"host=allowed.test"}, nil)
		if liveProxyNetErr != nil {
			return
		}
		lo := net.ParseIP("127.0.0.1")
		liveProxyNet, liveProxyNetErr = netgw.New(netgw.Config{
			MTU:               1500,
			Subnet:            "10.88.0.0/24",
			GatewayIP:         "10.88.0.1",
			GatewayMacAddress: "5a:94:ef:e4:0c:de",
			DNSZones: []gvntypes.Zone{{Name: ".", Records: []gvntypes.Record{
				{Name: "allowed.test", IP: lo},
				{Name: "denied.test", IP: lo},
			}}},
			Egress: policy,
		})
	})
	if liveProxyNetErr != nil {
		t.Fatalf("netgw.New: %v", liveProxyNetErr)
	}
	return liveProxyNet
}

// liveProxyUpstream serves liveUpstreamBody over HTTP on 127.0.0.1 until the
// test ends and returns its port.
func liveProxyUpstream(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, liveUpstreamBody)
	}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// liveProxyScript runs script in a detached instance on the gateway at sock
// with the upstream's port as $1, and returns its log's key=value lines. It
// skips without curl.
func liveProxyScript(t *testing.T, id, script string) map[string]string {
	t.Helper()
	if _, err := os.Stat("/usr/bin/curl"); err != nil {
		t.Skipf("no curl: %v", err)
	}
	storeDir := liveStore(t, false)
	sock := proxyTestControlSocket(t, liveProxyNetwork(t))
	port := liveProxyUpstream(t)
	_, state, log, status := liveScript(t, storeDir, id, []string{"--gateway-sock", sock}, script, port)
	if status != 0 {
		t.Fatalf("exit %d:\n%s", status, log)
	}
	if state.Init != initHull || state.ProxyAddr == "" {
		t.Fatalf("record init %q proxyAddr %q; want hull's init and a proxy member", state.Init, state.ProxyAddr)
	}
	t.Logf("log:\n%s", log)
	return logValues(log)
}

// curlCode is a shell fragment that prints KEY=<HTTP status> and KEY_rc=<curl
// exit code> for curl run with the given arguments.
func curlCode(key, args string) string {
	return `code=$(/usr/bin/curl -s -o /dev/null --max-time 5 -w '%{http_code}' ` + args + `); ` +
		`echo "` + key + `_rc=$?"; echo "` + key + `=$code"; `
}

func TestLiveProxyAllowedDenied(t *testing.T) {
	got := liveProxyScript(t, "proxied",
		`echo "proxy=$HTTP_PROXY"; `+
			curlCode("allowed", `"http://allowed.test:$1/"`)+
			curlCode("denied", `"http://denied.test:$1/"`)+
			`body=$(/usr/bin/curl -s --max-time 5 "http://allowed.test:$1/"); echo "body=$body"`)
	if !strings.HasPrefix(got["proxy"], "http://127.0.0.1:") {
		t.Errorf("HTTP_PROXY = %q, want the member on 127.0.0.1", got["proxy"])
	}
	if got["allowed"] != "200" || got["body"] != liveUpstreamBody {
		t.Errorf("allowed.test through the proxy: status %q body %q; want 200 %q", got["allowed"], got["body"],
			liveUpstreamBody)
	}
	if got["denied"] != "403" {
		t.Errorf("denied.test through the proxy: status %q, want 403", got["denied"])
	}
}

func TestLiveProxyConnect(t *testing.T) {
	// -p tunnels the request through a CONNECT, and %{http_connect} is the
	// proxy's answer to it.
	connect := func(key, host string) string {
		return `c=$(/usr/bin/curl -s -p -o /dev/null --max-time 5 -w '%{http_connect}' "http://` + host + `:$1/"); ` +
			`echo "` + key + `=$c"; `
	}
	got := liveProxyScript(t, "tunnel",
		`body=$(/usr/bin/curl -s -p --max-time 5 "http://allowed.test:$1/"); echo "body=$body"; `+
			connect("connect_allowed", "allowed.test")+connect("connect_denied", "denied.test"))
	if got["body"] != liveUpstreamBody || got["connect_allowed"] != "200" {
		t.Errorf("CONNECT to allowed.test: status %q, read %q; want 200 and %q", got["connect_allowed"],
			got["body"], liveUpstreamBody)
	}
	if got["connect_denied"] != "403" {
		t.Errorf("CONNECT to denied.test: status %q, want 403", got["connect_denied"])
	}
}

func TestLiveProxyDirectDenied(t *testing.T) {
	got := liveProxyScript(t, "direct",
		curlCode("direct", `--noproxy '*' "http://127.0.0.1:$1/"`)+
			curlCode("proxied", `"http://allowed.test:$1/"`))
	if got["direct_rc"] == "0" || got["direct"] == "200" {
		t.Errorf("a direct connection to the upstream: rc %q status %q; want it refused by the sandbox",
			got["direct_rc"], got["direct"])
	}
	if got["proxied"] != "200" {
		t.Errorf("the same upstream through the proxy: status %q, want 200", got["proxied"])
	}
}

func TestLiveProxyMemberGoneAfterStop(t *testing.T) {
	storeDir := liveStore(t, false)
	vn := liveProxyNetwork(t)
	sock := proxyTestControlSocket(t, vn)

	// One instance is stopped, then removed.
	_, state := liveRun(t, storeDir, "member", "--gateway-sock", sock, "--exec-host", "/bin/sleep", "--", "300")
	members := awaitProxyMembers(t, vn, state.ID, 1, liveWait)
	if members[0].Addr != state.ProxyAddr {
		t.Errorf("the gateway lists the member on %s, the record says %s", members[0].Addr, state.ProxyAddr)
	}
	if out, err := liveHull(storeDir, "stop", state.ID); err != nil {
		t.Fatalf("hull stop: %v\n%s", err, out)
	}
	reap(state.PID, liveWait)
	awaitProxyMembers(t, vn, state.ID, 0, liveWait)
	if out, err := liveHull(storeDir, "rm", state.ID); err != nil {
		t.Fatalf("hull rm: %v\n%s", err, out)
	}
	awaitProxyMembers(t, vn, state.ID, 0, time.Second)

	// The other is removed while it runs.
	_, state = liveRun(t, storeDir, "member2", "--gateway-sock", sock, "--exec-host", "/bin/sleep", "--", "300")
	awaitProxyMembers(t, vn, state.ID, 1, liveWait)
	if out, err := liveHull(storeDir, "rm", "--force", state.ID); err != nil {
		t.Fatalf("hull rm --force: %v\n%s", err, out)
	}
	reap(state.PID, liveWait)
	awaitProxyMembers(t, vn, state.ID, 0, liveWait)
}
