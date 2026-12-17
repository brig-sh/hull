// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/hypervisors"
)

func TestContainerBootResolver(t *testing.T) {
	tests := []struct {
		name        string
		gatewayCIDR string
		want        string
		wantErr     bool
	}{
		{name: "gateway", gatewayCIDR: "10.87.0.9/24", want: "10.87.0.1"},
		{name: "no gateway", gatewayCIDR: ""},
		{name: "invalid gateway", gatewayCIDR: "bad", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := containerBootResolver(tt.gatewayCIDR)
			if (err != nil) != tt.wantErr {
				t.Fatalf("containerBootResolver error = %v, wantErr %t", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("containerBootResolver = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestVzNetArgsCarriesNetNoneToTheRunner is defect 5 on the Go side.
//
// The other backends take "no network" by omission -- no netdev, no interface.
// vz-runner cannot: its default when no --net-fd is given is Apple's NAT, so
// leaving netParams.TapDev empty told it nothing and `hull run --net none`
// produced a guest with a working route to the internet. An agent sandbox that
// is not offline when it was asked to be offline is the failure worth naming.
func TestVzNetArgsCarriesNetNoneToTheRunner(t *testing.T) {
	got := vzNetArgs("none")
	if !slices.Contains(got, "--no-net") {
		t.Fatalf("vzNetArgs(\"none\") = %v, want it to suppress the NIC", got)
	}
	for _, mode := range []string{"shared", ""} {
		if len(vzNetArgs(mode)) != 0 {
			t.Errorf("vzNetArgs(%q) = %v, want nothing: only --net none suppresses the NIC",
				mode, vzNetArgs(mode))
		}
	}
}

// TestVzRunnerHonoursNoNet reads the runner's source, which is unusual and
// deliberate.
//
// The two halves of this fix live in different languages and are built
// separately, so the Go side can keep passing a flag the Swift side quietly
// ignores -- which is precisely the shape of the bug: hull accepted --net none,
// dropped it before the runner, and nothing failed. Nothing else in the Go
// suite can see the runner at all, and the alternative is booting a VM in a
// unit test.
func TestVzRunnerHonoursNoNet(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "vz-runner", "Sources", "main.swift"))
	if err != nil {
		t.Skipf("vz-runner source not available: %v", err)
	}
	text := string(source)
	if !strings.Contains(text, `case "--no-net":`) {
		t.Error("vz-runner does not parse --no-net, so hull is passing a flag it ignores")
	}
	if !strings.Contains(text, "if config.noNet {") || !strings.Contains(text, "vmConfig.networkDevices = []") {
		t.Error("vz-runner does not act on --no-net by leaving the network devices empty")
	}
}

// hvi and vz take no net mode other than none without the gateway; see
// checkGatewayNetworking. The gateway case must keep working, because `hull
// compose` drives it.
func TestCheckGatewayNetworking(t *testing.T) {
	const sock = "/tmp/gw.sock"
	tests := []struct {
		name        string
		vmm         hypervisors.VmmType
		netMode     string
		gatewaySock string
		wantErr     bool
	}{
		{name: "hvi shared without a gateway is refused", vmm: hypervisors.HviVmm, netMode: "shared", wantErr: true},
		{name: "hvi shared with a gateway is allowed", vmm: hypervisors.HviVmm, netMode: "shared", gatewaySock: sock},
		{name: "hvi none needs no gateway", vmm: hypervisors.HviVmm, netMode: "none"},
		{name: "hvi none with a gateway", vmm: hypervisors.HviVmm, netMode: "none", gatewaySock: sock},
		// --net is not validated against a set, so an unrecognised value is
		// treated as "networking on" everywhere else in the run path. It has
		// to be refused here too, or the check is bypassed by a typo.
		{name: "hvi unrecognised net mode is refused", vmm: hypervisors.HviVmm, netMode: "shred", wantErr: true},
		{name: "vz shared without a gateway is refused", vmm: hypervisors.VzVmm, netMode: "shared", wantErr: true},
		{name: "vz shared with a gateway is allowed", vmm: hypervisors.VzVmm, netMode: "shared", gatewaySock: sock},
		{name: "vz none needs no gateway", vmm: hypervisors.VzVmm, netMode: "none"},
		{name: "vz unrecognised net mode is refused", vmm: hypervisors.VzVmm, netMode: "shred", wantErr: true},
		{name: "qemu shared is untouched", vmm: hypervisors.QemuVmm, netMode: "shared"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkGatewayNetworking(tc.vmm, tc.netMode, tc.gatewaySock)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a refusal, got nil")
				}
				// The message has to name the way out, or it just blocks.
				for _, want := range []string{"--gateway-sock", "network-gateway", "--net none"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("refusal does not mention %q: %v", want, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
		})
	}
}

// A checkpoint from the Apple NAT days names no network on the runner's
// command line, and restoring it is refused with a reason; the gateway and
// no-network forms restore as before.
func TestRequireNamedNetwork(t *testing.T) {
	base := []string{"/opt/hull/vz-runner", "--kernel", "/k", "--state-dir", "/s"}
	if err := requireNamedNetwork("i", append(slices.Clone(base), "--net-fd", "3")); err != nil {
		t.Errorf("gateway checkpoint refused: %v", err)
	}
	if err := requireNamedNetwork("i", append(slices.Clone(base), "--no-net")); err != nil {
		t.Errorf("no-network checkpoint refused: %v", err)
	}
	err := requireNamedNetwork("i", base)
	if err == nil {
		t.Fatal("Apple NAT checkpoint restored without a word")
	}
	for _, want := range []string{"Apple NAT", "--gateway-sock", "--net none"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not mention %q: %v", want, err)
		}
	}
}

// --nested-virt and HULL_NESTED_VIRT=1 ask for EL2 on vz and hvi, and only
// there; anything else in the variable is refused rather than read as off.
func TestWantNestedVirt(t *testing.T) {
	tests := []struct {
		name    string
		flag    bool
		env     string
		vmm     hypervisors.VmmType
		want    bool
		wantErr bool
	}{
		{name: "off", vmm: hypervisors.VzVmm},
		{name: "flag on vz", flag: true, vmm: hypervisors.VzVmm, want: true},
		{name: "env on vz", env: "1", vmm: hypervisors.VzVmm, want: true},
		{name: "env 0 is off", env: "0", vmm: hypervisors.VzVmm},
		{name: "flag on hvi", flag: true, vmm: hypervisors.HviVmm, want: true},
		{name: "env on hvi", env: "1", vmm: hypervisors.HviVmm, want: true},
		{name: "env on qemu", env: "1", vmm: hypervisors.QemuVmm, wantErr: true},
		{name: "flag on qemu", flag: true, vmm: hypervisors.QemuVmm, wantErr: true},
		{name: "env garbage", env: "yes", vmm: hypervisors.VzVmm, wantErr: true},
		{name: "env unset on hvi", vmm: hypervisors.HviVmm},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := wantNestedVirt(tc.flag, tc.env, tc.vmm)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// An hvi that cannot give the guest EL2 is refused before the boot, with
// its reason and both ways past it; one that can passes.
func TestCheckHviNestedVirt(t *testing.T) {
	yes := func(string) (bool, string) { return true, "Hypervisor.framework reports EL2" }
	if err := checkHviNestedVirt("/opt/hvi", yes); err != nil {
		t.Errorf("an hvi that nests was refused: %v", err)
	}
	no := func(string) (bool, string) { return false, "hvi caps --json says nothing of nested virtualization" }
	err := checkHviNestedVirt("/opt/hvi", no)
	for _, want := range []string{"/opt/hvi cannot", "says nothing of nested", "an hvi with nested virtualization", "--hypervisor vz"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %v does not say %q", err, want)
		}
	}
}
