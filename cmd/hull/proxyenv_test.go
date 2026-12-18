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
	"slices"
	"testing"
)

func TestProxyEnv(t *testing.T) {
	for _, tc := range []struct {
		name            string
		proxy, loopback string
		want            []string
	}{
		{name: "no proxy"},
		{name: "no proxy, loopback set", loopback: "127.0.0.1"},
		{name: "macOS", proxy: "127.0.0.1:40001", loopback: "127.0.0.1", want: []string{
			"HTTP_PROXY=http://127.0.0.1:40001",
			"HTTPS_PROXY=http://127.0.0.1:40001",
			"http_proxy=http://127.0.0.1:40001",
			"https_proxy=http://127.0.0.1:40001",
			"NO_PROXY=127.0.0.1,localhost",
			"no_proxy=127.0.0.1,localhost",
		}},
		{name: "Windows relay", proxy: "127.12.0.7:40001", loopback: "127.12.0.7", want: []string{
			"HTTP_PROXY=http://127.12.0.7:40001",
			"HTTPS_PROXY=http://127.12.0.7:40001",
			"http_proxy=http://127.12.0.7:40001",
			"https_proxy=http://127.12.0.7:40001",
			"NO_PROXY=127.12.0.7,localhost",
			"no_proxy=127.12.0.7,localhost",
		}},
		{name: "no loopback address", proxy: "127.0.0.1:1", want: []string{
			"HTTP_PROXY=http://127.0.0.1:1",
			"HTTPS_PROXY=http://127.0.0.1:1",
			"http_proxy=http://127.0.0.1:1",
			"https_proxy=http://127.0.0.1:1",
			"NO_PROXY=localhost",
			"no_proxy=localhost",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyEnv(tc.proxy, tc.loopback); !slices.Equal(got, tc.want) {
				t.Errorf("proxyEnv(%q, %q) = %q, want %q", tc.proxy, tc.loopback, got, tc.want)
			}
		})
	}
}
