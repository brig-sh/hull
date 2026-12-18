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

package main

import (
	"errors"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/brig-sh/hull/internal/containerd"
)

// An image whose user or group the user namespace does not map runs without
// one under --userns auto, and is refused under --userns on, with the id in
// the reason.
func TestCheckImageUser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   containerd.UsernsMode
		user   string
		on     bool
		refuse bool
	}{
		{"mapped user", containerd.UsernsAuto, "1000:1000", true, false},
		{"root", containerd.UsernsAuto, "", true, false},
		{"uid past the map, auto", containerd.UsernsAuto, "70000", false, false},
		{"gid past the map, auto", containerd.UsernsAuto, "1000:65536", false, false},
		{"uid past the map, on", containerd.UsernsOn, "70000:70000", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := processPlan{
				mode:   tc.mode,
				caller: containerd.Caller{UID: 1000, GID: 1000, Name: "alice"},
				userns: containerd.Userns{On: true, HostUID: 1000, HostGID: 1000},
			}
			err := p.checkImageUser(ocispec.ImageConfig{User: tc.user})
			if tc.refuse != (err != nil) {
				t.Fatalf("checkImageUser(%q) = %v, want refused %v", tc.user, err, tc.refuse)
			}
			if err != nil && (!errors.Is(err, containerd.ErrUsernsUnavailable) || !strings.Contains(err.Error(), "uid 70000")) {
				t.Errorf("refusal %v does not name the uid", err)
			}
			if p.userns.On != tc.on {
				t.Fatalf("user namespace on = %v, want %v (%s)", p.userns.On, tc.on, p.userns.Reason)
			}
			if !tc.on && !strings.Contains(p.userns.Reason, "maps ids 0 to 65535") {
				t.Errorf("reason %q does not say why", p.userns.Reason)
			}
		})
	}
}
