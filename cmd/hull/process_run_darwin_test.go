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
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
	"github.com/brig-sh/hull/pkg/telemetry"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// processStoreDir is a scratch store newApp opens without mounting an APFS
// image over it. It is under t.TempDir(), so its real path is under
// /private/var, which is what the profile must name.
func processStoreDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ignored, err := storeIgnoresOwnership(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ignored {
		t.Skip("scratch filesystem ignores ownership; the store would need remounting")
	}
	if err := os.WriteFile(filepath.Join(dir, storeMarkerName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// instancesLeft lists what is under the store's instances directory.
func instancesLeft(t *testing.T, storeDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(storeDir, "instances"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// fakeSandboxExec points sandboxExecPath at a script that records its argv
// and environment in the returned directory, then runs tail (sh -c tail by
// default: sleep). It never sandboxes anything.
func fakeSandboxExec(t *testing.T, tail string) string {
	t.Helper()
	dir := t.TempDir()
	if tail == "" {
		tail = "exec /bin/sleep 30"
	}
	// Each file appears under its final name only once written whole (write
	// to .tmp, then mv): waitForFile returns at the first sight of a file, and
	// a plain redirect creates it empty before it fills it.
	// env is the launcher's own environment, and envfile what the sandbox
	// script reads from descriptor 3 for the command (fakeCommandEnv), which
	// the stand-in opens again for whatever its tail runs. argv is
	// NUL-separated: the sandbox script holds a newline.
	script := "#!/bin/sh\n" +
		"out=" + dir + "\n" +
		"/usr/bin/env > \"$out/env.tmp\" && /bin/mv \"$out/env.tmp\" \"$out/env\"\n" +
		"/bin/cat <&3 > \"$out/envfile.tmp\" && /bin/mv \"$out/envfile.tmp\" \"$out/envfile\"; " +
		"exec 3< \"$out/envfile\"\n" +
		"printf '%s\\0' \"$@\" > \"$out/argv.tmp\" && /bin/mv \"$out/argv.tmp\" \"$out/argv\"\n" +
		tail + "\n"
	exe := filepath.Join(dir, "sandbox-exec")
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := sandboxExecPath
	sandboxExecPath = exe
	t.Cleanup(func() { sandboxExecPath = prev })
	return dir
}

// fakeArgv is the argv the fake sandbox-exec in dir ran with, once it ran.
func fakeArgv(t *testing.T, dir string) []string {
	t.Helper()
	return strings.Split(strings.TrimSuffix(waitForFile(t, filepath.Join(dir, "argv")), "\x00"), "\x00")
}

// fakeCommandEnv is the environment the sandbox script of the fake
// sandbox-exec in dir would give the command, one KEY=value a line. It is
// read from the export lines, not from a process, so a SIP that strips DYLD_*
// from a system binary's environment does not change it.
func fakeCommandEnv(t *testing.T, dir string) string {
	t.Helper()
	vals := envScriptValues(t, waitForFile(t, filepath.Join(dir, "envfile")))
	keys := slices.Sorted(maps.Keys(vals))
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + vals[k] + "\n")
	}
	return b.String()
}

// envScriptValues reads back the variables a sandboxEnvScript exports.
func envScriptValues(t *testing.T, script string) map[string]string {
	t.Helper()
	const export = "command export "
	out := map[string]string{}
	rest := script
	for {
		i := strings.Index(rest, export)
		if i < 0 {
			return out
		}
		rest = rest[i+len(export):]
		eq := strings.Index(rest, "='")
		if eq < 0 {
			t.Fatalf("export line without a quoted value: %q", rest)
		}
		k := rest[:eq]
		rest = rest[eq+2:]
		var v strings.Builder
		for {
			j := strings.IndexByte(rest, '\'')
			if j < 0 {
				t.Fatalf("unterminated value of %s", k)
			}
			v.WriteString(rest[:j])
			rest = rest[j+1:]
			if !strings.HasPrefix(rest, `\''`) {
				break
			}
			v.WriteByte('\'')
			rest = rest[3:]
		}
		out[k] = v.String()
	}
}

// waitForFile waits until path exists and returns its contents.
func waitForFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processTestImage is one image the in-process registry serves.
type processTestImage struct {
	OS, Arch string
	// Files maps a path in the image to its contents; each is written 0755,
	// its parent directories 0755.
	Files  map[string]string
	Config v1.Config
}

// serveProcessImages pushes imgs to an in-process registry and returns the
// reference to pull: an index of them when asIndex is set, else the single
// image's manifest. Pulls are anonymous.
func serveProcessImages(t *testing.T, asIndex bool, imgs ...processTestImage) string {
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
	ref, err := name.ParseReference(u.Host+"/hull/process:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	built := make([]v1.Image, len(imgs))
	for i, spec := range imgs {
		built[i] = buildProcessImage(t, spec)
	}
	if !asIndex {
		if len(built) != 1 {
			t.Fatalf("a single manifest needs one image, got %d", len(built))
		}
		if err := remote.Write(ref, built[0]); err != nil {
			t.Fatalf("push image: %v", err)
		}
		return ref.String()
	}
	var adds []mutate.IndexAddendum
	for i, img := range built {
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: imgs[i].OS, Architecture: imgs[i].Arch},
		}})
	}
	if err := remote.WriteIndex(ref, mutate.AppendManifests(empty.Index, adds...)); err != nil {
		t.Fatalf("push index: %v", err)
	}
	return ref.String()
}

// buildProcessImage is spec as an image of one layer.
func buildProcessImage(t *testing.T, spec processTestImage) v1.Image {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	var paths []string
	for p := range spec.Files {
		paths = append(paths, strings.TrimPrefix(p, "/"))
	}
	sort.Strings(paths)
	for _, p := range paths {
		var parents []string
		for d := path.Dir(p); d != "." && d != "/" && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
			parents = append(parents, d)
		}
		slices.Reverse(parents)
		for _, d := range parents {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
		}
		body := spec.Files["/"+p]
		if body == "" {
			body = spec.Files[p]
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture, cf.Config = spec.OS, spec.Arch, spec.Config
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestProcessRunRefusals(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	other := t.TempDir()
	notExec := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := t.TempDir()
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	imagesDir := filepath.Join(storeDir, "images")

	proc := []string{"run", "--isolation", "process"}
	host := []string{"--exec-host", "/usr/bin/true"}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"net shared", append(slices.Clone(proc), "--net", "shared", "img"), "--net shared: a process instance has no network device"},
		{"hypervisor", append(slices.Clone(proc), "--hypervisor", "vz", "img"), "--hypervisor"},
		{"qemu-path", append(slices.Clone(proc), "--qemu-path", "/usr/bin/false", "img"), "--qemu-path"},
		{"rootfs-type", append(slices.Clone(proc), "--rootfs-type", "block", "img"), "--rootfs-type"},
		{"gui", append(slices.Clone(proc), "--gui", "img"), "--gui"},
		{"gui-title", append(slices.Clone(proc), "--gui-title", "t", "img"), "--gui-title"},
		{"rosetta", append(slices.Clone(proc), "--rosetta", "img"), "--rosetta"},
		{"shared-dir", append(slices.Clone(proc), "--shared-dir", other+":/mnt", "img"), "--shared-dir"},
		{"shared-dir-fd", append(slices.Clone(proc), "--shared-dir-fd", "3:/mnt", "img"), "--shared-dir-fd"},
		{"add-host", append(slices.Clone(proc), "--add-host", "db:10.0.0.2", "img"), "--add-host"},
		{"annotation", append(slices.Clone(proc), "--annotation", "k=v", "img"), "--annotation"},
		{"no-boot-assets", append(slices.Clone(proc), "--no-boot-assets", "img"), "--no-boot-assets"},
		{"wait-ip", append(slices.Clone(proc), "--wait-ip", "img"), "--wait-ip"},
		{"stop-grace", append(slices.Clone(proc), "--stop-grace", "3", "img"), "--stop-grace"},
		{"hostname", append(slices.Clone(proc), "--hostname", "box", "img"), "--hostname: a process instance keeps the host's name"},
		{"mem", append(slices.Clone(proc), "--mem", "1024", "img"), "--mem"},
		{"cpus", append(slices.Clone(proc), "--cpus", "2", "img"), "--cpus"},
		{"platform", append(slices.Clone(proc), "--platform", "linux/arm64", "img"), "--platform linux/arm64"},
		{"volume elsewhere", slices.Concat(proc, []string{"-v", other + ":/data"}, host),
			"process isolation has no chroot"},
		{"volume in the store", slices.Concat(proc, []string{"-v", imagesDir}, host),
			"a volume cannot be inside the store"},
		{"volume with dot-dot", slices.Concat(proc, []string{"-v", other + "/../" + filepath.Base(other)}, host),
			"cannot hold a .. component"},
		{"read-write volume outside the closed roots", slices.Concat(proc, []string{"-v", other}, host),
			"a read-write volume must be under your home or /Volumes"},
		{"volume holding the store", slices.Concat(proc, []string{"-v", filepath.Dir(storeDir) + ":ro"}, host),
			"which a process instance must not see"},
		{"exec-host without process", append([]string{"run"}, host...), "--exec-host needs --isolation process"},
		{"loopback port without process", []string{"run", "--allow-loopback-port", "8080", "img"},
			"--allow-loopback-port needs --isolation process"},
		{"volume without process", []string{"run", "-v", other, "img"}, "--volume needs --isolation process"},
		{"init without process", []string{"run", "--init", "hull", "img"}, "--init needs --isolation process"},
		{"exec-host-dir", slices.Concat(proc, []string{"--exec-host-dir", "/opt/tools"}, host),
			"--exec-host-dir is Linux only"},
		{"isolation vm", []string{"run", "--isolation", "vm", "img"}, "want microvm or process"},
		{"relative exec-host", append(slices.Clone(proc), "--exec-host", "bin/true"), "give an absolute path"},
		{"exec-host not executable", append(slices.Clone(proc), "--exec-host", notExec), "not an executable regular file"},
		{"bundle", append(slices.Clone(proc), bundle), "a process instance runs an image, not a local bundle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := runHull(t, storeDir, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("hull %s = %v, want an error holding %q", strings.Join(tc.args, " "), err, tc.want)
			}
			if left := instancesLeft(t, storeDir); len(left) != 0 {
				t.Errorf("a refused run left instances %v", left)
			}
			if _, err := os.Stat(filepath.Join(fake, "argv")); err == nil {
				t.Fatal("a refused run started sandbox-exec")
			}
		})
	}
}

// The flags are checked before the pull: a refused run never reaches the
// registry.
func TestProcessRunRefusesBeforeThePull(t *testing.T) {
	storeDir := processStoreDir(t)
	var hits atomic.Int32
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(counting.Close)
	ref := strings.TrimPrefix(counting.URL, "http://") + "/hull/img:latest"
	for _, flags := range [][]string{{"--net", "shared"}, {"--hostname", "box"}, {"--mem", "1024"}} {
		args := slices.Concat([]string{"run", "--isolation", "process"}, flags, []string{ref})
		if err := runHull(t, storeDir, args...); err == nil || !strings.Contains(err.Error(), flags[0]) {
			t.Errorf("hull %s = %v, want a refusal naming %s", strings.Join(args, " "), err, flags[0])
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("refused runs made %d registry requests", n)
	}
}

func TestProcessRunWritesProfileAndRecord(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	// The volumes live under the home the profile closes, since a
	// read-write one is given back only under a closed root.
	home := t.TempDir()
	t.Setenv("HOME", home)
	rw := filepath.Join(home, "work")
	ro := filepath.Join(home, "data")
	for _, d := range []string{rw, ro} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	real := func(p string) string {
		t.Helper()
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	const id = "proc"
	var runErr error
	out := captureVersionStdout(t, func() {
		runErr = runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", id,
			"--exec-host", "/usr/bin/true", "--allow-loopback-port", "8080", "--allow-loopback-port", "8080",
			"-v", rw, "-v", ro+":ro")
	})
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if strings.TrimSpace(out) != id {
		t.Errorf("run printed %q, want the name", out)
	}
	argv := fakeArgv(t, fake)
	envText := fakeCommandEnv(t, fake)

	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if state.ProcessGroup > 0 {
			_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
		}
	})

	instanceDir := real(s.InstanceDir(id))
	storeRoot := real(s.RootDir())
	if !strings.HasPrefix(instanceDir, "/private/") {
		t.Fatalf("instance dir %s is not a real path under /private", instanceDir)
	}
	profile, err := os.ReadFile(processProfilePath(s, id))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(processProfilePath(s, id))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("profile mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	text := string(profile)
	if n := strings.Count(text, `(allow network-outbound (remote ip4 "localhost:8080"))`); n != 1 {
		t.Errorf("profile holds %d localhost:8080 allows, want 1:\n%s", n, text)
	}
	for _, want := range []string{
		`(deny file-read* file-write* (subpath "` + real(home) + `"))`,
		`(deny file-read* file-write* (subpath "` + storeRoot + `"))`,
		`(allow file-read* file-write* (subpath "` + instanceDir + `/home"))`,
		`(allow file-read* file-write* (subpath "` + instanceDir + `/tmp"))`,
		`(allow file-read* file-write* (subpath "` + real(rw) + `"))`,
		`(allow file-read* (subpath "` + real(ro) + `"))`,
		`(allow file-read-metadata (literal "` + storeRoot + `"))`,
		`(allow file-read-metadata (literal "` + instanceDir + `"))`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("profile lacks %s:\n%s", want, text)
		}
	}

	sum, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(sum)
	wantDigest := "sha256:" + hex.EncodeToString(digest[:])
	if state.Isolation != isolation.Process || state.HostBinary != "/usr/bin/true" || state.HostBinaryDigest != wantDigest {
		t.Errorf("record isolation %q, host binary %q %q; want process, /usr/bin/true %s",
			state.Isolation, state.HostBinary, state.HostBinaryDigest, wantDigest)
	}
	if state.LoopbackAddr != "127.0.0.1" {
		t.Errorf("loopbackAddr = %q, want 127.0.0.1", state.LoopbackAddr)
	}
	if !slices.Equal(state.LoopbackPorts, []int{8080}) {
		t.Errorf("loopbackPorts = %v, want [8080]", state.LoopbackPorts)
	}
	if want := []string{real(rw), real(ro) + ":ro"}; !slices.Equal(state.Volumes, want) {
		t.Errorf("volumes = %v, want %v", state.Volumes, want)
	}
	if state.Status != "running" || state.PID <= 0 || state.ProcessStart == "" || state.ProcessGroup != state.PID {
		t.Errorf("record status %q pid %d start %q group %d", state.Status, state.PID, state.ProcessStart, state.ProcessGroup)
	}
	if start, err := hostproc.StartTime(state.PID); err != nil || start != state.ProcessStart {
		t.Errorf("recorded start %q, the process has %q (%v)", state.ProcessStart, start, err)
	}
	if len(state.CmdLine) < 3 || state.CmdLine[0] != sandboxExecPath || state.CmdLine[1] != "-f" ||
		state.CmdLine[2] != processProfilePath(s, id) {
		t.Errorf("cmdLine = %v", state.CmdLine)
	}
	if !slices.Equal(argv, state.CmdLine[1:]) {
		t.Errorf("sandbox-exec ran with %v, the record says %v", argv, state.CmdLine[1:])
	}
	// The binary runs in place, by its real path, so what it loads from
	// beside itself is found; the record keeps its digest.
	if last := argv[len(argv)-1]; last != real("/usr/bin/true") {
		t.Errorf("the command is %q, want %s", last, real("/usr/bin/true"))
	}
	if _, err := os.Stat(filepath.Join(instanceDir, "bin")); err == nil {
		t.Errorf("the run made a copy of the binary in %s/bin", instanceDir)
	}
	env := strings.Split(envText, "\n")
	for _, want := range []string{"HOME=" + instanceDir + "/home", "TMPDIR=" + instanceDir + "/tmp"} {
		if !slices.Contains(env, want) {
			t.Errorf("environment lacks %s:\n%s", want, envText)
		}
	}

	var inspectErr error
	inspected := captureVersionStdout(t, func() { inspectErr = runHull(t, storeDir, "inspect", id) })
	if inspectErr != nil {
		t.Fatalf("inspect: %v", inspectErr)
	}
	var rec struct {
		Boundary isolation.Boundary `json:"boundary"`
		Source   inspectSource      `json:"source"`
	}
	if err := json.Unmarshal([]byte(inspected), &rec); err != nil {
		t.Fatalf("inspect printed no JSON: %v\n%s", err, inspected)
	}
	if !rec.Boundary.SharedKernel || rec.Source.Type != "host" || rec.Source.Path != "/usr/bin/true" ||
		"sha256:"+rec.Source.SHA256 != wantDigest {
		t.Errorf("inspect = %+v", rec)
	}

	row := psRow(t, s, id)
	if !strings.Contains(row, "running") || !strings.HasSuffix(strings.TrimSpace(row), isolation.Process) {
		t.Errorf("ps row = %q, want running and process", row)
	}
}

// TestProcessPolicyOpensTheHostBinaryDirectory holds that a --exec-host binary
// under a closed root can be read, and that only its directory comes back.
func TestProcessPolicyOpensTheHostBinaryDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "go", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(filepath.Join(home, "store"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.InstanceDir("hb"), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(s.InstanceDir("hb"), "tmp")
	p, err := processPolicy(s, "hb", "", "", filepath.Join(bin, "tool"), "", s.InstanceDir("hb"), tmp, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{bin}; !slices.Equal(p.Readable, want) {
		t.Errorf("Readable = %v, want %v", p.Readable, want)
	}
	p, err = processPolicy(s, "hb", "", "", "/usr/bin/true", "", s.InstanceDir("hb"), tmp, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Readable) != 0 {
		t.Errorf("Readable = %v for a binary outside the closed roots, want none", p.Readable)
	}

	// A binary whose directory is a closed root, or holds one, would open
	// it with its directory, as a volume would: the home itself, and the
	// directory that holds the store, are refused, in any case.
	realHome, err := realPathUnder(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, binary := range []string{
		filepath.Join(realHome, "tool"),
		filepath.Join(strings.ToUpper(realHome), "tool"),
	} {
		_, err := processPolicy(s, "hb", "", "", binary, "", s.InstanceDir("hb"), tmp, nil, nil, 0)
		if err == nil || !strings.Contains(err.Error(), "which a process instance must not see") {
			t.Errorf("--exec-host %s: err = %v, want a refusal", binary, err)
		}
	}
}

// The --exec-host binary runs in place, so the instance must not be able to
// write it or any directory above it: one in the store, which holds its own
// home and tmp and the other instances, or in a read-write volume, is
// refused, in any case; one in a read-only volume runs.
func TestProcessPolicyRefusesAHostBinaryTheInstanceCanWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome, err := realPathUnder(home)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(filepath.Join(realHome, "store"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"hb", "other"} {
		if err := os.MkdirAll(processHomeDir(s, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	inst, err := realPathUnder(s.InstanceDir("hb"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := realPathUnder(processHomeDir(s, "other"))
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(realHome, "work")
	if err := os.MkdirAll(filepath.Join(work, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	policy := func(binary string, volumes ...processVolume) error {
		_, err := processPolicy(s, "hb", "", "", binary, "", filepath.Join(inst, "home"), filepath.Join(inst, "tmp"), volumes, nil, 0)
		return err
	}
	for _, binary := range []string{
		filepath.Join(inst, "home", "tool"),
		filepath.Join(inst, "tmp", "tool"),
		filepath.Join(other, "tool"),
		filepath.Join(strings.ToUpper(other), "tool"),
	} {
		if err := policy(binary); err == nil || !strings.Contains(err.Error(), "the binary is inside the store") {
			t.Errorf("--exec-host %s: err = %v, want the store refused", binary, err)
		}
	}
	for _, binary := range []string{
		filepath.Join(work, "tool"),
		filepath.Join(work, "bin", "tool"),
		filepath.Join(strings.ToUpper(work), "bin", "tool"),
	} {
		err := policy(binary, processVolume{path: work})
		if err == nil || !strings.Contains(err.Error(), "inside the read-write volume "+work) {
			t.Errorf("--exec-host %s with -v %s: err = %v, want the volume refused", binary, work, err)
		}
	}
	if err := policy(filepath.Join(work, "bin", "tool"), processVolume{path: work, ro: true}); err != nil {
		t.Errorf("--exec-host in a read-only volume: %v", err)
	}
	// A writable volume beside the binary, or below its directory, cannot
	// rename or replace it: writes to the directory itself stay denied.
	if err := policy(filepath.Join(work, "tool"), processVolume{path: filepath.Join(work, "bin")}); err != nil {
		t.Errorf("--exec-host beside a read-write volume: %v", err)
	}
}

// The home the profile closes is the account's, from the user database, as
// well as $HOME: a run with HOME pointed elsewhere still cannot read it.
func TestProcessPolicyClosesTheAccountHome(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no account home: %v", err)
	}
	account, err := realPathUnder(u.HomeDir)
	if err != nil {
		t.Skipf("account home %s: %v", u.HomeDir, err)
	}
	fake := t.TempDir()
	t.Setenv("HOME", fake)
	fakeReal, err := realPathUnder(fake)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(filepath.Join(fake, "store"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.InstanceDir("acct"), 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := processPolicy(s, "acct", "", "", "", "", s.InstanceDir("acct"), filepath.Join(s.InstanceDir("acct"), "tmp"), nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{account, fakeReal} {
		if !slices.Contains(p.Private, want) {
			t.Errorf("Private = %v, want it to hold %s", p.Private, want)
		}
	}
}

// A volume spelled in another case than the store or a closed root is the
// same directory on the default APFS volume, and is refused as that one is.
func TestProcessPolicyComparesVolumesIgnoringCase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome, err := realPathUnder(home)
	if err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(realHome, "Store")
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.InstanceDir("case"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := realVolume(storeDir, strings.ToLower(storeDir)); err == nil {
		if isCaseSensitive(t, realHome) {
			t.Skip("the volume is case-sensitive")
		}
		t.Errorf("-v %s: accepted a volume that is the store in another case", strings.ToLower(storeDir))
	}
	// realVolume returns the case the volume stores, so the profile's rule
	// matches the path the kernel resolves.
	work := filepath.Join(realHome, "Work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, _, err := realVolume(storeDir, strings.ToLower(work)); err == nil && got != work {
		t.Errorf("realVolume(%s) = %s, want the stored case %s", strings.ToLower(work), got, work)
	}
	tmp := filepath.Join(s.InstanceDir("case"), "tmp")
	_, err = processPolicy(s, "case", "", "", "", "", s.InstanceDir("case"), tmp,
		[]processVolume{{path: strings.ToUpper(filepath.Dir(s.InstanceDir("case")))}}, nil, 0)
	if err == nil || !strings.Contains(err.Error(), "which a process instance must not see") {
		t.Errorf("a volume that is the instances directory in upper case: err = %v, want a refusal", err)
	}
}

// isCaseSensitive reports whether the volume dir is on tells names apart by
// case.
func isCaseSensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(probe) }()
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err != nil
}

// The creating record says process while the pull runs, so a reader that
// dispatches on it never takes the instance for a microVM.
func TestProcessRunCreatingRecordSaysProcess(t *testing.T) {
	storeDir := processStoreDir(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "intentional pull failure", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dockerConfig)

	done := make(chan error, 1)
	go func() {
		done <- runHull(t, storeDir, "run", "--isolation", "process", "--name", "pulling",
			strings.TrimPrefix(srv.URL, "http://")+"/hull/img:latest")
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("run ended before the pull: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("run never reached the registry")
	}
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance("pulling")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != store.StatusCreating || state.Isolation != isolation.Process {
		t.Errorf("record during the pull: status %q isolation %q", state.Status, state.Isolation)
	}
	unblock()
	if err := <-done; err == nil {
		t.Error("run against a failing registry succeeded")
	}
	if left := instancesLeft(t, storeDir); len(left) != 0 {
		t.Errorf("a failed pull left instances %v", left)
	}
}

func TestProcessRunRefusesALinuxOnlyImage(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	ref := serveProcessImages(t, true,
		processTestImage{OS: "linux", Arch: "arm64", Files: map[string]string{"/bin/app": "x"}},
		processTestImage{OS: "linux", Arch: "amd64", Files: map[string]string{"/bin/app": "y"}},
	)
	err := runHull(t, storeDir, "run", "--isolation", "process", "--name", "linux", ref)
	if err == nil {
		t.Fatal("a linux-only index ran as a process")
	}
	for _, want := range []string{"linux/arm64", "darwin/" + runtime.GOARCH} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(fake, "argv")); err == nil {
		t.Error("sandbox-exec ran for a linux-only image")
	}
	if left := instancesLeft(t, storeDir); len(left) != 0 {
		t.Errorf("the refused run left instances %v", left)
	}
}

func TestProcessRunRefusesAForeignSingleArchImage(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	ref := serveProcessImages(t, false,
		processTestImage{OS: "linux", Arch: "arm64", Files: map[string]string{"/bin/app": "x"},
			Config: v1.Config{Cmd: []string{"/bin/app"}}},
	)
	err := runHull(t, storeDir, "run", "--isolation", "process", "--name", "foreign", ref)
	want := "image is linux/arm64, not darwin/" + runtime.GOARCH + "; a process instance runs only an image built for this Mac"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("run = %v, want %q", err, want)
	}
	if _, err := os.Stat(filepath.Join(fake, "argv")); err == nil {
		t.Error("sandbox-exec ran for a linux image")
	}
}

// An image built for this Mac runs from the store's copy: the entrypoint is
// mapped under the rootfs, the run's arguments replace cmd, and the image's
// PATH is mapped too.
func TestProcessRunMapsTheImage(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	ref := serveProcessImages(t, false, processTestImage{
		OS: "darwin", Arch: runtime.GOARCH,
		Files: map[string]string{"/bin/app": "#!/bin/sh\n", "/srv/keep": ""},
		Config: v1.Config{
			Entrypoint: []string{"/bin/app"}, Cmd: []string{"default"},
			Env: []string{"PATH=/bin:/usr/bin"}, WorkingDir: "/srv",
		},
	})
	const id = "img"
	captureVersionStdout(t, func() {
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", id, ref, "given"); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	argv := fakeArgv(t, fake)
	envText := fakeCommandEnv(t, fake)
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL) })
	// The image is reached through the instance's link to it: the store's
	// own path holds the digest's ':', which PATH cannot carry.
	rootfs, err := processImageRoot(s, id)
	if err != nil {
		t.Fatal(err)
	}
	storeRootfs, err := filepath.EvalSymlinks(s.ImageRootfsDir(state.ImageDigest))
	if err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(rootfs); err != nil || target != storeRootfs {
		t.Errorf("%s links to %q, %v; want the store's rootfs", rootfs, target, err)
	}
	if strings.Contains(rootfs, ":") {
		t.Errorf("the image root %s holds a ':', which splits PATH", rootfs)
	}
	if profile, err := os.ReadFile(processProfilePath(s, id)); err != nil ||
		!strings.Contains(string(profile), `(allow file-read* (subpath "`+rootfs+`"))`) {
		t.Errorf("the profile does not allow the image link %s back: %v\n%s", rootfs, err, profile)
	}
	// The fake's argv starts at -f, so the cwd is its seventh entry. hull's
	// init may stand between the cwd and the command.
	if n := len(argv); n < 9 || argv[6] != rootfs+"/srv" || argv[n-2] != rootfs+"/bin/app" || argv[n-1] != "given" {
		t.Errorf("argv = %v, want cwd %s/srv and the command %s/bin/app given", argv, rootfs, rootfs)
	}
	if !strings.Contains(envText, "PATH="+rootfs+"/bin:"+rootfs+"/usr/bin") {
		t.Errorf("PATH not mapped under %s:\n%s", rootfs, envText)
	}
	if state.ImageDigest == "" || state.HostBinary != "" {
		t.Errorf("record image %q host %q", state.ImageDigest, state.HostBinary)
	}
}

// sandbox-exec runs before the profile applies, so it starts with hull's
// four variables and nothing of the workload's: a variable libmalloc honours
// there, as MallocStackLogging, stays out of it. The command gets the whole
// environment inside the sandbox, a loader variable included.
func TestProcessRunEnvReachesOnlyTheCommand(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	const id = "envsplit"
	captureVersionStdout(t, func() {
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", id,
			"--env", "MallocStackLogging=1", "--env", "DYLD_PRINT_LIBRARIES=1", "--env", "QUOTED=a'b c",
			"--exec-host", "/usr/bin/true"); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	launcher := envMap(strings.Split(strings.TrimSpace(waitForFile(t, filepath.Join(fake, "env"))), "\n"))
	command := envScriptValues(t, waitForFile(t, filepath.Join(fake, "envfile")))
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL) })
	// The stand-in is a shell script: its shell adds PWD, SHLVL and _.
	for k := range launcher {
		switch k {
		case "PATH", "HOME", "TMPDIR", "LANG", "PWD", "SHLVL", "OLDPWD", "_":
		default:
			t.Errorf("%s reached sandbox-exec", k)
		}
	}
	if launcher["PATH"] != sandboxLauncherPath || launcher["LANG"] != "en_US.UTF-8" {
		t.Errorf("launcher environment %v; want hull's PATH and LANG", launcher)
	}
	for k, v := range map[string]string{
		"MallocStackLogging": "1", "DYLD_PRINT_LIBRARIES": "1", "QUOTED": "a'b c",
	} {
		if command[k] != v {
			t.Errorf("the command's %s = %q, want %q", k, command[k], v)
		}
	}
	// What tells the instance's processes from others is its sandbox, not a
	// variable: the marker is there and the profile lets it be read.
	for _, k := range []string{"HULL_INSTANCE_TOKEN", "HULL_EXEC_TOKEN"} {
		if _, ok := command[k]; ok {
			t.Errorf("the command was given %s", k)
		}
	}
	mark := processMark(s, state)
	if mark.Allowed == "" {
		t.Fatalf("record token %q gives no mark", state.ProcessToken)
	}
	profile, err := os.ReadFile(processProfilePath(s, id))
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(mark.Allowed); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("marker %s: %v", mark.Allowed, err)
	}
	if !strings.Contains(string(profile), `(allow file-read-data file-read-metadata (literal "`+mark.Allowed+`"))`) {
		t.Errorf("the profile does not allow the marker %s", mark.Allowed)
	}
}

// A foreground run canceled by a signal stops the whole tree, not only the
// process it started.
func TestProcessRunForegroundCancelStopsTheTree(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, `/bin/sleep 300 & echo $! > "$out/child"; wait`)
	t.Setenv("DO_NOT_TRACK", "1")
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- newApp().Run(ctx, []string{"hull", "--store-dir", storeDir, "run", "--isolation", "process",
			"--name", "fg", "--exec-host", "/usr/bin/true"})
	}()
	child, err := strconv.Atoi(strings.TrimSpace(waitForFile(t, filepath.Join(fake, "child"))))
	if err != nil {
		t.Fatal(err)
	}
	childStart, err := hostproc.StartTime(child)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return after the cancel")
	}
	deadline := time.Now().Add(5 * time.Second)
	for hostproc.Alive(child, childStart) {
		if time.Now().After(deadline) {
			t.Fatal("the child of the instance's process survived the cancel")
		}
		time.Sleep(20 * time.Millisecond)
	}
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance("fg")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "stopped" || state.PID != 0 || state.ExitedAt.IsZero() {
		t.Errorf("record after the cancel: status %q pid %d exitedAt %v", state.Status, state.PID, state.ExitedAt)
	}
}

// The process of a foreground run ends and leaves a child behind that
// ignores SIGINT, as a non-interactive shell's background job does after a
// Ctrl-C ends the shell. The child goes with the run: the record names the
// group while the run lasts, and nothing of the instance is left after.
func TestProcessRunForegroundTakesWhatTheProcessLeft(t *testing.T) {
	requireSandboxExec(t)
	storeDir := processStoreDir(t)
	err := runHull(t, storeDir, "run", "--isolation", "process", "--name", "fgkid",
		"--exec-host", "/bin/sh", "--", "-c", `trap "" INT; sleep 300 & echo "$!" > "$HOME/kid"; exit 0`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(processHomeDir(s, "fgkid"), "kid"))
	if err != nil {
		t.Fatal(err)
	}
	kid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(kid, syscall.SIGKILL) })
	if table, err := hostproc.Table(); err == nil {
		if e, ok := table[kid]; ok && e.PPID == 1 {
			t.Errorf("the child %d the process left outlived the run: %+v", kid, e)
		}
	}
	state, err := s.GetInstance("fgkid")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "stopped" || state.ProcessGroup != 0 {
		t.Errorf("record: status %q group %d; want stopped with the group gone", state.Status, state.ProcessGroup)
	}
	if alive, err := instanceAlive(s, state); err != nil || alive {
		t.Errorf("instanceAlive after the run = %v, %v; want false", alive, err)
	}
}

// A signal that reaches hull during a foreground process run was sent to
// hull, by a supervisor or timeout(1): SIGINT and SIGQUIT end the run, as
// SIGTERM does, and do not wait for the process to act on them.
func TestForegroundProcessSignalsEndTheRun(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM} {
		ctx, stop := notifyForegroundProcessSignals(context.Background())
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Errorf("%v to hull did not end the run", sig)
		}
		stop()
	}
}

func TestProcessRunForegroundRecordsExitCode(t *testing.T) {
	requireSandboxExec(t)
	storeDir := processStoreDir(t)
	err := runHull(t, storeDir, "run", "--isolation", "process", "--name", "fg",
		"--exec-host", "/bin/sh", "--", "-c", "exit 7")
	if err == nil || !strings.Contains(err.Error(), "exited with status 7") {
		t.Fatalf("run = %v, want exit status 7", err)
	}
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance("fg")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "stopped" || state.PID != 0 || state.ExitCode == nil || *state.ExitCode != 7 || state.ExitedAt.IsZero() {
		t.Errorf("record: status %q pid %d exitCode %v exitedAt %v", state.Status, state.PID, state.ExitCode, state.ExitedAt)
	}

	if err := runHull(t, storeDir, "run", "--isolation", "process", "--name", "ok",
		"--exec-host", "/bin/sh", "--", "-c", "exit 0"); err != nil {
		t.Errorf("a run that exits 0: %v", err)
	}
}

func TestProcessRunDetachedLogsOutput(t *testing.T) {
	requireSandboxExec(t)
	storeDir := processStoreDir(t)
	const id = "bg"
	captureVersionStdout(t, func() {
		if err := runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", id,
			"--exec-host", "/bin/sh", "--", "-c", `echo "hello from $HOME"`); err != nil {
			t.Errorf("run: %v", err)
		}
	})
	s, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.GetInstance(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if state.ProcessGroup > 0 {
			_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
		}
	})
	home, err := filepath.EvalSymlinks(processHomeDir(s, id))
	if err != nil {
		t.Fatal(err)
	}
	want := "hello from " + home + "\n"
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(state.LogFile)
		if string(data) == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want %q", data, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var logged bytes.Buffer
	if err := logsInstance(s, id, &logged, false, -1); err != nil || logged.String() != want {
		t.Errorf("hull logs = %q, %v; want %q", logged.String(), err, want)
	}
	fi, err := os.Stat(state.LogFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v, %v; want 0600", fi.Mode().Perm(), err)
	}
}

// The run's start and end events carry backend "process", read off the wire.
func TestProcessRunTelemetryCarriesBackendProcess(t *testing.T) {
	requireSandboxExec(t)
	storeDir := processStoreDir(t)

	var mu sync.Mutex
	got := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e map[string]any
		if json.NewDecoder(r.Body).Decode(&e) == nil {
			if name, _ := e["event"].(string); name != "" {
				mu.Lock()
				got[name] = e
				mu.Unlock()
			}
		}
	}))
	defer srv.Close()

	t.Setenv(telemetry.EnvDisabled, "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv(telemetry.EnvSuppress, "")
	t.Setenv(telemetry.EnvEndpoint, srv.URL)
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })
	os.Args = []string{"hull", "--store-dir", storeDir, "--unattended", "run", "--isolation", "process",
		"--name", "tele", "--exec-host", "/bin/sh", "--", "-c", "exit 0"}
	if err := newApp().Run(context.Background(), os.Args); err != nil {
		t.Fatalf("run: %v", err)
	}
	telemetryClient.Flush(5 * time.Second)

	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"start", "end"} {
		e, ok := got[name]
		if !ok {
			t.Errorf("no %q event reached the endpoint; got %v", name, got)
			continue
		}
		if e["backend"] != "process" {
			t.Errorf("%s event backend = %v, want process", name, e["backend"])
		}
	}
}

// A stop that marked the record before the run took the start lock wins: the
// run starts nothing. And an --exec-host binary that changed since the run
// read its digest is not started.
func TestStartInstanceProcessChecksFirst(t *testing.T) {
	s := storeWithInstance(t, "early", &store.InstanceState{
		ID: "early", Isolation: isolation.Process, Status: "stopped", StoppedByUser: true,
	})
	c := exec.Command("/bin/sleep", "30")
	state := &store.InstanceState{ID: "early", Isolation: isolation.Process}
	err := startInstanceProcess(context.Background(), s, state, c, c.Args)
	if err == nil || !strings.Contains(err.Error(), "stopped before its process started") || c.Process != nil {
		t.Errorf("start after a stop: %v, process %v; want a refusal and nothing started", err, c.Process)
	}

	s = storeWithInstance(t, "swapped", &store.InstanceState{ID: "swapped", Isolation: isolation.Process})
	c = exec.Command("/bin/sleep", "30")
	state = &store.InstanceState{ID: "swapped", Isolation: isolation.Process, HostBinary: "/bin/sleep",
		HostBinaryDigest: "sha256:" + strings.Repeat("0", 64)}
	err = startInstanceProcess(context.Background(), s, state, c, c.Args)
	if err == nil || !strings.Contains(err.Error(), "changed since the run recorded it") || c.Process != nil {
		t.Errorf("start of a changed binary: %v, process %v; want a refusal and nothing started", err, c.Process)
	}
}

// stubInitExecutable points initExecutable at an empty executable file in
// dir, or in a fresh temporary directory when dir is "", and returns the
// file's real path.
func stubInitExecutable(t *testing.T, dir string) string {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	exe := filepath.Join(dir, "hull")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := initExecutable
	initExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { initExecutable = prev })
	real, err := realPathUnder(exe)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// refuseJoin fails the test when a run joins a gateway.
func refuseJoin(t *testing.T) {
	t.Helper()
	prev := joinProxyMember
	joinProxyMember = func(sock, name string) (net.Conn, string, error) {
		t.Errorf("the run joined the gateway at %s as %s", sock, name)
		return nil, "", errors.New("refuseJoin")
	}
	t.Cleanup(func() { joinProxyMember = prev })
}

// captureStderr returns what fn wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	fn()
	os.Stderr = saved
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

// wantRefusedRun runs hull with args against storeDir and fails the test
// unless the run is refused with an error holding want, leaves no instance
// and starts no sandbox-exec (the fake one in fake).
func wantRefusedRun(t *testing.T, storeDir, fake, want string, args ...string) {
	t.Helper()
	err := runHull(t, storeDir, args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("hull %s = %v, want an error holding %q", strings.Join(args, " "), err, want)
	}
	if left := instancesLeft(t, storeDir); len(left) != 0 {
		t.Errorf("a refused run left instances %v", left)
	}
	if _, err := os.Stat(filepath.Join(fake, "argv")); err == nil {
		t.Error("a refused run started sandbox-exec")
	}
}

func TestRunProcessGatewaySockWithoutCidr(t *testing.T) {
	t.Run("reaches the join", func(t *testing.T) {
		storeDir := processStoreDir(t)
		fake := fakeSandboxExec(t, "")
		stubInitExecutable(t, "")
		var gotSock, gotName string
		prev := joinProxyMember
		joinProxyMember = func(sock, name string) (net.Conn, string, error) {
			gotSock, gotName = sock, name
			return nil, "", errors.New("stub join reached")
		}
		t.Cleanup(func() { joinProxyMember = prev })

		wantRefusedRun(t, storeDir, fake, "stub join reached", "run", "--isolation", "process",
			"--gateway-sock", "gw.sock", "--name", "gwproc", "--exec-host", "/usr/bin/true")
		if !filepath.IsAbs(gotSock) || filepath.Base(gotSock) != "gw.sock" || gotName != "gwproc" {
			t.Errorf("joined %q as %q, want an absolute gw.sock as gwproc", gotSock, gotName)
		}
	})

	t.Run("holds the member", func(t *testing.T) {
		storeDir := processStoreDir(t)
		fake := fakeSandboxExec(t, "")
		initBin := stubInitExecutable(t, "")
		vn := proxyTestNetwork(t)
		sock := proxyTestControlSocket(t, vn)
		const id = "gwheld"

		var runErr error
		captureVersionStdout(t, func() {
			runErr = runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", id,
				"--gateway-sock", sock, "--exec-host", "/usr/bin/true")
		})
		if runErr != nil {
			t.Fatalf("run: %v", runErr)
		}
		argv := fakeArgv(t, fake)
		env := strings.Split(fakeCommandEnv(t, fake), "\n")
		s, err := store.New(storeDir)
		if err != nil {
			t.Fatal(err)
		}
		state, err := s.GetInstance(id)
		if err != nil {
			t.Fatal(err)
		}
		killed := false
		kill := func() {
			if !killed {
				killed = true
				_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
				reap(state.PID, 5*time.Second)
			}
		}
		t.Cleanup(kill)

		members := awaitProxyMembers(t, vn, id, 1, 5*time.Second)
		if state.GatewaySocket != sock || state.ProxyAddr == "" || state.ProxyAddr != members[0].Addr ||
			state.Init != initHull {
			t.Errorf("record gatewaySocket %q proxyAddr %q init %q; want %s, the member's %s, hull",
				state.GatewaySocket, state.ProxyAddr, state.Init, sock, members[0].Addr)
		}
		if len(state.LoopbackPorts) != 0 {
			t.Errorf("loopbackPorts = %v; the proxy port belongs to the profile alone", state.LoopbackPorts)
		}
		wantTail := []string{initBin, "__init", "--hold-fd", "4", "--stop-sandbox", "--", realOf(t, "/usr/bin/true")}
		if len(argv) < len(wantTail) || !slices.Equal(argv[len(argv)-len(wantTail):], wantTail) {
			t.Errorf("argv = %q, want it to end with %q", argv, wantTail)
		}
		for _, want := range []string{
			"HTTP_PROXY=http://" + state.ProxyAddr, "https_proxy=http://" + state.ProxyAddr,
			"NO_PROXY=127.0.0.1,localhost",
		} {
			if !slices.Contains(env, want) {
				t.Errorf("environment lacks %s:\n%s", want, strings.Join(env, "\n"))
			}
		}
		ap, err := netip.ParseAddrPort(state.ProxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := os.ReadFile(processProfilePath(s, id))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			fmt.Sprintf(`(allow network-outbound (remote ip4 "localhost:%d"))`, ap.Port()),
			`(allow file-read* process-exec (literal "` + initBin + `"))`,
		} {
			if !strings.Contains(string(profile), want) {
				t.Errorf("profile lacks %s:\n%s", want, profile)
			}
		}

		// The process holds the only copy of the connection, so the member
		// goes with it.
		kill()
		awaitProxyMembers(t, vn, id, 0, 5*time.Second)
	})
}

func TestRunMicroVMGatewaySockNeedsCidr(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	refuseJoin(t)
	wantRefusedRun(t, storeDir, fake, "--gateway-sock and --gateway-cidr must be used together",
		"run", "--net", "shared", "--gateway-sock", "/tmp/gw.sock", "img")
	wantRefusedRun(t, storeDir, fake, "--net none cannot be combined with --gateway-sock",
		"run", "--gateway-sock", "/tmp/gw.sock", "--gateway-cidr", "10.87.0.10/24", "img")
}

func TestProcessRunGatewayCidrRefused(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	refuseJoin(t)
	const want = "--gateway-cidr: a process instance on macOS joins the gateway as a proxy member " +
		"and has no address on its subnet"
	proc := []string{"run", "--isolation", "process", "--exec-host", "/usr/bin/true"}
	wantRefusedRun(t, storeDir, fake, want,
		slices.Concat(proc, []string{"--gateway-sock", "/tmp/gw.sock", "--gateway-cidr", "10.87.0.10/24"})...)
	wantRefusedRun(t, storeDir, fake, want, slices.Concat(proc, []string{"--gateway-cidr", "10.87.0.10/24"})...)
}

func TestProcessRunInitUrunitRefused(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	proc := []string{"run", "--isolation", "process", "--exec-host", "/usr/bin/true"}
	wantRefusedRun(t, storeDir, fake, "--init urunit: urunit is the init of Linux images",
		slices.Concat(proc, []string{"--init", "urunit"})...)
	wantRefusedRun(t, storeDir, fake, `invalid --init "tini", expected auto, urunit, hull or none`,
		slices.Concat(proc, []string{"--init", "tini"})...)
}

func TestProcessRunInitNoneWithGatewayRefused(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	refuseJoin(t)
	wantRefusedRun(t, storeDir, fake, "--init none cannot be combined with --gateway-sock",
		"run", "--isolation", "process", "--init", "none", "--gateway-sock", "/tmp/gw.sock",
		"--exec-host", "/usr/bin/true")
}

func TestProcessInitResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s, err := store.New(processStoreDir(t))
	if err != nil {
		t.Fatal(err)
	}
	realHome := realOf(t, home)
	if err := os.Mkdir(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}

	type call struct {
		mode                string
		hasCommand, gateway bool
	}
	type outcome struct {
		init   bool   // hull's init runs
		err    string // the error holds this, when set
		notice bool   // a notice reaches stderr
	}
	for _, where := range []struct {
		name  string
		dir   string
		cases map[call]outcome
	}{
		{"outside the closed roots", "", map[call]outcome{
			{initAuto, true, false}:  {init: true},
			{initAuto, false, false}: {init: true},
			{initAuto, true, true}:   {init: true},
			{initHull, false, true}:  {init: true},
			{initNone, true, false}:  {},
			{initNone, false, false}: {err: "only hull's init runs without one"},
			{initNone, true, true}:   {err: "--init none cannot be combined with --gateway-sock"},
		}},
		{"under the home", filepath.Join(home, "bin"), map[call]outcome{
			{initAuto, true, false}:  {notice: true},
			{initAuto, false, false}: {err: "the run has no command, so it needs hull's init"},
			{initAuto, true, true}:   {err: "--gateway-sock needs hull's init"},
			{initHull, true, false}:  {err: "--init hull: hull's binary"},
			{initNone, true, false}:  {},
		}},
	} {
		t.Run(where.name, func(t *testing.T) {
			exe := stubInitExecutable(t, where.dir)
			for c, want := range where.cases {
				var got string
				var err error
				stderr := captureStderr(t, func() { got, err = resolveProcessInit(s, c.mode, c.hasCommand, c.gateway) })
				switch {
				case want.err != "":
					if err == nil || !strings.Contains(err.Error(), want.err) {
						t.Errorf("%+v: %q, %v; want an error holding %q", c, got, err, want.err)
						continue
					}
					// A refusal for a closed root names the root and where
					// hull can go instead.
					if c.mode != initNone && (!strings.Contains(err.Error(), realHome) ||
						!strings.Contains(err.Error(), "/usr/local/bin") || !strings.Contains(err.Error(), "Homebrew")) {
						t.Errorf("%+v: %v; want it to name %s, /usr/local/bin and Homebrew", c, err, realHome)
					}
					if c.mode == initHull && !strings.Contains(err.Error(), "--init none") {
						t.Errorf("%+v: %v; want it to suggest --init none", c, err)
					}
				case err != nil:
					t.Errorf("%+v: %v", c, err)
				case want.init && got != exe:
					t.Errorf("%+v: init %q, want %s", c, got, exe)
				case !want.init && got != "":
					t.Errorf("%+v: init %q, want none", c, got)
				}
				if n := strings.Count(stderr, "runs without hull's init"); (n == 1) != want.notice || n > 1 {
					t.Errorf("%+v: stderr %q, want a notice: %v", c, stderr, want.notice)
				}
			}
		})
	}

	// A run with hull under the home and no --init: an image with a command
	// runs without the init after one notice, and one with no command is
	// refused with the closed-root message.
	t.Run("run under the home", func(t *testing.T) {
		storeDir := processStoreDir(t)
		fake := fakeSandboxExec(t, "")
		stubInitExecutable(t, filepath.Join(home, "bin"))
		withCmd := serveProcessImages(t, false, processTestImage{
			OS: "darwin", Arch: runtime.GOARCH,
			Files:  map[string]string{"/bin/app": "#!/bin/sh\n"},
			Config: v1.Config{Cmd: []string{"/bin/app"}},
		})
		var runErr error
		stderr := captureStderr(t, func() {
			captureVersionStdout(t, func() {
				runErr = runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "cmd", withCmd)
			})
		})
		if runErr != nil {
			t.Fatalf("run: %v", runErr)
		}
		argv := fakeArgv(t, fake)
		s, err := store.New(storeDir)
		if err != nil {
			t.Fatal(err)
		}
		state, err := s.GetInstance("cmd")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-state.ProcessGroup, syscall.SIGKILL)
			reap(state.PID, 5*time.Second)
		})
		if n := strings.Count(stderr, "runs without hull's init"); n != 1 {
			t.Errorf("stderr holds %d notices, want 1:\n%s", n, stderr)
		}
		if slices.Contains(argv, "__init") || state.Init != initNone {
			t.Errorf("argv %q, record init %q; want the command alone", argv, state.Init)
		}

		noCmd := serveProcessImages(t, false, processTestImage{
			OS: "darwin", Arch: runtime.GOARCH, Files: map[string]string{"/bin/app": "#!/bin/sh\n"},
		})
		err = runHull(t, storeDir, "run", "--isolation", "process", "--detach", "--name", "nocmd", noCmd)
		if err == nil || !strings.Contains(err.Error(), "which a process instance's sandbox closes") ||
			!strings.Contains(err.Error(), realHome) {
			t.Errorf("a no-command run under the home: %v, want the closed-root refusal", err)
		}
		if _, err := s.GetInstance("nocmd"); err == nil {
			t.Error("the refused run left its instance")
		}
	})
}
