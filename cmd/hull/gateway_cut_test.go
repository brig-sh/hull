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
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v3"
)

// fakeCutter records what the endpoint asked of the network.
type fakeCutter struct {
	cut bool
	err error
}

func (f *fakeCutter) Cut() error  { f.cut = true; return f.err }
func (f *fakeCutter) Restore()    { f.cut = false }
func (f *fakeCutter) IsCut() bool { return f.cut }

func TestCutAPI(t *testing.T) {
	h := cutHandler(&fakeCutter{})
	for _, step := range []struct{ method, want string }{
		{http.MethodGet, `{"cut":false}`},
		{http.MethodDelete, `{"cut":false}`},
		{http.MethodPut, `{"cut":true}`},
		{http.MethodPut, `{"cut":true}`},
		{http.MethodGet, `{"cut":true}`},
		{http.MethodDelete, `{"cut":false}`},
	} {
		w := call(t, h, step.method, "/cut", "")
		if got := strings.TrimSpace(w.Body.String()); w.Code != http.StatusOK || got != step.want {
			t.Fatalf("%s: %d %s, want 200 %s", step.method, w.Code, got, step.want)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s: Content-Type %q", step.method, ct)
		}
	}

	f := &fakeCutter{}
	if w := call(t, cutHandler(f), http.MethodPost, "/cut", ""); w.Code != http.StatusMethodNotAllowed || f.cut {
		t.Fatalf("POST: %d, cut %v", w.Code, f.cut)
	}

	f = &fakeCutter{err: errors.New("first\nsecond")}
	w := call(t, cutHandler(f), http.MethodPut, "/cut", "")
	reason := strings.TrimSuffix(w.Body.String(), "\n")
	if w.Code != http.StatusInternalServerError || !f.cut || !strings.Contains(reason, "first; second") || strings.Contains(reason, "\n") {
		t.Fatalf("a failed cut: %d %q, cut %v", w.Code, w.Body, f.cut)
	}
}

// --cut starts the gateway cut, and /cut on its API socket restores it.
func TestGatewayStartsCut(t *testing.T) {
	dir := shortSocketDir(t)
	sock := socketPath(t, dir, "gw.sock")
	api := socketPath(t, dir, "gw.api")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		root := &cli.Command{Name: "hull", Commands: []*cli.Command{networkGatewayCommand()}}
		done <- root.Run(ctx, []string{"hull", "network-gateway", "--socket", sock, "--api", api, "--cut"})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", api)
		},
	}}
	ask := func(method string) (string, error) {
		req, err := http.NewRequest(method, "http://gateway/cut", nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return strings.TrimSpace(string(body)), err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := ask(http.MethodGet)
		if err == nil {
			if got != `{"cut":true}` {
				t.Fatalf("GET /cut = %s", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway never served its API: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, err := ask(http.MethodDelete); err != nil || got != `{"cut":false}` {
		t.Fatalf("DELETE /cut = %s, %v", got, err)
	}
}
