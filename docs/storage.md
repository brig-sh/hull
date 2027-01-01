# Storage, shares and what persists

This page is the contract. If you are integrating hull into another tool, this
is the page that tells you where bytes land and how long they live.

## The store

Everything durable lives under one directory. `--store-dir` names it, and it
defaults to `~/.hull/store`.

A store is a complete isolation boundary. Two stores share nothing, not even a
kernel.

### Why it is a case-sensitive volume

Linux package trees contain names that differ only by case. One directory can
hold both `xt_CONNMARK.h` and `xt_connmark.h`. Unpacked onto the
case-insensitive default macOS home volume, those two collapse into one, and
the guest boots and then fails in a way that is hard to trace.

hull refuses to let that happen. It probes the directory by creating a
temporary file whose name ends in a lower-case letter, then checking whether
the upper-case spelling resolves to the same file. The probe removes its own
file.

If the directory is already on a case-sensitive volume, hull uses it as it is
and mounts nothing.

If it is not, hull creates a sparse disk image and mounts it there:

```
hdiutil create -type SPARSE -fs "Case-sensitive APFS" -size 200g -volname hull-store
hdiutil attach <image> -mountpoint <store-dir> -nobrowse -owners on
```

`-owners on` is not decoration. macOS mounts disk images with ownership
ignored by default, and on such a volume the kernel enforces neither uid nor
mode. Every 0600 file hull writes, including instance state and the guest
environment, would then be readable by any other local account.

After mounting, hull re-probes the result and fails with a reason if the volume
somehow came out case-insensitive anyway.

A marker file `.case-sensitive-apfs` records that hull mounted this store
itself, so later commands skip the create-and-mount path.

### Where the backing image sits

| Store | Backing image |
|---|---|
| the default `~/.hull/store` | `~/.hull/hull-store.sparseimage` |
| any other `--store-dir <path>` | `<path>.sparseimage` |

The image sits beside the store directory, not inside it. Naming each
non-default store's image after the store is what keeps two stores under one
parent, such as `_work/store-a` and `_work/store-b`, from resolving to the same
backing image and failing the second attach with `Resource busy`.

### Mounting is lazy

The volume is mounted at the moment a command actually opens the store.
`hull --help` and `hull compose config` never create or mount anything.

hull refuses to run when the store directory is case-insensitive **and already
contains files**, because mounting over it would hide them. Four filenames hull
writes itself do not count as content: `telemetry.json`, `telemetry.lock`,
`.case-sensitive-apfs` and `.DS_Store`.

### Detaching

```bash
hull store detach            # unmount; nothing is deleted
hull store detach --force    # unmount even with files still open
```

`detach` runs `hdiutil detach` and deletes nothing. The sparse image and its
contents stay, so the next command remounts the same store intact.

There is no `hull store attach`. Anything that opens the store mounts it.

`detach` does not itself open the store, so asking to detach never mounts one
first. Detaching a directory with no hull store mounted prints a message and
succeeds, so an unconditional cleanup step cannot fail a build for having
nothing to do. A directory that is not hull's own is left untouched.

### Disk space, and how to get it back

hull mounts a store when it opens one and never unmounts it. A CI runner giving
every job its own `--store-dir` accumulates one mounted sparse image per job,
and a script pointing hull at a temporary directory cannot delete that
directory afterwards while the volume is still attached. Run
`hull store detach` in your cleanup step.

Reclaiming space takes two steps, and the second is the one that is easy to
forget:

```bash
hull rmi ghcr.io/nofireai/urunc-ubuntu:aarch64   # or: hull prune [--all]
hull store compact                               # give the space back to the host
```

**Deleting inside the volume frees nothing on the host by itself.** A sparse
image only grows; `hdiutil compact` is what shrinks it, and that needs the
volume unmounted. `hull store compact` does both: it refuses while an instance
is running, detaches the volume, compacts the image, and leaves the store
detached for the next command to mount again.

Connect the power adapter first. On battery power `hull store compact` stops
before it detaches the volume, because losing power partway can damage the
image.

The 200 GB size is a nominal capacity, not an allocation. A sparse image
occupies what its contents occupy.

#### `hull rmi`

```bash
hull rmi ubuntu:latest            # every stored digest that answers the tag
hull rmi sha256:c408baae42f5     # by digest, or by the prefix `hull images` prints
hull rmi --platform linux/amd64 ubuntu:latest
hull rmi --force ubuntu:latest    # take it from a stopped instance
```

A tag can answer several stored images -- a republished tag, or two platforms
of one tag -- and `rmi` removes all of them, because that set is what the tag
means to the store. A digest **prefix** that matches more than one image is
refused as ambiguous instead, and prints the digests to choose from.

An image a **running** instance is booting is never removed, `--force` or not:
on the `vz` generic path that VM is reading the image cache directly over
virtiofs. An image a **stopped** instance refers to is removed only with
`--force`. What that costs depends on the rootfs mode: a `vz` generic-container
instance keeps a bare symlink into the cache and loses its root filesystem,
while the 9pfs, virtiofs-copy, `hvi` clone and block modes hold their own copy
and are unaffected. Restore reads the instance directory, not the cache.

`rmi` does not remove the image's layers from `blobs/sha256/`, since another
image may use them. The next `hull prune` removes the ones no image uses.

#### `hull prune`

```bash
hull prune             # what cannot be used
hull prune --all       # everything no instance refers to
hull prune --dry-run   # print it and remove nothing
```

Without `--all`, prune removes only what no run could ever choose:

| Removed | Why it is dead |
|---|---|
| `<digest>.tmp-<pid>` | a half-unpacked image from an interrupted pull. Otherwise swept only at the start of the next pull, which applies the same lock check |
| `<digest>.old-<pid>-<unique>` | the previous image, renamed aside by an interrupted pull or image removal |
| an image with no `rootfs/` and no usable `rootfs.ext4` with `boot-files/`, or one stamped with an older unpack schema | it satisfies no cache lookup; the next run re-pulls it |
| an image directory whose `image.json` cannot be read | invisible to `hull images`, and to everything else |
| a digest superseded by a later **complete** pull of the same reference and platform | `hull run` already resolves that group to the newest complete entry. A run that pins the older digest re-pulls it |
| a blob in `blobs/sha256/` that no image prune keeps names, or a layer download that never finished | the next pull that needs the layer downloads it again. A blob touched in the last hour is kept, since a pull in progress reads its blobs before its image record names them. The age is checked again right before the delete, so a pull that reuses a listed blob keeps it |

With `--all` it also removes every image no instance refers to, which is the
whole cache on a machine with nothing running. Nothing prune removes is
unrecoverable: every image can be pulled again.

An image any instance refers to is never pruned, running or stopped. Stop
running instances first, then use `hull rmi --force` for that case. Prune does
not touch instances, boot assets or named volumes.

Only a complete image supersedes another. An incomplete newer entry is removed
on its own account and never takes the last usable entry of a tag with it.

A staging directory is left alone while a pull is using it. The pull holds a
lock on the directory itself (a `flock` on its descriptor) for as long as it
unpacks into it, and on the previous image from the moment it is renamed aside
until it is deleted or put back. The kernel drops the lock when the process
exits, however it exits. A sweeper tries the lock without waiting: busy means
in flight, and it deletes while holding it, so two sweepers cannot race. The
sweep a pull runs before unpacking applies the same rule, so two pulls into one
store at the same time leave each other's staging directories alone. The pid
in the name only keeps two pulls' directories apart.

## Layout

```
<store>/
├── .lock                        exclusive advisory flock, serializes store writes
├── .case-sensitive-apfs         marker: hull mounted this store
├── telemetry.json               telemetry state, with telemetry.lock beside it
├── crashes/                     queued crash reports, 0600 each
├── blobs/sha256/<digest>        compressed layers, one file per layer digest, 0600
├── images/<manifest-digest>/    image cache
│   ├── image.json
│   ├── oci-config.json
│   ├── rootfs/                  the unpacked image; absent after an overlay-block pull, see below
│   ├── unpack-schema            the layout version rootfs/ was written with
│   ├── rootfs-entries           how many entries rootfs/ held when published
│   ├── rootfs.ext4              read-only ext4 of the image, for HULL_ROOTFS_MODE=overlay-block, 0400
│   ├── rootfs.ext4.lock         flock serializing that build
│   ├── boot-files/              etc/passwd, etc/group and etc/hosts of an image pulled without rootfs/
│   ├── rootfs-ext4-size         the size of rootfs.ext4 in such an image
│   └── rootfs.lock              flock serializing a later unpack of rootfs/
├── assets/                      generic boot assets, shared across instances
│   ├── Image                    the kernel; bzImage on amd64
│   ├── container-initrd
│   └── provenance.json
├── volumes/<project>_<name>/     compose named volumes
├── compose/<project>.json        compose project state, plus its gateway sockets and log
└── instances/<id>/
    ├── state.json               0600
    ├── bundle/                  config.json plus the rootfs symlink or image
    ├── log                      0600, detached runs only
    ├── checkpoint/              machine-id, vm.vzstate, rootfs.img, latest.json
    ├── rootfs-upper.ext4        overlay upper disk (overlay-block, or HULL_HVI_ROOTFS_UPPER=block), 0600
    ├── rootfs-upper/            overlay upper directory (HULL_HVI_ROOTFS_UPPER=virtiofs)
    └── (QMP socket, agent socket, staged boot files)
```

The store root, `images/` and `instances/` are created 0700. Instance state,
image metadata and the unpack stamp are 0600. `assets/`, `volumes/`,
`compose/` and `crashes/` are created on demand by the code that uses them.

The `.lock` file holds an exclusive advisory flock that serializes store
mutations across processes, because an in-memory mutex only covers one process.
That lock and the atomic state write were added after an instance was measured
dropping out of `hull ps` 86 times in 62,053 probes, back when `state.json` was
written in place with `O_TRUNC`.

Boot assets live under the store rather than at a fixed path in `$HOME` so that
`--store-dir` really is a boundary: an `assets pull` against one store cannot
change what a run using another store boots. `HULL_BOOT_ASSETS` and
`BRIG_BOOT_ASSETS` move them out of the store to a directory you name.

## Where the guest's root filesystem actually is

This differs per backend and rootfs mode, and it decides whether guest writes
survive.

| Mode | Root filesystem | Do guest writes to `/` persist? |
|---|---|---|
| `vz`, generic container boot | the **shared image cache directory**, exported read-only over virtiofs, with a tmpfs overlay in the guest | **No.** They live in guest RAM and vanish when the VM stops |
| `hvi`, generic container boot | a same-volume APFS copy-on-write clone of the cached image rootfs, exported read-write | **Yes**, in that instance's directory, until `hull rm` |
| `virtiofs` or `9pfs`, not generic container boot | a full `cp -c -a` APFS clone of the image rootfs inside the instance directory | **Yes**, until `hull rm` |
| `block` | a per-instance ext4 image at `<instance>/bundle/rootfs.ext4`, mode 0600 | **Yes**, until `hull rm` |
| `HULL_ROOTFS_MODE=overlay-block` (`hvi` and `vz`, generic container boot) | overlayfs: the image's read-only ext4 `<image>/rootfs.ext4` as the lower (disk serial `disk0`) and `<instance>/rootfs-upper.ext4` as the upper (`disk1`) | **Yes**, in the upper disk, until `hull rm` |
| `HULL_HVI_ROOTFS_UPPER=virtiofs` or `block` (`hvi`, generic container boot) | overlayfs: the shared image cache directory over read-only virtiofs as the lower, `<instance>/rootfs-upper/` or `<instance>/rootfs-upper.ext4` as the upper | **Yes**, in the upper, until `hull rm` |

A freshly created instance holds no copy of the image at all: the bundle starts
as a `config.json` plus a `rootfs` symlink into the image cache. What replaces
that symlink is what the table above describes.

Notes on two of those rows:

- On the `vz` generic path, the shared image rootfs is never modified. The
  per-instance `/etc/hosts` is composed in memory and added to the boot initrd
  instead, and a test asserts the shared rootfs stays byte-for-byte unchanged.
- The `hvi` clone requires the image store and the instance directory on the
  same APFS volume. hull refuses the boot otherwise, and there is deliberately
  no plain-copy fallback, so the cost stays APFS clone semantics rather than a
  free-space requirement.

Block mode sizes its ext4 image at 1.5 times the measured rootfs size with a
floor of 15 GiB, so every block-mode instance asks for at least 15 GiB of
nominal filesystem capacity. Building it reads the cached rootfs and never
duplicates it: the per-instance files are injected into the finished image with
`debugfs`.

The overlay-block lower is built the same way, once per image: `mke2fs -d`
from the cached rootfs, the recorded ownership applied with `debugfs`, no
journal, sized at the block-rounded contents plus 20%. The first run of an
image pays for the build; later runs reuse the file until a re-unpack makes
the image's unpack-schema stamp newer than it. The upper is created sparse on
first boot and costs only what the guest writes. `hull rmi` and `hull prune`
remove the lower with the image. `hull prune` counts the cached lower at its
allocated size; `hull images` does not include it.

## Credentials on disk: read this before forwarding a secret

`--env KEY` without a value inherits `KEY` from hull's own environment. It does
keep the value out of `argv`: the only thing hull adds to the kernel command
line on account of the environment is the literal `URUNIT_CONFIG=/urunit.conf`.
That is the whole of what the flag buys. **It does not keep the value out of
everything observable.**

The resolved values are appended to the image's own environment list and travel
onward from there, in plaintext, to one of two files on disk:

| Path | Written | Used by |
|---|---|---|
| `/urunit.conf` inside the instance rootfs | 0600 | `vz` virtiofs, `qemu` 9pfs, and block mode, where it is injected into the ext4 image |
| `/urunc-env` inside the instance's initrd copy, one `KEY=VALUE` per line | cpio entry 0400 owned by root; the host-side staged initrd is 0600 | the generic container-boot path, which is what a plain image on `vz` or `hvi` uses |

Note which of those applies to the quick start. A plain container image takes
the generic boot path, so the sink there is `/urunc-env` in the initrd, not
`urunit.conf`.

In block mode the ext4 image is chmodded 0600 immediately after `mke2fs`
creates it, and the reason is worth stating plainly: the guest environment
inside that image is recoverable from the host with `strings`, whatever mode the
file carries *inside* the filesystem. The 0600 on the image file is the only
thing protecting it.

So a forwarded secret exists in at least three places:

- inside the guest process environment, which is the point
- in the instance's rootfs or initrd on the host, until `hull rm`
- wherever the workload itself writes or prints it

`hull inspect` does not print environment values. It does print the full
recorded monitor command line, which includes every share's host path and the
whole kernel command line.

Two details that decide whether a value is forwarded at all:

- A bare `--env KEY` whose variable is **unset** in hull's environment is
  dropped, not forwarded as empty, because an empty value would shadow whatever
  the image configured for that variable.
- A variable **set to the empty string** is a different case, and is forwarded
  as `KEY=`.

`hull exec --env` follows the same resolution rules but sends the list over the
agent socket instead of writing it to any file. It also applies the host `TERM`
as a default, which an explicit `--env TERM` beats.

`--env-fd` takes the values from a descriptor the caller holds open instead of
from hull's environment, so a value for a name hull or the dynamic loader reads
for itself never configures the host. The values land in the same two files.
`/urunc-env` is read line by line in the guest, so the container boot refuses a
value with a newline in it rather than split it; `urunit.conf` and `hull exec`
carry such a value whole.

The instance log is `<instance>/log` at mode 0600, created only for a detached
run. It is the guest console, so it carries whatever the workload prints, which
for an agent-style workload can include tokens it was given and contents of
files it read. A foreground run gets the terminal instead and writes no log, so
`hull logs` reports the file as not found.

Both 0600 modes depend on the store being mounted with `-owners on`. See above.

## Lifetimes

| Event | What is deleted |
|---|---|
| the guest process exits, foreground run | **Nothing.** hull marks the instance stopped and clears the recorded pid. The instance directory, its rootfs, its log and its checkpoint all remain |
| `hull ps` reconciles a dead record | **Nothing.** It rewrites the status to stopped |
| `hull stop` | **Nothing.** It signals the VMM and rewrites `state.json` |
| `hull rm <id>` | exactly `<store>/instances/<id>`, recursively: the record, the per-instance rootfs, the log, the sockets, the staged boot files and the checkpoint |
| `hull rmi <image>` | exactly `<store>/images/<digest>` for every stored image the reference names. No instance directory is touched |
| `hull prune` | image directories nothing can use, and pull staging leftovers. With `--all`, every image no instance refers to |
| `hull store compact` | **nothing.** It unmounts the volume and shrinks its backing image around what is already there |
| `hull compose down` | `stop` then `rm` for each service in reverse start order, plus the gateway daemon and the project state file. Named volumes stay |
| `hull compose down --volumes` | the above, plus exactly `<store>/volumes/<project>_<name>` for each volume the compose file declares |

`hull rm` never touches the image cache, the boot assets or named volumes, so
the next run of the same image needs no re-pull. `hull rmi` and `hull prune`
are the commands for the cache. It is structurally incapable
of touching anything else in the store: it removes one directory path.

`hull rm` refuses a running instance without `--force`, and removes nothing on
refusal. With `--force`, it verifies the recorded pid really is one of hull's
VMMs before signalling it, sends `SIGKILL`, and waits up to five seconds for the
process to disappear rather than deleting a directory something may still be
writing into. Earlier versions signalled the recorded pid without checking, which
made `--force` a way to kill an arbitrary host process after a pid was recycled.

`hull rm` also clears an instance directory whose `state.json` is missing or
unparseable. `ps` lists that name as `unreadable` and prints `-` for its
created time. That is how a name is freed when a run died in the few lines
between creating the directory and writing its first record, or when the
record cannot be read. A name with no directory at all is still reported as
not found.

A run that is still pulling an image has a pid-less record, and `ps` lists
it as `creating`. No VMM exists yet, so `hull rm` removes that directory
without `--force`. It does not cancel the `hull run` that is still pulling:
that run creates the directory again and can still boot. `hull stop` refuses
a `creating` instance, because there is no process to signal.

During preparation, before a VMM starts, `SIGINT`, `SIGTERM`, and `SIGHUP`
(unless inherited as ignored, such as under `nohup`) cancel the run and
remove its instance directory; `SIGKILL` skips cleanup and can leave a
`creating` record for `hull rm` to clear.

### Compose volumes

CAUTION: `compose down --volumes` deletes a volume declared `external: true`
like any other. hull warns about and ignores per-volume declaration options, and
iterates every declared top-level volume. Do not rely on `external` to protect
data.

Two behaviors worth knowing:

- Deletion uses the exact declared names, never a prefix glob, so overlapping
  project names cannot delete each other's data.
- If the compose file the project started from cannot be reloaded, volume
  removal is **skipped with a warning** and the data stays, while the rest of
  the teardown still succeeds.

A `compose up` that fails or is interrupted tears down the instances it
created, the gateway and the project state, but never the named volume
directories it created first. Those survive a failed `up`.

A compose volume is only ever a host directory bind-mounted into the guest.
Only bind mounts and named volumes are supported; tmpfs and anonymous volumes
are rejected. A `:ro` compose volume **warns that read-only is not enforced and
is mounted read-write.**

## Shared host directories

```bash
hull run --shared-dir /host/path:/guest/path:ro  ...
hull run --shared-dir-fd 7:/guest/path:rw        ...
```

Shares are passed to the VMM as host paths. **Nothing about a share is copied
into the store**, so no store category corresponds to one.

### Sharing by file descriptor

`--shared-dir-fd FD:/guest/path[:ro|rw]` takes a descriptor the caller already
holds open. Integrators should understand what it actually does, because the
name suggests something else.

The descriptor **names** the directory; it does not serve it. hull duplicates
the caller's descriptor, marks the copy close-on-exec, converts the directory's
device and inode numbers into a macOS identity path of the form
`/.vol/<device>/<inode>`, and passes that path to the runner. The duplicated
descriptors do reach the runner as extra files, but hull never tells it which
number is which: they exist only to hold the inode alive until the machine has
started. The file server then re-opens the identity path.

hull works on a copy and never closes the caller's own descriptor, so the same
number can be named twice, and a failed parse closes only what hull took.

The descriptor must survive the exec, so clear `FD_CLOEXEC` on it first. hull
rejects the following before anything starts: a spec with no guest path, a
non-numeric descriptor, a descriptor number below 3, a relative guest path, a
guest path of `/`, a guest path another share of the run takes, whichever flag
named it, a descriptor naming a regular file rather than a directory, an
unknown access mode, and a number the process does not hold. That last error names
`FD_CLOEXEC` as the likely cause.

Two consequences:

- An instance whose share was named by a descriptor **cannot be restored from a
  checkpoint.** The descriptor that made the identity trustworthy died with the
  process that held it, so the caller must start a fresh instance with a fresh
  descriptor.
- `--shared-dir-fd` is a `vz` feature in practice. The identity path is a macOS
  construct, and nothing currently refuses the flag on the other backends.

Behavior differs by backend:

| | `vz` virtiofs | `hvi` virtiofs | `qemu` 9pfs |
|---|---|---|---|
| Read-only share | honored | honored | **refused** with an error |
| Linux mode, uid, gid | limited by what the host inode expresses | read from a private host xattr under `com.nofire.hvi.` | host ownership reported through `security_model=none` |
| setuid and setgid | see below | preserved | **cleared by hull on the 9pfs root** |

`hvi` is the backend to pick when Linux file modes matter. Its virtio-fs stores
mode, uid, gid and device numbers in a private host xattr rather than reading
them off the host inode, so it can express modes a plain macOS share cannot. A
read-only `hvi` share answers `EROFS` to every mutation. A writable one supports
file and directory handles, hard links, atomic renames, timestamps, xattrs, OFD
advisory locks, allocation, seek, `copy_file_range`, `statx`, `statfs`, FIFOs,
tmpfiles and Unix sockets. Device nodes are always refused. The xattrs leave
out the `com.apple.` names: the guest cannot list, read, set or remove them,
so a guest copy of a quarantined file loses its quarantine. hvi's
[limitations](https://github.com/brig-sh/hvi-vmm/blob/v0.1.0-rc.3/docs/limitations.md)
page has the detail.

On the `qemu` 9pfs root, hull clears every setuid and setgid bit on purpose.
`security_model=none` reports the host's ownership to the guest, so a setuid
binary such as `/usr/bin/mount` would drop the guest's init from root to
whichever uid ran hull. `sudo` does not work there. Use `--rootfs-type block`,
or `vz` or `hvi`.

hull warns at boot when an image ships a setuid binary onto a share that cannot
express one.

Each `hvi` share takes an optional trailing cache mode, `cache=auto`,
`cache=always` or `cache=none`. hull never passes one, so every share hull
creates runs on `auto`. `always` adds the guest-owned writeback cache and is
correct only when the guest is the sole writer.

## The image cache

A cached image lives at `<store>/images/<manifest-digest>/`. It counts as a hit
only when its `image.json`, its unpacked `rootfs/` and a matching unpack-schema
stamp are all present. In place of `rootfs/` it can have a `rootfs.ext4` of the
recorded size and `boot-files/`. Metadata alone is a miss, so an interrupted pull heals
itself on the next run instead of poisoning every later one. The current layout
version is 3; bumping it makes every older rootfs a miss that gets re-unpacked.

A pull also records how many entries `rootfs/` held when it was published, in
`rootfs-entries`. A pull that resolves to a digest the store already holds
counts them again before deciding there is nothing to unpack, and re-unpacks
the image when entries have gone missing since: an image that lost part of
its tree after publication is repaired by pulling it again, rather than only
by `hull rmi`. The count is taken after the last layer is unpacked, so it
cannot tell a tree that was already short when it was published; that case
still needs `hull rmi`. An image an instance refers to is never displaced
this way, running or stopped: a running guest has the rootfs shared in, and a
stopped instance expects it back on start. The pull warns, names the
instances, and serves the image as is. Stop the instances and use
`hull rmi --force`, or remove them with `hull rm --force`, then pull again.
The pull checks holders again before publishing, but a run only becomes
visible to this check once `launchVMM` records its image digest, after bundle
preparation and rootfs cloning. A holder recorded between the check and the
swap is also outside this protection. An image pulled by a hull from before the
count existed carries none and is trusted. The count is only read on the pull
path, so `hull run` pays for it only under `--pull=always`; with the default
policy an image it already holds is served as is.

A pull commits by directory rename, not by deleting in place. Layers unpack into
`<digest>.tmp-<pid>`, any existing image is displaced to `<digest>.old-<pid>-<unique>`,
and the slow recursive delete happens only after the new image is published.
Leftover staging directories are swept at the start of the next pull and by
`hull prune`, once the pull that made them no longer holds its lock on them;
they never satisfy a cache lookup, and never appear in `hull images`.

`hull rmi` and `hull prune` remove an image the same way, renaming the
directory aside before deleting it, so an interrupted removal leaves a staging
name rather than an image with half a rootfs. Each displacement has a unique
suffix so concurrent commits or removals in one process do not reuse a name.
The displaced directory stays locked through deletion, so prune skips an
active removal. The store lock is released before the recursive delete.

### Layers and the ext4 image

On macOS a pull first keeps the image's compressed layers in
`<store>/blobs/sha256/`, one file per layer digest. A layer is renamed into
place only after its size and digest match the manifest, and a pull downloads
only the layers the store does not hold yet, four at a time. An image update
that changes a few layers downloads those layers alone. A stored layer is
checked against its digest before a pull reuses it, and a damaged one is
downloaded again.

The pull then builds `rootfs/` and `rootfs.ext4` from those files at the same
time, or `rootfs.ext4` alone for an `overlay-block` run, as described below. `rootfs.ext4` comes straight from the layer tars, with the ownership,
modes and extended attributes they carry, so an `overlay-block` run finds it
ready. `HULL_PULL_LOWER=0` skips that build, and the first `overlay-block` run
of the image builds it from `rootfs/` with `mke2fs`, as it does for an image
pulled by an older hull or a build that failed.

### Images without `rootfs/`

A pull with `HULL_ROOTFS_MODE=overlay-block` set, which includes the pull a
`hull run` does, keeps only `rootfs.ext4` on macOS. That run boots the ext4
image, and the files hull reads on the host (`etc/passwd`, `etc/group` and
`etc/hosts`) are saved in `boot-files/`. The pull still unpacks `rootfs/` when:

- the variable is unset, or `HULL_PULL_LOWER=0` is set
- the image has a `com.urunc.*` label or a `urunc.json`
- one of the saved files is not a plain file, for example a symlink
- `rootfs.ext4` could not be built

A run in any other mode needs `rootfs/`. The first one unpacks it from the
layers in the store, and it stays there for later runs. A layer that is missing
or damaged is downloaded again, except with `--pull=never`, where the run fails
and names the layer.

An image that already has both keeps both until it is removed. A hull from
before this form existed sees an image without `rootfs/` as incomplete: its next
run pulls the image again, and its `hull prune` removes the image if no instance
refers to it.

Pulling a republished tag adds a new digest without retiring the old one, so
several image directories can answer one tag. The most recently pulled complete
entry wins, and an incomplete newer entry does not hide an older usable one.

## Instance ids

An id must be a single safe path element: at most 255 characters, starting with
a letter or digit, containing only letters, digits, dot, underscore and hyphen.
The store lays every instance out as `<store>/instances/<id>`, so an id
carrying a separator or a `..` component could place a directory outside the
store.

Instance state is written to a temp file in the instance directory, synced, then
renamed over `state.json`, so a reader never sees a half-written record.

## Checkpoints

Checkpoint artifacts live in `<store>/instances/<id>/checkpoint/` as
`machine-id`, `vm.vzstate`, `rootfs.img`, `latest.json` and a failure marker.

Every `vz` instance is started with a checkpoint state directory, because that
directory holds the machine identifier a later restore needs. So
`<instance>/checkpoint/` exists on a `vz` instance that was never checkpointed.

Checkpoint and restore require a block rootfs. A virtiofs directory rootfs is
refused: Virtualization.framework does not rehydrate the guest's FUSE state in
a new VMM process, so every inode would go stale at restore.

See [checkpoint-restore.md](checkpoint-restore.md).
