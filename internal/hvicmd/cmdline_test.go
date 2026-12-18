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

package hvicmd

import "testing"

func TestContainerBootCmdline(t *testing.T) {
	cases := []struct {
		name  string
		net   Net
		extra []string
		want  string
	}{
		{"no network", Net{}, nil, "panic=-1 console=ttyS0 rdinit=/init"},
		{"tsc", Net{}, []string{"tsc_early_khz=3993597"},
			"panic=-1 console=ttyS0 tsc_early_khz=3993597 rdinit=/init"},
		{"dhcp", Net{DHCP: true}, []string{"tsc_early_khz=1"},
			"panic=-1 console=ttyS0 ip=dhcp tsc_early_khz=1 rdinit=/init"},
		{"static in subnet", Net{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1"}, nil,
			"panic=-1 console=ttyS0 ip=10.87.0.10::10.87.0.1:255.255.255.0:urunc:eth0:off:10.87.0.1 rdinit=/init"},
		{"static with a host name", Net{Address: "10.87.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0", DNS: "10.87.0.1", Hostname: "web"}, nil,
			"panic=-1 console=ttyS0 ip=10.87.0.10::10.87.0.1:255.255.255.0:web:eth0:off:10.87.0.1 rdinit=/init"},
		{"static outside subnet", Net{Address: "10.88.0.10", Gateway: "10.87.0.1", Mask: "255.255.255.0"}, nil,
			"panic=-1 console=ttyS0 ip=10.88.0.10::10.87.0.1:255.255.255.0:urunc:eth0:off URUNIT_DEFROUTE=1 rdinit=/init"},
		{"empty extra is dropped", Net{}, []string{""},
			"panic=-1 console=ttyS0 rdinit=/init"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ContainerBootCmdline("ttyS0", tc.net, tc.extra...); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
