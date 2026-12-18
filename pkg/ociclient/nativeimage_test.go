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

package ociclient

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type nativeEntry struct {
	name, body, link string
	typ              byte
}

func nativeTar(t *testing.T, entries ...nativeEntry) *bytes.Reader {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Linkname: e.link, Mode: 0o644, Size: int64(len(e.body))}
		if e.typ == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b.Bytes())
}

// tree lists every file under dir as "path=content", and every directory as
// "path/".
func nativeTree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, dir+string(filepath.Separator)))
		if fi.IsDir() {
			out = append(out, rel+"/")
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out = append(out, rel+"="+string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func applyAll(t *testing.T, layers ...*bytes.Reader) string {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, l := range layers {
		if err := applyNativeLayer(root, l); err != nil {
			t.Fatalf("applyNativeLayer: %v", err)
		}
	}
	return dir
}

// A Windows container layer keeps its files under Files/ and its registry
// hives under Hives/: the files are the tree, the hives are not.
func TestNativeLayerTakesFilesAndSkipsHives(t *testing.T) {
	dir := applyAll(t, nativeTar(t,
		nativeEntry{name: "Files", typ: tar.TypeDir},
		nativeEntry{name: "Files/app", typ: tar.TypeDir},
		nativeEntry{name: "Files/app/probe.exe", body: "MZ"},
		nativeEntry{name: "Files/app/probe2.exe", typ: tar.TypeLink, link: "Files/app/probe.exe"},
		nativeEntry{name: "Hives/Software_Delta", body: "regf"},
	))
	got := strings.Join(nativeTree(t, dir), " ")
	if got != "app/ app/probe.exe=MZ app/probe2.exe=MZ" {
		t.Fatalf("tree: %s", got)
	}
}

// A plain tar, as a build tool makes for a single binary, is taken as it is,
// and the next layer's whiteouts remove from it.
func TestNativeLayerPlainTarAndWhiteouts(t *testing.T) {
	dir := applyAll(t,
		nativeTar(t,
			nativeEntry{name: "bin/", typ: tar.TypeDir},
			nativeEntry{name: "bin/a.exe", body: "a"},
			nativeEntry{name: "bin/b.exe", body: "b"},
			nativeEntry{name: "etc/c.txt", body: "c"},
			nativeEntry{name: "etc/d.txt", body: "d"},
		),
		nativeTar(t,
			nativeEntry{name: "bin/.wh.a.exe"},
			nativeEntry{name: "etc/.wh..wh..opq"},
			nativeEntry{name: "etc/e.txt", body: "e"},
			nativeEntry{name: "bin/b.exe", body: "B"},
		),
	)
	got := strings.Join(nativeTree(t, dir), " ")
	if got != "bin/ bin/b.exe=B etc/ etc/e.txt=e" {
		t.Fatalf("tree: %s", got)
	}
}

// No entry leaves the tree, whatever its name says, and a link is not made.
func TestNativeLayerStaysInsideAndSkipsLinks(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	err = applyNativeLayer(root, nativeTar(t,
		nativeEntry{name: "../escape.txt", body: "x"},
		nativeEntry{name: `..\..\escape2.txt`, body: "x"},
		nativeEntry{name: "link", typ: tar.TypeSymlink, link: "/etc/passwd"},
		nativeEntry{name: "fifo", typ: tar.TypeFifo},
	))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
		t.Error("an entry was written outside the tree")
	}
	got := strings.Join(nativeTree(t, dir), " ")
	if got != "escape.txt=x escape2.txt=x" {
		t.Fatalf("tree: %s", got)
	}
}
