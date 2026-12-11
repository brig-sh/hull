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

func TestMewzCommandString(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		mewz     *Mewz
		expected string
	}{
		{
			name:     "no network configured",
			mewz:     &Mewz{},
			expected: "",
		},
		{
			name: "with network configured",
			mewz: &Mewz{
				Net: MewzNet{
					Address: "10.0.0.2",
					Mask:    24,
					Gateway: "10.0.0.1",
				},
			},
			expected: "ip=10.0.0.2/24 gateway=10.0.0.1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, err := tc.mewz.CommandString()
			if err != nil {
				t.Fatal(err)
			}
			if result != tc.expected {
				t.Errorf("got %q, want %q", result, tc.expected)
			}
		})
	}
}

// Without a mask Mewz falls back to a /24.
func TestMewzInitDefaultsTheMask(t *testing.T) {
	m := newMewz()
	if err := m.Init(Params{IP: "10.0.0.2", Gateway: "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if m.Net.Mask != 24 {
		t.Errorf("mask: got %d, want 24", m.Net.Mask)
	}
}
