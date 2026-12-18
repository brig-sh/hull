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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The network flags follow the rules of the macOS build, and fail with its
// messages.
func TestRunNetworkFlagRules(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"run", "--gateway-sock", "x", "alpine"}, "--gateway-sock and --gateway-cidr must be used together"},
		{[]string{"run", "--gateway-cidr", "10.87.0.10/24", "alpine"}, "--gateway-sock and --gateway-cidr must be used together"},
		{[]string{"run", "--net", "none", "--gateway-sock", "x", "--gateway-cidr", "10.87.0.10/24", "alpine"},
			"--net none cannot be combined with --gateway-sock"},
		{[]string{"run", "--gateway-sock", "x", "--gateway-cidr", "10.87.0.10/24", "alpine"},
			"--net none cannot be combined with --gateway-sock"},
		{[]string{"run", "--net", "shared", "alpine"}, "--net shared cannot work on the hvi hypervisor without the network gateway"},
		{[]string{"run", "--net", "nat", "alpine"}, `invalid --net "nat"`},
		{[]string{"run", "--net", "shared", "--gateway-sock", "x", "--gateway-cidr", "nonsense", "alpine"}, "invalid gateway CIDR"},
	}
	for _, tc := range cases {
		err := runApp(t, tc.argv...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error %v, want one containing %q", tc.argv, err, tc.want)
		}
	}
}

// A gateway that is not running is reported by the socket hvi would dial,
// before an instance exists.
func TestRunReportsAGatewayThatIsNotUp(t *testing.T) {
	// Any existing file named hvi.exe passes for hvi: the probe fails before
	// it is run.
	fakeHvi := filepath.Join(t.TempDir(), vmmImageName)
	if err := os.WriteFile(fakeHvi, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hviEnv, fakeHvi)
	t.Setenv(tscKHzEnv, "1000000")
	sock := filepath.Join(shortSocketDir(t), "gw.sock")
	err := runApp(t, "run", "--net", "shared", "--gateway-sock", sock, "--gateway-cidr", "10.87.0.10/24", "alpine")
	if err == nil || !strings.Contains(err.Error(), "failed to reach network gateway at "+sock+".qemu") {
		t.Fatalf("error %v, want one naming %s.qemu", err, sock)
	}
}
