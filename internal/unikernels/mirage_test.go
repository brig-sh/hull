// Copyright (c) 2023-2026, Nubificus LTD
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

package unikernels

import "testing"

func TestMirageInitSubnetMask(t *testing.T) {
	tests := []struct {
		name        string
		mask        string
		ip          string
		gateway     string
		wantAddress string
		wantGateway string
	}{
		{
			name:        "non-/24 mask is used correctly",
			mask:        "255.255.255.240",
			ip:          "10.0.0.1",
			gateway:     "10.0.0.14",
			wantAddress: "--ipv4=10.0.0.1/28",
			wantGateway: "--ipv4-gateway=10.0.0.14",
		},
		{
			name:        "/24 mask still works",
			mask:        "255.255.255.0",
			ip:          "192.168.1.5",
			gateway:     "192.168.1.1",
			wantAddress: "--ipv4=192.168.1.5/24",
			wantGateway: "--ipv4-gateway=192.168.1.1",
		},
		{
			name: "no network when mask is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMirage()
			err := m.Init(Params{IP: tt.ip, Mask: tt.mask, Gateway: tt.gateway})
			if err != nil {
				t.Fatal(err)
			}
			if m.Net.Address != tt.wantAddress {
				t.Errorf("address: got %q, want %q", m.Net.Address, tt.wantAddress)
			}
			if m.Net.Gateway != tt.wantGateway {
				t.Errorf("gateway: got %q, want %q", m.Net.Gateway, tt.wantGateway)
			}
		})
	}
}

func TestMirageInitRefusesABadMask(t *testing.T) {
	m := newMirage()
	if err := m.Init(Params{IP: "10.0.0.2", Mask: "255.255.0", Gateway: "10.0.0.1"}); err == nil {
		t.Fatal("a three-part mask was accepted")
	}
}
