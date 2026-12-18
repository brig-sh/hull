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
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// composeUpEgress runs `hull compose up args...` far enough to read the
// egress flags the project's gateway would be started with.
func composeUpEgress(t *testing.T, args ...string) ([]string, error) {
	t.Helper()
	compose := composeCommand()
	up := compose.Command("up")
	if up == nil {
		t.Fatal("compose has no up command")
	}
	var got []string
	var gotErr error
	up.Action = func(_ context.Context, cmd *cli.Command) error {
		got, gotErr = composeEgressArgs(cmd)
		return nil
	}
	root := &cli.Command{Name: "hull", Commands: []*cli.Command{compose}}
	if err := root.Run(context.Background(), append([]string{"hull", "compose", "up"}, args...)); err != nil {
		t.Fatalf("compose up %q: %v", args, err)
	}
	return got, gotErr
}

// compose up hands its egress policy to the project's gateway in the
// gateway's own flags, so the documented remedy for a host service,
// --egress-allow cidr=<host address>/32, works for a project too. Every flag
// it passes is one network-gateway takes.
func TestComposeUpPassesEgressToTheGateway(t *testing.T) {
	got, err := composeUpEgress(t, "--egress-default", "allow",
		"--egress-allow", "cidr=192.168.1.20/32", "--egress-deny", "host=*.example.com",
		"--egress-refresh", "1m")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--egress-default", "allow", "--egress-allow", "cidr=192.168.1.20/32",
		"--egress-deny", "host=*.example.com", "--egress-refresh", "1m0s"}
	if !slices.Equal(got, want) {
		t.Errorf("gateway egress flags = %q, want %q", got, want)
	}
	gw := networkGatewayCommand()
	for _, a := range got {
		if name, ok := strings.CutPrefix(a, "--"); ok && !hasFlag(gw, name) {
			t.Errorf("network-gateway does not take --%s", name)
		}
	}

	if got, err := composeUpEgress(t); err != nil || len(got) != 0 {
		t.Errorf("no policy: gateway egress flags %q, %v; want none", got, err)
	}
}

// A policy the gateway would refuse is refused by compose up itself, before
// it creates anything.
func TestComposeUpRefusesABadEgressPolicy(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--egress-allow", "cidr=10.0.0.0/8"}, "--egress-default"},
		{[]string{"--egress-default", "maybe"}, "--egress-default"},
		{[]string{"--egress-default", "deny", "--egress-allow", "cidr=10.0.0.0/33"}, "10.0.0.0/33"},
	} {
		if _, err := composeUpEgress(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("compose up %q: %v, want an error naming %q", tc.args, err, tc.want)
		}
	}
}
