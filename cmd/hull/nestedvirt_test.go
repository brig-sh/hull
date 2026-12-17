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

import "testing"

// --nested-virt or HULL_NESTED_VIRT=1 ask for it; anything else in the
// variable is refused rather than read as off.
func TestNestedVirtRequested(t *testing.T) {
	for _, tc := range []struct {
		flag    bool
		env     string
		want    bool
		wantErr bool
	}{
		{},
		{flag: true, want: true},
		{env: "1", want: true},
		{env: "0"},
		{flag: true, env: "0", want: true},
		{env: "yes", wantErr: true},
		{env: "true", wantErr: true},
	} {
		got, err := nestedVirtRequested(tc.flag, tc.env)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("nestedVirtRequested(%v, %q) = %v, %v; want %v, error %v", tc.flag, tc.env, got, err, tc.want, tc.wantErr)
		}
	}
}
