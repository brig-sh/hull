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

//go:build darwin

package main

import (
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// darwinImageSpec is a darwin/<GOARCH> image whose single layer holds files,
// each written 0755 so a script in it runs.
func darwinImageSpec(files map[string]string, entrypoint, env []string, workdir string) processTestImage {
	return processTestImage{
		OS: "darwin", Arch: runtime.GOARCH, Files: files,
		Config: v1.Config{Entrypoint: entrypoint, Env: env, WorkingDir: workdir},
	}
}

// testRegistryRef starts an in-process registry with anonymous pulls and
// returns a reference to a repository in it.
func testRegistryRef(t *testing.T) name.Reference {
	t.Helper()
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dockerConfig)
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(u.Host+"/hull/live:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// serveDarwinImage serves a darwin/<GOARCH> single-manifest image built from
// files and returns the reference to pull.
func serveDarwinImage(t *testing.T, files map[string]string, entrypoint, env []string, workdir string) string {
	t.Helper()
	ref := testRegistryRef(t)
	img := buildProcessImage(t, darwinImageSpec(files, entrypoint, env, workdir))
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("push image: %v", err)
	}
	return ref.String()
}

// serveDarwinIndex serves an index of the darwin/<GOARCH> image built from
// files and a linux/arm64 sibling with the same files and config. It returns
// the reference to pull and the manifest digests of the two entries.
func serveDarwinIndex(t *testing.T, files map[string]string, entrypoint, env []string,
	workdir string) (ref, darwinDigest, linuxDigest string) {
	t.Helper()
	r := testRegistryRef(t)
	darwinSpec := darwinImageSpec(files, entrypoint, env, workdir)
	linuxSpec := darwinSpec
	linuxSpec.OS, linuxSpec.Arch = "linux", "arm64"
	var adds []mutate.IndexAddendum
	var digests []string
	for _, spec := range []processTestImage{darwinSpec, linuxSpec} {
		img := buildProcessImage(t, spec)
		d, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		digests = append(digests, d.String())
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: spec.OS, Architecture: spec.Arch},
		}})
	}
	if err := remote.WriteIndex(r, mutate.AppendManifests(empty.Index, adds...)); err != nil {
		t.Fatalf("push index: %v", err)
	}
	return r.String(), digests[0], digests[1]
}
