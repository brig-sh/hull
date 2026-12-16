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

//go:build darwin || linux

package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/netgw"
)

// fakeEgress records what the endpoint asked of the network, and answers
// with err.
type fakeEgress struct {
	err     error
	def     string
	allow   []string
	deny    []string
	until   time.Time
	swaps   int
	reverts int
}

func (f *fakeEgress) SwapEgress(def string, allow, deny []string, until time.Time) error {
	if f.err != nil {
		return f.err
	}
	f.swaps++
	f.def, f.allow, f.deny, f.until = def, allow, deny, until
	return nil
}

func (f *fakeEgress) RevertEgress() { f.reverts++ }

func TestEgressAPISwapsAndReverts(t *testing.T) {
	f := &fakeEgress{}
	h := egressHandler(f)

	w := call(t, h, http.MethodPut, "/egress",
		`{"default":"deny","allow":["host=pypi.org","cidr=10.0.0.0/8"],"deny":["host=evil.test"],"until":"2026-12-16T13:00:00Z"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	want := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	if f.swaps != 1 || f.def != "deny" || !f.until.Equal(want) ||
		!slices.Equal(f.allow, []string{"host=pypi.org", "cidr=10.0.0.0/8"}) ||
		!slices.Equal(f.deny, []string{"host=evil.test"}) {
		t.Fatalf("the swap asked of the network: %+v", f)
	}

	// allow and deny may be absent.
	if w := call(t, h, http.MethodPut, "/egress", `{"default":"allow","until":"2026-12-16T13:00:00Z"}`); w.Code != http.StatusOK {
		t.Fatalf("PUT with no rules: %d %s", w.Code, w.Body)
	}

	if w := call(t, h, http.MethodDelete, "/egress", ""); w.Code != http.StatusOK || f.reverts != 1 {
		t.Fatalf("DELETE: %d %s, reverts %d", w.Code, w.Body, f.reverts)
	}
}

func TestEgressAPIRefusals(t *testing.T) {
	for _, tc := range []struct {
		what string
		err  error
		body string
		want int
	}{
		{"a body that is not JSON", nil, "{", http.StatusBadRequest},
		{"two JSON values", nil, `{"default":"allow","until":"2026-12-16T13:00:00Z"}{}`, http.StatusBadRequest},
		{"a field the gateway does not know", nil, `{"default":"allow","alow":["host=x"],"until":"2026-12-16T13:00:00Z"}`, http.StatusBadRequest},
		{"no until", nil, `{"default":"allow"}`, http.StatusBadRequest},
		{"an until that is not RFC 3339", nil, `{"default":"allow","until":"tomorrow"}`, http.StatusBadRequest},
		{"a policy the network refuses", fmt.Errorf("%w: until is not in the future", netgw.ErrEgressInvalid),
			`{"default":"allow","until":"2000-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"a gateway with no policy to revert to", netgw.ErrEgressUnfiltered,
			`{"default":"allow","until":"2026-12-16T13:00:00Z"}`, http.StatusConflict},
	} {
		f := &fakeEgress{err: tc.err}
		w := call(t, egressHandler(f), http.MethodPut, "/egress", tc.body)
		if w.Code != tc.want {
			t.Fatalf("%s: got %d, want %d (%s)", tc.what, w.Code, tc.want, w.Body)
		}
		reason := strings.TrimSuffix(w.Body.String(), "\n")
		if reason == "" || strings.Contains(reason, "\n") {
			t.Fatalf("%s: the reason is not one line: %q", tc.what, w.Body)
		}
		if tc.err == nil && f.swaps != 0 {
			t.Fatalf("%s: a refused request reached the network", tc.what)
		}
	}

	if w := call(t, egressHandler(&fakeEgress{}), http.MethodGet, "/egress", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: got %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
}
