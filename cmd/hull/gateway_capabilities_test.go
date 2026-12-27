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

//go:build darwin || linux

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/netgw"
)

// gatewayFlagKeys pairs each gateway flag a caller asks about with the key
// `hull version --json` answers under capabilities.gateway. The keys are a
// contract with callers, so they are spelled out here rather than read back
// from the struct tags.
var gatewayFlagKeys = []struct{ flag, key string }{
	{"api", "api"},
	{"egress-default", "egressDefault"},
	{"divert", "divert"},
	{"cut", "cut"},
}

// reportedGateway is capabilities.gateway as a caller decodes it from the
// command tree under root.
func reportedGateway(t *testing.T, root *cli.Command) map[string]bool {
	t.Helper()
	blob, err := json.Marshal(capabilitiesOf(root))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Gateway map[string]bool `json:"gateway"`
	}
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", blob, err)
	}
	return got.Gateway
}

func gatewayHasFlag(gw *cli.Command, name string) bool {
	for _, f := range gw.Flags {
		if slices.Contains(f.Names(), name) {
			return true
		}
	}
	return false
}

// The report must not say a build has a gateway flag it lacks, or leave out
// one it has. It is checked against the network-gateway command this
// platform's hull registers, so a flag added, removed or renamed there moves
// the report with it or fails here.
func TestCapabilitiesFollowTheGatewayFlags(t *testing.T) {
	root := newApp()
	gw := root.Command("network-gateway")
	if gw == nil {
		t.Fatal("this platform's hull registers no network-gateway; the report would say nothing about one")
	}
	got := reportedGateway(t, root)
	for _, fk := range gatewayFlagKeys {
		reported, present := got[fk.key]
		if gatewayHasFlag(gw, fk.flag) {
			if !present || !reported {
				t.Errorf("the gateway has --%s, but capabilities.gateway.%s is %v (present: %v)", fk.flag, fk.key, reported, present)
			}
		} else if reported {
			t.Errorf("the gateway has no --%s, but capabilities.gateway.%s is true", fk.flag, fk.key)
		}
	}
}

// A capability is read from the flag, not written down beside it. A gateway
// command without the flag has to report false, or the check above would pass
// for a report that says true whatever the gateway does.
func TestCapabilitiesDropWithTheFlag(t *testing.T) {
	for _, fk := range gatewayFlagKeys {
		t.Run(fk.flag, func(t *testing.T) {
			gw := networkGatewayCommand()
			gw.Flags = slices.DeleteFunc(gw.Flags, func(f cli.Flag) bool {
				return slices.Contains(f.Names(), fk.flag)
			})
			root := &cli.Command{Name: "hull", Commands: []*cli.Command{gw}}
			got := reportedGateway(t, root)
			if got[fk.key] {
				t.Errorf("a gateway without --%s still reports capabilities.gateway.%s", fk.flag, fk.key)
			}
			if fk.flag == "divert" && got["divertLinkLocal"] {
				t.Error("a gateway without --divert still reports divertLinkLocal")
			}
		})
	}
}

// divertLinkLocal has to agree with what the gateway does when it is given a
// link-local divert. This asks the way a caller without the report does: the
// same link-local divert twice. A gateway that takes link-local refuses the
// second as diverted twice; one that does not refuses the first as
// link-local. Either way it stops before it starts anything.
func TestDivertLinkLocalAgreesWithTheGateway(t *testing.T) {
	divert := "169.254.170.2:80=/tmp/hull-capability-probe.sock"
	err := runGatewayCommand(t, "--divert", divert, "--divert", divert)
	if err == nil {
		t.Fatal("the gateway started with the same divert given twice")
	}
	accepts := strings.Contains(err.Error(), "diverted twice")
	if !accepts && !strings.Contains(err.Error(), "link-local") {
		t.Fatalf("the gateway refused a link-local divert with %q, which names neither the duplicate nor link-local", err)
	}
	got := reportedGateway(t, newApp())
	if got["divertLinkLocal"] != accepts {
		t.Fatalf("capabilities.gateway.divertLinkLocal = %v, but the gateway answered a link-local divert with %q", got["divertLinkLocal"], err)
	}
}

// A tree with no network-gateway reports no gateway at all, rather than a
// gateway that can do nothing. A caller reads the missing key as false.
func TestCapabilitiesLeaveOutAMissingGateway(t *testing.T) {
	blob, err := json.Marshal(capabilitiesOf(&cli.Command{Name: "hull"}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(blob) != "{}" {
		t.Fatalf("capabilities of a tree with no gateway = %s, want {}", blob)
	}
}

// capabilities.run.hostname is read from the run command this build
// registers, so a caller can tell a hull that takes --hostname without
// starting a run.
func TestCapabilitiesReportRunHostname(t *testing.T) {
	report := func(run *cli.Command) map[string]bool {
		t.Helper()
		blob, err := json.Marshal(capabilitiesOf(&cli.Command{Name: "hull", Commands: []*cli.Command{run}}))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got struct {
			Run map[string]bool `json:"run"`
		}
		if err := json.Unmarshal(blob, &got); err != nil {
			t.Fatalf("unmarshal %s: %v", blob, err)
		}
		return got.Run
	}
	if got := report(runCommand()); !got["hostname"] {
		t.Errorf("capabilities.run = %v, want hostname true for this build's run", got)
	}
	old := &cli.Command{Name: "run", Flags: []cli.Flag{nameFlag()}}
	if got := report(old); got == nil || got["hostname"] {
		t.Errorf("capabilities.run of a run without --hostname = %v, want hostname false", got)
	}
}

// capabilities.exec.ttySignals tells a caller that signalling hull exec -t
// ends the command rather than hull. A tree with no exec leaves it out.
func TestCapabilitiesReportExecTTYSignals(t *testing.T) {
	blob, err := json.Marshal(capabilitiesOf(newApp()))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Exec map[string]bool `json:"exec"`
	}
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", blob, err)
	}
	if !got.Exec["ttySignals"] {
		t.Errorf("capabilities.exec = %v, want ttySignals true", got.Exec)
	}
	if capabilitiesOf(&cli.Command{Name: "hull"}).Exec != nil {
		t.Error("a tree with no exec reports an exec capability")
	}
}

// A gateway without --forward has no forward from a Unix socket either. The
// flag has no key of its own in the report, so gatewayFlagKeys does not cover
// it.
func TestForwardUnixDropsWithTheForwardFlag(t *testing.T) {
	gw := networkGatewayCommand()
	gw.Flags = slices.DeleteFunc(gw.Flags, func(f cli.Flag) bool {
		return slices.Contains(f.Names(), "forward")
	})
	if got := reportedGateway(t, &cli.Command{Name: "hull", Commands: []*cli.Command{gw}}); got["forwardUnix"] {
		t.Error("a gateway without --forward still reports forwardUnix")
	}
}

// forwardUnix has to agree with what the gateway does with one. The path holds
// a regular file, so a gateway that takes a unix forward gets as far as
// refusing the file, and one that does not refuses the spec. Either way it
// starts nothing, and the file is still there.
func TestForwardUnixAgreesWithTheGateway(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "db.sock")
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runGatewayCommand(t, "--forward", "unix:"+path+"=10.87.0.2:5432")
	if err == nil {
		t.Fatal("the gateway started with a forward on a path that holds a file")
	}
	accepts := errors.Is(err, netgw.ErrForwardExists)
	if !accepts && !errors.Is(err, netgw.ErrForwardInvalid) {
		t.Fatalf("the gateway refused with %q, which is neither the file nor the spec", err)
	}
	if got := reportedGateway(t, newApp()); !got["forwardUnix"] || got["forwardUnix"] != accepts {
		t.Fatalf("capabilities.gateway.forwardUnix = %v, but the gateway answered %q", got["forwardUnix"], err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "mine" {
		t.Fatalf("the file at the path is %q, %v", b, err)
	}
}
