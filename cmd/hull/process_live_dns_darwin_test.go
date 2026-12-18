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
	"os/exec"
	"strings"
	"testing"
)

// A process instance on macOS resolves no name itself: the profile denies
// mDNSResponder, so an external name does not resolve inside, while the same
// request through the proxy, which the gateway resolves, goes through.
func TestLiveNoNameLookups(t *testing.T) {
	const name = "apple.com"
	out, err := exec.Command("/usr/bin/dscacheutil", "-q", "host", "-a", "name", name).Output()
	if err != nil || !strings.Contains(string(out), "ip_address") {
		t.Skipf("%s does not resolve on this host: %v %s", name, err, out)
	}
	storeDir := liveStore(t, false)
	sock := proxyTestControlSocket(t, liveProxyNetwork(t))
	port := liveProxyUpstream(t)
	_, _, log, status := liveScript(t, storeDir, "dns", []string{"--gateway-sock", sock},
		curlCode("lookup", `--noproxy '*' "http://$2/"`)+
			`ds=$(/usr/bin/dscacheutil -q host -a name "$2" 2>&1 | /usr/bin/grep -c ip_address); echo "ds=$ds"; `+
			`/usr/bin/nc -U /private/var/run/mDNSResponder </dev/null 2>&1; echo "nc_rc=$?"; `+
			curlCode("local", `--noproxy '*' "http://localhost:$1/"`)+
			curlCode("proxied", `"http://allowed.test:$1/"`),
		port, name)
	if status != 0 {
		t.Fatalf("exit %d:\n%s", status, log)
	}
	t.Logf("log:\n%s", log)
	got := logValues(log)
	// curl exits 6 when it cannot resolve the host.
	if got["lookup_rc"] != "6" {
		t.Errorf("a direct request to %s: curl rc %q, want 6 (no name resolution)", name, got["lookup_rc"])
	}
	if got["ds"] != "0" {
		t.Errorf("dscacheutil resolved %s inside the sandbox: %q addresses", name, got["ds"])
	}
	if got["nc_rc"] == "0" {
		t.Error("the sandbox connected to mDNSResponder's socket")
	}
	if got["proxied"] != "200" {
		t.Errorf("the request through the proxy: status %q, want 200", got["proxied"])
	}
	// localhost is not a port the run allows, so the request fails either
	// way; what matters is that it is not a resolution failure.
	t.Logf("localhost: rc %q", got["local_rc"])
}
