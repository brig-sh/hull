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
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
	"github.com/urfave/cli/v3"
)

func TestIsolationFlagsParse(t *testing.T) {
	parse := func(args ...string) (iso, host string) {
		t.Helper()
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{isolationFlag(), execHostFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				iso, host = cmd.String("isolation"), cmd.String("exec-host")
				return nil
			},
		}
		if err := cmd.Run(context.Background(), append([]string{"run"}, args...)); err != nil {
			t.Fatal(err)
		}
		return iso, host
	}
	if iso, host := parse("--isolation", "process", "--exec-host", "/x"); iso != "process" || host != "/x" {
		t.Fatalf("parsed %q, %q", iso, host)
	}
	if iso, host := parse(); iso != isolation.MicroVM || host != "" {
		t.Fatalf("defaults %q, %q", iso, host)
	}
}

func TestRecordedIsolationWrapsUnknown(t *testing.T) {
	_, err := recordedIsolation(&store.InstanceState{ID: "web", Isolation: "appcontainer"})
	if !errors.Is(err, isolation.ErrUnknown) || !strings.HasPrefix(err.Error(), "instance web: ") {
		t.Fatalf("unknown isolation: %v", err)
	}
	for recorded, want := range map[string]string{"": "microvm", "microvm": "microvm", "process": "process"} {
		got, err := recordedIsolation(&store.InstanceState{ID: "web", Isolation: recorded})
		if err != nil || got != want {
			t.Errorf("recordedIsolation(%q) = %q, %v", recorded, got, err)
		}
	}
}

func TestInitFlag(t *testing.T) {
	parse := func(args ...string) string {
		t.Helper()
		var got string
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{initFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				got = cmd.String("init")
				return nil
			},
		}
		if err := cmd.Run(context.Background(), append([]string{"run"}, args...)); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := parse(); got != initAuto {
		t.Errorf("--init defaults to %q, want %q", got, initAuto)
	}
	if got := parse("--init", "none"); got != initNone {
		t.Errorf("--init none parsed as %q", got)
	}
}

func TestParseInitMode(t *testing.T) {
	for _, v := range []string{initAuto, initURunit, initHull, initNone} {
		if got, err := parseInitMode(v); err != nil || got != v {
			t.Errorf("parseInitMode(%q) = %q, %v", v, got, err)
		}
	}
	for _, v := range []string{"", "tini", "Hull", "auto "} {
		_, err := parseInitMode(v)
		want := `invalid --init "` + v + `", expected auto, urunit, hull or none`
		if err == nil || err.Error() != want {
			t.Errorf("parseInitMode(%q) = %v, want %q", v, err, want)
		}
	}
}

// --idle is refused with a command after the image, with arguments for an
// --exec-host binary, and with an --init that does not run hull's init. An
// --exec-host binary is taken: on Linux with the image after it, on macOS
// and Windows with nothing after it. Without --idle nothing is checked.
func TestCheckIdle(t *testing.T) {
	idleExecHost := []string{"--idle", "--exec-host", "/bin/true"}
	execHostArgs := "--idle runs no command, and the run gives the --exec-host binary arguments: "
	if execHostInImage {
		idleExecHost = append(idleExecHost, "img")
		execHostArgs = "--idle runs no command, and the run gives one after the image: "
	}
	check := func(args ...string) error {
		t.Helper()
		var err error
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{idleFlag(), initFlag(), execHostFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				err = checkIdle(cmd)
				return nil
			},
		}
		if runErr := cmd.Run(context.Background(), append([]string{"run"}, args...)); runErr != nil {
			t.Fatal(runErr)
		}
		return err
	}
	for _, args := range [][]string{
		{"img"},
		{"img", "echo", "ran"},
		{"--init", "none", "img", "true"},
		{"--idle", "img"},
		{"--idle", "--init", "auto", "img"},
		{"--idle", "--init", "hull", "img"},
		idleExecHost,
	} {
		if err := check(args...); err != nil {
			t.Errorf("run %q: %v, want it allowed", args, err)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--idle", "img", "echo", "ran"},
			"--idle runs no command, and the run gives one after the image: echo ran"},
		{append(slices.Clone(idleExecHost), "extra"), execHostArgs + "extra"},
		{[]string{"--idle", "--init", "none", "img"}, "--idle needs hull's init"},
		{[]string{"--idle", "--init", "urunit", "img"}, "--init urunit does not run it"},
	} {
		if err := check(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run %q: %v, want an error holding %q", tc.args, err, tc.want)
		}
	}
}
