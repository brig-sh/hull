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

//go:build !windows

package ociclient

import (
	"context"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestPullNamesThePlatformsOnAMiss(t *testing.T) {
	ref, _, _ := testIndexRegistry(t)
	c, _ := newClient(t)

	_, err := c.PullPlatform(context.Background(), ref, "darwin/arm64")
	if err == nil {
		t.Fatal("pulling darwin/arm64 from a linux-only index succeeded")
	}
	for _, want := range []string{"linux/amd64, linux/arm64", "darwin/arm64"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestPullDarwinVariantCoexistsWithLinux(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	tagged, err := name.ParseReference(u.Host+"/urunc/mac:latest", name.Insecure)
	if err != nil {
		t.Fatalf("ParseReference: %v", err)
	}
	linux := platformImage(t, "linux child", "linux", "arm64")
	darwin := platformImage(t, "darwin child", "darwin", runtime.GOARCH)
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: linux, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
		mutate.IndexAddendum{Add: darwin, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "darwin", Architecture: runtime.GOARCH}}},
	)
	if err := remote.WriteIndex(tagged, index); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	c, s := newClient(t)
	lres, err := c.PullPlatform(context.Background(), tagged.String(), "linux/arm64")
	if err != nil {
		t.Fatalf("pull linux: %v", err)
	}
	dplat := "darwin/" + runtime.GOARCH
	dres, err := c.PullPlatform(context.Background(), tagged.String(), dplat)
	if err != nil {
		t.Fatalf("pull %s: %v", dplat, err)
	}
	if lres.Digest == dres.Digest {
		t.Fatal("linux and darwin variants share a digest")
	}
	meta, err := s.GetImage(dres.Digest)
	if err != nil {
		t.Fatalf("GetImage darwin: %v", err)
	}
	if meta.Platform != dplat {
		t.Errorf("Platform = %q, want %q", meta.Platform, dplat)
	}
	for _, d := range []string{lres.Digest, dres.Digest} {
		if !s.ImageComplete(d) {
			t.Errorf("image %s not complete in the store", d)
		}
	}
}

// The registry writes an index entry's platform, and the miss error reaches
// the user's terminal: a field with an escape sequence, or bytes that are not
// UTF-8, is quoted with them escaped.
func TestPullMissEscapesThePlatforms(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	tagged, err := name.ParseReference(u.Host+"/urunc/hostile:latest", name.Insecure)
	if err != nil {
		t.Fatalf("ParseReference: %v", err)
	}
	img := platformImage(t, "hostile child", "linux", "arm64")
	index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
		Add: img,
		Descriptor: v1.Descriptor{Platform: &v1.Platform{
			OS: "linux\x1b]52;c;?\x07", Architecture: "arm64", Variant: "v8\u009b2J",
		}},
	})
	if err := remote.WriteIndex(tagged, index); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	c, _ := newClient(t)
	_, err = c.PullPlatform(context.Background(), tagged.String(), "darwin/arm64")
	if err == nil {
		t.Fatal("pulling darwin/arm64 from a linux-only index succeeded")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\x1b\x07\u009b") {
		t.Errorf("error carries the registry's control bytes: %q", msg)
	}
	for _, want := range []string{`"linux\x1b]52;c;?\a"/arm64/`, `/"v8\u009b2J"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks the escaped field %s", msg, want)
		}
	}
}

func TestPrintablePlatformField(t *testing.T) {
	for in, want := range map[string]string{
		"linux":       "linux",
		"v8":          "v8",
		"plain space": "plain space",
		"a\x1bb":      `"a\x1bb"`,
		"a\nb":        `"a\nb"`,
		"\xff":        `"\xff"`,
		"\u202eevil":  `"\u202eevil"`,
	} {
		if got := printablePlatformField(in); got != want {
			t.Errorf("printablePlatformField(%q) = %s, want %s", in, got, want)
		}
	}
}
