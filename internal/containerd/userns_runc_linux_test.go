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

//go:build linux

package containerd

import (
	"strings"
	"testing"
)

// The runc version comes from the features the daemon's runc shim reports,
// which are those of the runc the daemon runs.
func TestRuncVersionOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
		bad  string
	}{
		{"runc 1.3.6", []byte(`{"ociVersionMin":"1.0.0","annotations":{"org.opencontainers.runc.version":"1.3.6",` +
			`"org.opencontainers.runc.commit":"v1.3.6-0-g"}}`), "1.3.6", ""},
		{"no features", nil, "", "older than 1.1"},
		{"another runtime", []byte(`{"annotations":{"io.github.crun.version":"1.19"}}`), "", "is not runc"},
		{"not JSON", []byte("runc"), "", "read the features"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runcVersionOf(tc.raw)
			if tc.bad != "" {
				if err == nil || !strings.Contains(err.Error(), tc.bad) {
					t.Fatalf("runcVersionOf = %q, %v; want %q", got, err, tc.bad)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("runcVersionOf = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// btrfs takes an idmapped mount from Linux 5.15, ext4 and xfs from 5.12.
func TestIdmapFSSupportedVersions(t *testing.T) {
	for _, tc := range []struct {
		fs, release string
		want        bool
	}{
		{"btrfs", "5.14.21", false},
		{"btrfs", "5.15.0-91-generic", true},
		{"ext4", "5.12.0", true},
		{"ext4", "5.11.22", false},
		{"tmpfs", "6.2.16", false},
		{"tmpfs", "6.3.0", true},
		{"nfs", "6.8.0", false},
	} {
		if got := idmapFSSupported(tc.fs, tc.release); got != tc.want {
			t.Errorf("idmapFSSupported(%s, %s) = %v, want %v", tc.fs, tc.release, got, tc.want)
		}
	}
}
