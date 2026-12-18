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

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/brig-sh/hull/internal/buildinfo"
	"github.com/urfave/cli/v3"
)

// The version flag answers with printVersion rather than urfave's own, which
// would write "hull version <v>" and read oddly once the version carries a
// parenthesised build. Installed here rather than in main so the two
// spellings cannot come apart by one of them being forgotten.
func init() { cli.VersionPrinter = printVersion }

// printVersion writes the one line both spellings answer with.
func printVersion(*cli.Command) { fmt.Printf("hull %s\n", build) }

// versionCommand is `hull version`: one line naming the build, or the same
// build as JSON with what it can do.
//
// `hull --version` prints the same line. The subcommand exists because it
// can take --json; a global flag cannot.
func versionCommand() *cli.Command {
	return &cli.Command{
		Name:  "version",
		Usage: "print the version and the build behind this binary",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json", Usage: "machine-readable output"},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.Bool("json") {
				p := versionData(build)
				p.Capabilities = capabilitiesOf(cmd.Root())
				return printJSON(os.Stdout, p)
			}
			printVersion(nil)
			return nil
		},
	}
}

// versionPayload is the JSON form: the same fields the line prints, with the
// commit in full. commit and commitTime are absent, not empty, when the build
// carried no VCS data, so a consumer tests for the key rather than
// recognising a zero time.
type versionPayload struct {
	Version    string `json:"version"`
	Commit     string `json:"commit,omitempty"`
	CommitTime string `json:"commitTime,omitempty"`
	Modified   bool   `json:"modified"`
	GoVersion  string `json:"goVersion"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`

	Capabilities capabilities `json:"capabilities"`
}

// capabilities is what this binary can do on this platform: the code paths
// compiled in, not what the host allows at the moment. Reading it starts
// nothing, opens no socket and needs no store or instance. The one key read
// from the host is run.processUserns; see runCapabilities.
//
// Keys are only ever added, never renamed or removed. A caller reads a
// missing key as "not supported" and ignores keys it does not know, so an
// older hull and a newer caller still agree.
type capabilities struct {
	// Gateway is absent when this binary has no network-gateway command.
	Gateway *gatewayCapabilities `json:"gateway,omitempty"`
	// Run is absent when this binary has no run command.
	Run *runCapabilities `json:"run,omitempty"`
}

// runCapabilities is what this build's run takes, read from the flags the run
// command registers. Keys are only ever added. A caller reads a missing key
// as false.
type runCapabilities struct {
	// Hostname is --hostname, the guest's host name.
	Hostname bool `json:"hostname"`
	// Isolation is --isolation: run can start a process instance as well
	// as a microVM.
	Isolation bool `json:"isolation"`
	// ProcessShares is a process instance that takes a host directory:
	// --shared-dir on Linux, as a user other than root, and -v on macOS.
	// A hull without the key refuses --shared-dir for a process instance
	// on Linux.
	ProcessShares bool `json:"processShares"`
	// ProcessInit is --init: a process instance runs under hull's init,
	// and a run with no command stays up.
	ProcessInit bool `json:"processInit"`
	// ProcessIdle is --idle: a process instance runs hull's init with no
	// command, whatever the image names. It is true exactly when
	// ProcessInit is, since only hull's init idles.
	ProcessIdle bool `json:"processIdle"`
	// ProcessIdleExecHost is --idle with --exec-host: the binary is bound
	// and pinned as for a run, hull's init idles, and hull exec runs the
	// binary after checking its pin. It is true exactly when ProcessIdle
	// is, on a hull whose run takes --exec-host.
	ProcessIdleExecHost bool `json:"processIdleExecHost"`
	// ProcessUserns is --userns with a host that can map a process
	// instance's ids into a user namespace. It is the one key read from
	// the host, and only the host's side: the daemon is not asked, and
	// hull inspect says what each run got.
	ProcessUserns bool `json:"processUserns"`
	// ProcessProxy is a process instance that joins a gateway as a proxy
	// member, on macOS and Windows.
	ProcessProxy bool `json:"processProxy"`
}

// hasFlag reports whether cmd registers a flag of this name.
func hasFlag(cmd *cli.Command, name string) bool {
	for _, f := range cmd.Flags {
		if slices.Contains(f.Names(), name) {
			return true
		}
	}
	return false
}

// capabilitiesOf reads the capabilities of the command tree under root.
// The gateway's come from the network-gateway command root registers, so a
// command that is built but not reachable is not reported.
func capabilitiesOf(root *cli.Command) capabilities {
	var c capabilities
	if gw := root.Command("network-gateway"); gw != nil {
		g := gatewayCapabilitiesOf(gw)
		c.Gateway = &g
	}
	if run := root.Command("run"); run != nil {
		initOK := hasFlag(run, "init") && processInitCapability(root)
		c.Run = &runCapabilities{
			Hostname:  hasFlag(run, "hostname"),
			Isolation: hasFlag(run, "isolation"),
			// Every build with process instances shares a directory with
			// them.
			ProcessShares:       hasFlag(run, "isolation"),
			ProcessInit:         initOK,
			ProcessIdle:         initOK && hasFlag(run, "idle"),
			ProcessIdleExecHost: initOK && hasFlag(run, "idle") && hasFlag(run, "exec-host"),
			ProcessUserns:       hasFlag(run, "userns") && processUsernsCapability(),
			ProcessProxy:        processProxyCapability(run, initOK),
		}
	}
	return c
}

func versionData(info buildinfo.Info) versionPayload {
	p := versionPayload{
		Version:   info.Version,
		Commit:    info.Commit,
		Modified:  info.Modified,
		GoVersion: info.GoVersion,
		OS:        info.OS,
		Arch:      info.Arch,
	}
	if !info.CommitTime.IsZero() {
		p.CommitTime = info.CommitTime.UTC().Format(time.RFC3339)
	}
	return p
}
