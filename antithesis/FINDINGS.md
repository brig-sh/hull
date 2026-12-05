# Findings

Defects the Antithesis workloads found in hull, with how each was confirmed.
Each finding has a fix PR with a regression test: #190 (3, 6 and 7), #191
(1), #192 (2), #193 (4), and #194 (5) with #196 to follow it.
Each entry says which platform it was reproduced on. The workloads run hull's
Linux build, but the store and unpack code below has no build tag, so it is
the code macOS runs too.

## 1. An unprivileged hull cannot remove an image that holds a read-only directory

**Status:** confirmed on macOS (native `go test`) and on Linux (store workload,
local loop). Fix: #191.

`pkg/store` removes image trees with `os.RemoveAll`: `DeleteImage`
(`pkg/store/image.go:77`), the sweep (`RemoveStagingDir`, `image.go:253`) and
the cleanup of a displaced image after a re-pull (`image.go:155`, error
ignored). Unlinking an entry needs write permission on its parent directory,
even for the owner. A rootfs that holds a directory without owner write
permission, such as mode `0555`, cannot be removed by a non-root user.

hull unpacks images with the image's directory modes (`applyDirModes`,
`pkg/ociclient/unpack.go:793`), so any image with a `0555` directory that has
entries in it is affected. Fedora and RHEL-family images ship `/usr/bin`,
`/usr/lib` and `/usr/sbin` as `dr-xr-xr-x` (not checked against a pulled image
in this work).

What goes wrong:

- `hull rmi`: `DeleteImage` renames the image aside, then fails. The image is
  gone from the cache, but its `<digest>.old-<pid>-<unique>` directory stays.
- Every later sweep, at the start of every pull and in prune, fails on that
  directory with `permission denied` and leaves it. The space is never
  reclaimed.
- A re-pull of such an image leaks the displaced copy silently.
- An interrupted pull of such an image leaves a staging directory no sweep
  can remove.

Reproduction, in `pkg/store`:

```go
func TestDeleteReadOnlyDir(t *testing.T) {
	root := t.TempDir()
	s, _ := store.New(root)
	d := "sha256:" + strings.Repeat("a", 64)
	dir := s.ImageDir(d)
	os.MkdirAll(filepath.Join(dir, "rootfs", "usr", "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "rootfs", "usr", "bin", "ls"), []byte("x"), 0o755)
	os.WriteFile(filepath.Join(dir, "image.json"), []byte("{}"), 0o600)
	os.Chmod(filepath.Join(dir, "rootfs", "usr", "bin"), 0o555)
	err := s.DeleteImage(d) // unlinkat .../images/<d>.old-<pid>-<id>/rootfs/usr/bin/ls: permission denied
	_, err = s.SweepStaging() // same error; the .old- directory stays
}
```

A fix would make each directory owner-writable before removing its contents,
as `removeForReplace` already does for its parent (`unpack.go:406`).

## 2. A pull fails when an upper layer deletes an entry in a read-only directory

**Status:** confirmed on macOS (native `go test`) and on Linux (store workload,
local loop). Fix: #192.

The manual extractor applies a whiteout with `RemoveAll` on the victim
(`pkg/ociclient/unpack.go:584`), and an opaque whiteout the same way
(`unpack.go:563`, `:567`). When the lower layer made the parent directory
read-only, the unlink is refused, and the pull fails:

```
failed to unpack layers: failed to unpack layer 1: failed to extract layer with fallback:
failed to apply whiteout for usr/bin/old: RemoveAll usr/bin/old: permission denied
```

On macOS the manual extractor always runs, because it is the only place
ownership is recorded (`recordsOwnership`). On Linux it runs whenever
`archive.Apply` hits a permission error, which is always for an unprivileged
pull of an image with root-owned files.

Creating or replacing a file in such a directory already works:
`createForWrite` and `removeForReplace` (`unpack.go:845`, `:406`) make the
parent writable for the operation and restore its mode. The whiteout paths do
not.

Reproduction, in `pkg/ociclient`: layer 1 holds `usr/bin/` with mode `0555`
and the file `usr/bin/old`; layer 2 holds `usr/bin/.wh.old`.
`UnpackLayers` fails with the error above.

## 3. Re-pulling a cached image empties its image.json for a moment

**Status:** confirmed on Linux (store workload, local loop, first 4 minutes)
and on macOS (native `go test`, below). Fix: #190.

When a pull finds its digest already complete, it rewrites the metadata in
place with `SaveImage` (`pkg/ociclient/client.go:209`, also `:304` when a
holder keeps the image). `SaveImage` calls `os.WriteFile` on the published
`image.json` (`pkg/store/store.go:252`, `:278`), which truncates the file and
then writes it. It holds only the in-process mutex, not the store lock. The
pull itself publishes `image.json` with an atomic rename, and `SaveInstance`
uses a temporary file and a rename for the same reason (`store.go:481`).

So another process can read a complete image whose `image.json` is empty or
partly written. The workload saw a zero-byte `image.json` on the `beta` image
while it held the store lock:

```
a complete image's metadata is always readable
  digest sha256:15122d82...  image.json size 0  error "unexpected end of JSON input"
```

Two concurrent rewrites under references of different lengths can also leave
the longer one's tail after the shorter one's JSON (not observed yet).

On macOS, two `store.Store` handles on one directory stand in for two
processes. One calls `SaveImage` in a loop for a complete image, alternating a
short and a long reference; the other reads. In 2 seconds, 2,989 of 10,543
`GetImage` calls failed and `ListImages` left the image out 2,487 times.

Consequences:

- `ListImages` skips the image (`store.go:402`), so `hull images` and the
  cached-digest lookup in `hull run` (`cmd/hull/run.go:2757`) do not see it.
- `hull prune`, with or without `--all`, selects any unheld image whose
  metadata it cannot read, with the reason "no readable metadata", and deletes
  it (`cmd/hull/prune.go:231`, `:241`). `removePruneTargets` calls
  `DeleteImage` without reading the metadata again (`prune.go:138`). A prune
  that runs during another terminal's `hull pull` or `hull run --pull=always`
  of a cached image can therefore delete that image. This consequence is read
  from the code; the workload does not run prune, whose selection is
  macOS-only code.
- `keepIndexDigest` reads the metadata before the rewrite (`client.go:383`).
  If that read lands in the window, the index digest a user pinned is
  dropped.

A related race: the same rewrite runs after `ImageComplete` said yes, outside
the store lock, so a concurrent `hull rmi` can rename the image away in
between. The pull then fails with `failed to refresh image metadata: ... open
.../image.json: no such file or directory`, or `SaveImage`'s `MkdirAll`
recreates `images/<digest>/` holding only `image.json`, which `ListImages`
lists although it has no rootfs.

A fix would write `image.json` to a temporary file in the image directory and
rename it over the old one, under the store lock.

## 4. Two gateways started together after a crash can both run on one socket

**Status:** confirmed on macOS with the native `hull` binary, in 2 of 105
attempts. Fix: #193. Low severity: it needs a crashed gateway's socket and two
starts racing on it.

`claimUnixSocket` (`cmd/hull/gateway.go:601`) calls `clearStaleUnixSocket`
(`:732`), which dials the path, and on `ECONNREFUSED` removes it. The caller
then listens. Nothing serializes the three steps between processes. When two
gateways start on a stale socket, both can find it refused, the first can
remove it and listen, and the second can then remove the first one's fresh
socket and listen on the same path. Both keep running. The first serves a
socket nobody can reach any more, and anything that connected to it before the
unlink stays with it.

Reproduction: bind a Unix socket at `gw.sock` and exit without unlinking it,
then start `hull network-gateway --socket gw.sock` twice at once. Usually the
second fails with `bind: address already in use`. In 2 of 105 attempts, both
logged `network-gateway on .../gw.sock` and stayed up.

A fix would take a lock file next to the socket (`flock`, as the store does)
for the whole claim, or for the gateway's lifetime.

## 5. The network gateway crashes when a guest drops its connection mid-traffic

**Status:** found by Antithesis, gateway workload, run
`79a826314f19068d6fb4456b0af5ff74-67-43` (12 compute hours,
`high_availability`). The gateway process panicked in 19 timelines, every time
with the same stack. Not reproduced locally. Fix: #194. High severity: the
gateway serves every guest of a project, and nothing restarts it.

```
panic: runtime error: invalid memory address or nil pointer dereference
github.com/containers/gvisor-tap-vsock/pkg/tap.(*Switch).txBuf      switch.go:175
github.com/containers/gvisor-tap-vsock/pkg/tap.(*Switch).txPkt      switch.go:165
...
gvisor.dev/gvisor/pkg/tcpip/network/arp.(*endpoint).HandlePacket   arp.go:219
github.com/containers/gvisor-tap-vsock/pkg/tap.(*Switch).rxBuf      switch.go:303
github.com/containers/gvisor-tap-vsock/pkg/tap.(*Switch).rxStream   switch.go:263
github.com/brig-sh/hull/internal/netgw.(*Network).AcceptQemu        network.go:186
main.runGateway.func8.1                                             cmd/hull/gateway.go:383
```

hull pins `github.com/containers/gvisor-tap-vsock` v0.8.9. In its switch:

1. A write to a member fails (the log shows `write unix
   /sock/gw.sock.qemu->@: write: broken pipe` just before), and `txBuf` calls
   `disconnect`, which deletes the member from `conns` and its MAC addresses
   from `cam`.
2. The member's reader goroutine is still running and still has buffered
   frames. `rxBuf` learns the source MAC again: `cam[src] = id`.
3. The frame is an ARP request, so the gateway answers. `txPkt` finds `id` in
   `cam`, reads `e.conns[id]` without checking that it exists, and passes the
   zero-value connection to `txBuf`, which dereferences its nil
   `protocolImpl`.

Upstream v0.9.1 guards the lookup (`conn, ok := e.conns[id]; if !ok { return
nil }`) and no longer holds the connection lock across the write. Moving to
v0.9.1 is not a drop-in change: `tap.NewIPPool` and the UDP forwarder API
changed, and `netgw`'s ICMP echo test fails against the gVisor it brings.
#194 instead replaces the module with NOFireAI's fork, v0.8.9 plus the guard,
on its `nofire/v0.8.9` branch.

The trigger is ordinary: a guest whose connection breaks while it still has
frames in flight, such as a VM stopping or crashing during traffic. The panic
takes the whole gateway down, so every other guest of the project loses its
network. The code is the same on macOS (`gateway.go` builds for darwin and
linux).

The gateway workload builds with that guard applied by default (`PATCH_GTV`
in `gateway/Dockerfile`), so later runs can explore past this crash.

## 6. A metadata refresh during a concurrent commit loses the image

**Status:** found by Antithesis, store workload with exploration hooks, run
`3b4c1c0f37e725677b6a2c6b2e144465-67-43` (24 compute hours,
`high_availability`). Fix: #190, which also carries the fix for
finding 3.

When a pull finds its digest complete, it rewrites the metadata with
`SaveImage`, outside the store lock, and `SaveImage` creates
`images/<digest>` if it is missing (`pkg/store/store.go:252`). Another pull of
the same digest can be committing at that moment. Its swap renames the old
directory aside and then the staging directory into place
(`pkg/store/image.go:164`). Between the two renames:

- the refresh's write fails, `failed to refresh image metadata: failed to
  write image metadata: open .../image.json: no such file or directory` (22
  times in the run); or
- the refresh's `MkdirAll` makes a new directory holding only `image.json`,
  and the commit's rename fails with `rename .../<digest>.tmp-<pid>
  .../<digest>: file exists` (60 times). Its rollback rename fails for the
  same reason. The pull fails, the image it displaced is left as an `.old-`
  directory for the next sweep to delete, and the bare directory stays,
  listed by `ListImages` with no rootfs.

The next pull repairs the store, so nothing is lost for good but the work.
`hull rmi` racing a refresh leaves the same bare directory (finding 3).

## 7. A pull that a live holder blocks leaves no image and reports success

**Status:** found in the fix-verification run
`2f79cd861d9d7fbd831f2a244fb163eb-67-43`, where the driver logged published
image directories that were not complete hundreds of times. Fix: #190.

When an instance record that looks live names the pulled digest, the pull
keeps "the image they have" and discards its own copy
(`pkg/ociclient/client.go:304`). If the image is not on disk at all, removed
with `rmi --force` or never pulled on this machine, `SaveImage` created
`images/<digest>` holding only `image.json`, and the pull reported success.
Every later pull did the same, so the image could not be pulled while the
record stood, and `ListImages` listed it with no rootfs.

## Workload consequence

The store workload's fixtures keep a `0555` directory, but leave it empty, so
these two deterministic failures do not mask the other properties. Put
`ro/locked` back in `internal/fixtures` once both are fixed.
