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

package ext4img

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
)

// tarBlock is one 512-byte tar header with the fields these tests need.
func tarBlock(name string, typ byte, size int64) []byte {
	b := make([]byte, 512)
	copy(b[0:], name)
	copy(b[100:], "0000644\x00")
	copy(b[108:], "0000000\x00")
	copy(b[116:], "0000000\x00")
	copy(b[124:], fmt.Sprintf("%011o\x00", size))
	copy(b[136:], "00000000000\x00")
	copy(b[148:], "        ")
	b[156] = typ
	copy(b[257:], "ustar\x0000")
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

func padBlock(data []byte) []byte {
	if r := len(data) % 512; r != 0 {
		data = append(data, make([]byte, 512-r)...)
	}
	return data
}

// paxRecords encodes PAX records as "<length> <key>=<value>\n".
func paxRecords(kv ...string) []byte {
	var out []byte
	for i := 0; i < len(kv); i += 2 {
		rec := kv[i] + "=" + kv[i+1] + "\n"
		n := len(rec) + 1
		for len(fmt.Sprint(n))+1+len(rec) != n {
			n = len(fmt.Sprint(n)) + 1 + len(rec)
		}
		out = append(out, fmt.Sprintf("%d %s", n, rec)...)
	}
	return out
}

// sparseLayer is a layer whose one regular file "big" is a PAX 1.0 sparse
// file: a few hundred bytes in the stream, and size bytes of zeros once the
// reader has expanded it.
func sparseLayer(size int64) Layer {
	var buf bytes.Buffer
	rec := paxRecords("GNU.sparse.major", "1", "GNU.sparse.minor", "0",
		"GNU.sparse.name", "big", "GNU.sparse.realsize", fmt.Sprint(size))
	buf.Write(tarBlock("PaxHeaders/big", 'x', int64(len(rec))))
	buf.Write(padBlock(rec))
	// The map of a sparse 1.0 file is in its data: no data segments, so the
	// whole file is one hole.
	m := padBlock([]byte("0\n"))
	buf.Write(tarBlock("GNUSparseFile.0/big", '0', int64(len(m))))
	buf.Write(m)
	buf.Write(make([]byte, 1024))
	b := buf.Bytes()
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// The fixture is a sparse file as archive/tar reads it: a stream of about
// 2 KiB that declares a large file.
func TestSparseFixtureReadsAsALargeFile(t *testing.T) {
	rc, _ := sparseLayer(1 << 20)()
	tr := tar.NewReader(rc)
	h, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "big" || h.Size != 1<<20 {
		t.Fatalf("header %q size %d, want big and %d", h.Name, h.Size, 1<<20)
	}
	n, err := io.Copy(io.Discard, tr)
	if err != nil || n != 1<<20 {
		t.Fatalf("read %d bytes, %v; want the holes as %d zeros", n, err, 1<<20)
	}
}

func TestFlattenRefusesASparseFileThatExpandsPastTheLayerCap(t *testing.T) {
	lim := defaultLimits
	lim.layerBytes = 1 << 20
	_, err := flatten([]Layer{sparseLayer(1 << 30)}, lim)
	if err == nil || !strings.Contains(err.Error(), "holes of sparse files") {
		t.Fatalf("a sparse file of 1 GiB under a 1 MiB cap = %v, want a refusal that names the holes", err)
	}
	t.Logf("refusal: %v", err)

	// Control: the same fixture under the cap is accepted and reads back as
	// zeros, so the refusal above is the cap and not the fixture.
	flat, err := flatten([]Layer{sparseLayer(64 << 10)}, lim)
	if err != nil {
		t.Fatalf("a sparse file under the cap: %v", err)
	}
	var got int64
	for e, err := range flat.All() {
		if err != nil {
			t.Fatal(err)
		}
		if e.Data != nil {
			n, err := io.Copy(io.Discard, e.Data)
			if err != nil {
				t.Fatal(err)
			}
			got += n
		}
	}
	if got != 64<<10 {
		t.Fatalf("read %d bytes of content, want %d", got, 64<<10)
	}
}

// The sizes of the entries of one layer add up against the cap, and a
// second layer starts from zero.
func TestFlattenCapsTheContentOfALayerInTotal(t *testing.T) {
	lim := defaultLimits
	lim.layerBytes = 100
	big := strings.Repeat("x", 60)
	_, err := flatten([]Layer{layerOf(t, file("a", 0o644, big), file("b", 0o644, big))}, lim)
	if err == nil || !strings.Contains(err.Error(), "bytes of file content") {
		t.Fatalf("two files of 60 bytes under a cap of 100 = %v", err)
	}
	if _, err := flatten([]Layer{
		layerOf(t, file("a", 0o644, big)),
		layerOf(t, file("b", 0o644, big)),
	}, lim); err != nil {
		t.Fatalf("one file of 60 bytes in each of two layers: %v", err)
	}
}

// The check on what is written holds even when the declared sizes were
// within the cap, as it would for a stream that was changed after the scan.
func TestFlattenStopsAWriteThatPassesTheBudget(t *testing.T) {
	flat, err := Flatten([]Layer{layerOf(t, file("a", 0o644, strings.Repeat("x", 300)))})
	if err != nil {
		t.Fatal(err)
	}
	flat.lim.layerBytes = 100
	var readErr error
	for e, err := range flat.All() {
		if err != nil {
			t.Fatal(err)
		}
		if e.Data != nil {
			_, readErr = io.Copy(io.Discard, e.Data)
		}
	}
	if readErr == nil || !strings.Contains(readErr.Error(), "bytes of file content") {
		t.Fatalf("reading 300 bytes against a budget of 100 = %v", readErr)
	}
}

func TestFlattenCapsTheEntryCount(t *testing.T) {
	lim := defaultLimits
	lim.entries = 50
	var entries []fe
	for i := 0; i < 51; i++ {
		entries = append(entries, file(fmt.Sprintf("f%d", i), 0o644, ""))
	}
	_, err := flatten([]Layer{layerOf(t, entries...)}, lim)
	if err == nil || !strings.Contains(err.Error(), "more than 50 entries") {
		t.Fatalf("51 entries under a cap of 50 = %v", err)
	}
	if _, err := flatten([]Layer{layerOf(t, entries[:50]...)}, lim); err != nil {
		t.Fatalf("50 entries under a cap of 50: %v", err)
	}
}

// Names, link targets and directory attributes held across the layers are
// bounded, so entries with long names cannot hold the stream in memory.
func TestFlattenCapsTheBytesOfNamesAndAttributes(t *testing.T) {
	lim := defaultLimits
	lim.metaBytes = 1000

	var longNames []fe
	for i := 0; i < 20; i++ {
		longNames = append(longNames, file(fmt.Sprintf("%s%d", strings.Repeat("n", 100), i), 0o644, ""))
	}
	_, err := flatten([]Layer{layerOf(t, longNames...)}, lim)
	if err == nil || !strings.Contains(err.Error(), "names and attributes hold more than 1000 bytes") {
		t.Fatalf("20 names of 100 bytes under a cap of 1000 = %v", err)
	}

	// The bytes add up across layers, since the directories and the tree of
	// the earlier ones are still held.
	_, err = flatten([]Layer{layerOf(t, longNames[:6]...), layerOf(t, longNames[6:12]...)}, lim)
	if err == nil {
		t.Fatal("two layers of 6 names of 100 bytes passed a cap of 1000 together")
	}

	// A directory's extended attributes count.
	d := dir("d/", 0o755)
	d.xattrs = map[string]string{"user.big": strings.Repeat("v", 2000)}
	_, err = flatten([]Layer{layerOf(t, d)}, lim)
	if err == nil || !strings.Contains(err.Error(), "names and attributes") {
		t.Fatalf("a directory with 2000 bytes of xattrs under a cap of 1000 = %v", err)
	}

	// Control: a layer well inside the cap is accepted.
	if _, err := flatten([]Layer{layerOf(t, longNames[:5]...)}, lim); err != nil {
		t.Fatalf("5 names of 100 bytes under a cap of 1000: %v", err)
	}
}

// What a layer keeps of its entries is the path, and for a directory a
// header with the fields the writer uses. A regular file keeps no header,
// and a directory does not keep PAX records other than extended attributes.
func TestReadLayerKeepsNoRawHeaders(t *testing.T) {
	d := dir("d/", 0o750)
	d.uid, d.gid = 7, 8
	d.xattrs = map[string]string{"user.k": "v"}
	h := dir("e/", 0o755).header()
	h.PAXRecords = map[string]string{"comment": strings.Repeat("c", 4096), "SCHILY.xattr.user.n": "1"}
	layer := rawLayerOf(t, d.header(), h, file("d/f", 0o644, "").header())
	var total int
	var meta int64
	items, err := readLayer(layer, defaultLimits, &total, &meta)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("%d items, want 3", len(items))
	}
	if items[2].hdr != nil {
		t.Errorf("a regular file keeps a header: %+v", items[2].hdr)
	}
	if got := items[0].hdr; got.Mode != 0o750 || got.Uid != 7 || got.Gid != 8 || got.PAXRecords["SCHILY.xattr.user.k"] != "v" {
		t.Errorf("the directory header lost a field: %+v", got)
	}
	if _, ok := items[1].hdr.PAXRecords["comment"]; ok {
		t.Errorf("a PAX record that is not an extended attribute was kept: %v", items[1].hdr.PAXRecords)
	}
	if items[1].hdr.PAXRecords["SCHILY.xattr.user.n"] != "1" {
		t.Errorf("an extended attribute was dropped: %v", items[1].hdr.PAXRecords)
	}
}
