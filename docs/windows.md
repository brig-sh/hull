# hull on Windows

hull runs natively on Windows (amd64). It boots each instance as a microVM
by starting `hvi.exe` on the Windows Hypervisor Platform (WHP). It has the
macOS shape: hull keeps its own store, builds the root filesystem itself and
starts hvi directly, with no containerd and no WSL. The guest is Linux, as
on every host, and the boot assets are the Linux ones.

This is a first native port. The commands that run are `hull run`, `exec`,
`logs`, `ps`, `inspect`, `stop`, `rm`, `pull`, `images`, `rmi`, `assets`,
`version` and `network-gateway`. Anything else fails by name, as listed under
[What is not ported](#what-is-not-ported). Building it is described in
[Building on Windows](build.md#building-on-windows).

## What it needs

- Windows 10 version 1803 or later, for AF_UNIX sockets. The port was tested
  on Windows Server 2025 (10.0.26100).
- The Windows Hypervisor Platform feature enabled, on a processor and firmware
  that expose virtualization to the OS.
- An `hvi.exe` for WHP, built with a static C runtime, so that it runs on
  Windows Server Core with no runtime installed. hull does not ship hvi. Point
  hull at it with `HULL_HVI`, or put `hvi.exe` beside `hull.exe`, or on
  `PATH`, in that order.
- Network access to `ghcr.io` for the boot assets, and to the registry of the
  image you run.

hull starts hvi with its lockdown on, which is hvi's default: the VMM
process gives up the win32k system calls, child processes, dynamic code and
its privileges before it serves the guest, and its log says `lockdown: on`.
The lockdown does not narrow which files the process can open: those stay
what the user who started it can open. Run guests you do not trust under an
account that holds little.

## Where state lives

- The store is `%LOCALAPPDATA%\hull\store`, or the directory `--store-dir`
  names. There is no volume to mount: the store is an ordinary NTFS directory.
- A store that hull creates gets a protected access list that grants the
  user, SYSTEM and Administrators and nothing else, and is owned by the user
  even when hull runs elevated, so a store made by an elevated run stays
  usable without elevation. The list is inherited by everything under it.
  `images` and `instances` get the same list of their own when hull creates
  them, so a store root that grants more does not pass that on to the images
  and the upper disks. An existing store is refused when another user owns
  it: its owner can rewrite its access list at any time. The owner has to be
  the user, or Administrators or SYSTEM when hull runs elevated. It is also
  refused when its access list is missing (which grants everyone access) or
  cannot be read. An existing store that grants access to anyone else,
  whatever the kind of entry, gets a warning, and is used as it is.
- Boot assets live under `<store>\assets`.
- An instance has a directory `<store>\instances\<name>`. It holds
  `state.json`, which records the hvi pid, the log file and the hvi command
  line. `hull logs` reads the log, and `hull inspect` shows the record.
- Image directories are named `sha256-<hex>`, since a `:` is not legal in an
  NTFS name. macOS and Linux keep `sha256:<hex>`.

## How images are stored

No image layer is ever unpacked onto NTFS. An image on Windows is:

- `rootfs.ext4`, a read-only ext4 filesystem built at pull time in pure Go.
  hull flattens the OCI layers itself (whiteouts, opaque directories,
  replaced entries, hard links after their targets) into one tar stream, and
  hands it to hcsshim's `tar2ext4`. Owners and modes survive. A name below a
  symlinked directory, such as `lib/foo.so` over `lib -> usr/lib`, lands
  where the link points, as it would on a disk; a link that climbs past the
  root stops at the root.
- `image.json` and `oci-config.json`, the metadata that `hull images` and
  `hull inspect` read, and a `guestfiles\` directory with the winning
  `etc\passwd`, `etc\group` and `etc\hosts`, so that a named `USER` resolves
  without an unpacked tree. Each is held in memory while the image is built
  and may be up to 16 MiB; a larger one fails the pull.

ext4 counts links in 16 bits, and `tar2ext4` stops at 65000. A file with more
than 65000 names (hard links) or a directory with more than 64998
subdirectories fails the pull with `link target would exceed maximum link
count` or `exceeded parent directory maximum link count`. hull does not split
or work around either; such an image cannot be pulled on Windows.

Each instance gets its own writable ext4 upper, `rootfs-upper.ext4`. The guest
sees the image as a read-only lower and the upper as the writable layer of an
overlay root. Writes land in the upper, so several instances share one lower
and keep their own changes.

What that means in practice:

- `hull images` shows the size of the layers as they were pulled, compressed.
  For `alpine` it showed `3.5 MB`, and the pull reported the same figure. The
  `rootfs.ext4` built from those layers is 8.5 MiB. An image pulled by digest
  has `<none>` as its tag.
- The upper is created sparse at 16 GiB. Its apparent size is 16 GiB, and
  only the blocks the guest writes take space on disk. Tools that count
  apparent size will show the full 16 GiB for every instance.
- `hull rmi` refuses an image that an instance refers to. The refusal names
  the instance, for example `image ... is in use by running instance
  hullwin-e2e-s; stop it first`. Stop and remove the instances, then remove
  the image.
- A pull of an image that an instance refers to does not replace the image on
  disk. hull keeps the image as it is, refreshes the metadata, and warns that
  the new image comes after the instances are stopped: `hull rmi --force`, or
  `hull rm --force`, then pull again. This is what the code does. The
  end-to-end script does not re-pull under a running VM.
- Several instances can run on one image at once. The end-to-end run started
  two on the same image, and both booted and logged their own output.

## Running an image

```
hull assets pull
hull pull public.ecr.aws/docker/library/alpine:3.20
hull run -d --mem 256 --name web alpine -- /bin/sh -c 'echo hi; exec tail -f /dev/null'
hull logs web
hull exec web -- /bin/echo ok
hull stop web
hull rm web
```

The command goes after `--`, as on macOS and Linux. Every instance boots the
published boot assets. An image that carries its own kernel is refused, since
on Windows the kernel is always the published one.

An instance whose guest powers off by itself (its command ends) is left in the
record as running until hull reads the state again. `hull ps` does that. A
`hull rm` that runs before it can refuse with `instance is running, use
--force to stop it first`. Run `hull ps` first, or use `--force`.

### The kernel command line

hull builds the hvi command line and the guest kernel command line itself, in
`internal/hvicmd`. The kernel command line is

```
panic=-1 console=ttyS0 tsc_early_khz=<khz> rdinit=/init
```

A guest kernel on WHP cannot read its TSC frequency yet. hull reads it with
`WHvGetCapability(WHvCapabilityCodeProcessorClockFrequency)` from
`WinHvPlatform.dll`. That is the value hvi prints at start as `TSC <n> kHz`.
Set `HULL_TSC_KHZ` to a value in kHz to override it. The value is passed as
`tsc_early_khz=` until hvi supplies the frequency itself. If the DLL is
missing or the platform reports zero, hull stops with an error that names it,
and `HULL_TSC_KHZ` is the way out.

hull does not pass `URUNIT_POWEROFF=1`. The published initrd powers the guest
off on its own. hvi exits with code 0 on a guest power-off and on a guest
reset alike, so `hull run` returns 0 when the guest powers off. The guest
command's own exit code is not carried to hvi's exit code.

### Boot assets

hull fetches `ghcr.io/brig-sh/boot-assets:<version>-linux-amd64`, the bundle
used on Linux for amd64, at the version hull is built for (0.2.3). There is no
`windows-amd64` tag. The port was first booted with hull-assets 0.1.14, kernel
6.18.64 (`bzImage`), before the bundle moved to boot-assets. The container
initrd starts `/init`, which mounts the lower and the upper by their disk
serials, `disk0` and `disk1`, as an overlay root. hull verifies the bundle with cosign,
which is taken from `PATH` as on the other systems. Where cosign is not on
`PATH`, hull prints `cannot check the signature on the boot assets` and goes
on. The rig's VM has no cosign, so every run there printed that warning.

## Shared directories

```
hull run -d --shared-dir C:\work:/work alpine -- /bin/sh
hull run -d --shared-dir C:\work:/work:ro alpine -- /bin/sh
```

The syntax on Windows is `<host>:<guest>[:ro|rw]`. Read it in this order:

1. A trailing `:ro` or `:rw` is the mode. Nothing else is taken off.
2. A `:` at index 1 after one ASCII letter is a drive prefix, never a
   separator. `C:\work` and `C:/work` are host paths.
3. The guest path starts at the last other `:` that is followed by `/`. So
   `C:\work:/work` has the guest path `/work`. `C:/work` alone has no guest
   path, which is an error that says so.
4. A relative host directory whose name is one letter must be written with
   `.\`, since `a:/w` reads as drive `a`. Write `.\a:/w`.

hvi splits `--fs` options on commas, with no escape, so hull refuses a host
path that has a `,`. It also refuses a host path with another `:` after the
drive prefix. Both refusals name the character. A guest path that is the root,
and a guest path given twice, are refused too. `--disk` is split the same way,
and both disks of a run live under the store, so `hull run` refuses a store
whose path has a comma, naming the store, before it pulls anything.

The end-to-end script runs a read-write share and checks both directions: the
guest reads a file the host wrote, and the host reads a file the guest wrote.
The read-only form was checked by hand on the same build. hvi's log says
`read-only` for the share, a guest write fails with `Read-only file system`,
and no file reaches the host.

The examples above use `C:` paths. The end-to-end run used `D:` paths, and
the parser for both is covered by the Windows unit tests.

## Networking

`hull network-gateway` is hull's own userspace gateway. On Windows it serves
two sockets:

- `--socket <path>` claims the control path. hvi joins the stream socket
  `<path>.qemu` with `--net-gateway`. A connection to the control path itself
  is closed with a logged reason, because the vz join passes a descriptor, and
  AF_UNIX on Windows cannot carry one.
- `--api <path>` is the HTTP API socket. `hull run` looks for it at
  `<--gateway-sock>.api`, so give it that name for `--wait-ip` and the lease
  check to find it.

All three sockets are bound only inside a directory that is owner-only. A
missing directory is created with a protected access list for the user,
SYSTEM and Administrators. An existing one must already have that list and
must be owned by the user, and any other is refused before anything is bound.
A socket inherits the list when it is created. Windows has no mode bits to
restrict a socket with, so this list is the control. `hull run` applies the
same check to the directory of `<--gateway-sock>.qemu`, and to the owner of
the socket file when it can read it, before it dials the gateway or hands the
socket to hvi. The end-to-end run checks the directory: its three entries
grant no Everyone, Users or Authenticated Users access.

A socket file that a killed gateway leaves behind is recognised as an AF_UNIX
reparse point. If nothing listens on it, the next start removes it. A path
that holds anything else is refused.

Keep socket paths short. The socket length check uses the 108-byte limit of
`sockaddr_un`, so a long store path can exceed it. Use `--gateway-sock` with a
short path.

Start a gateway, then join a run to it with the flags macOS uses:

```
hull network-gateway --socket D:\hull\run\gw.sock --api D:\hull\run\gw.sock.api
hull run -d --net shared --gateway-sock D:\hull\run\gw.sock --gateway-cidr 10.87.0.10/24 --wait-ip alpine -- /bin/sh -c 'ip addr show eth0'
```

`hull run -d` returns once hvi shows it started: its agent socket exists, or
its log says `lockdown:`. It waits at most 750 ms for that, to catch an hvi
that rejects its command line and exits with an error, and reports the
failure with where its log is. An hvi that exits with code 0 inside the
window is a guest that finished and powered off, and the run is a success.
`--wait-ip` reads the gateway's API socket at `<--gateway-sock>.api`, and
warns when there is none.

The guest takes the static address, the gateway's address as its default
route, and the gateway's DNS. The end-to-end run checked this in the guest: it
had `10.87.0.10/24`, the gateway `10.87.0.1` as its route and name server, and
it fetched a page from `example.com` through the gateway. Stop a gateway with
Ctrl-C or Ctrl-Break in its console. The end-to-end script ends its gateway
with `Stop-Process`. The console path is not part of the script.

`--project` (compose supervision) is not ported.

On Windows, `--gateway-sock` also joins a process instance, as a proxy member.
See [Process isolation](#process-isolation).

## Stopping an instance

`hull stop <id>` ends the guest in stages, inside its `--timeout` budget:

1. The guest agent. hull opens an agent session and runs
   `/run/urunc/urunit 15` with `URUNIT_MODE=signal`. That is urunc's route to
   the guest's PID 1, and it needs nothing from the image. The guest's
   application sees TERM, the guest powers off, and hvi exits by itself. In
   the end-to-end run, an instance that traps TERM stopped in 0.7 s, its trap
   ran, and its log has `guest stopped: SystemOff`.
2. A console event. If the agent session fails, hull warns and sends CTRL_BREAK
   to hvi's console from a short-lived helper (`hull.exe __ctrl-event <pid>`).
   hvi ends the VM at once, with `guest stopped: Requested`. The guest is not
   told, and its ext4 is not unmounted. In the end-to-end run the agent session
   ended with `EOF` on a share instance, and hull stopped it at this stage with
   a warning that the guest was stopped without unmounting its disks.
3. `TerminateProcess` on the recorded pid, when the process is still there
   after the stop budget. hull prints only the generic `timeout ... using
   SIGKILL` warning here. It does not add a warning that the guest was not
   shut down, and it does not use `TerminateJobObject`.

A guest that takes TERM in stage 1 gets half of what is left of the budget to
power off, and stage 2 runs in the other half. The agent session and the
helper are both ended at the end of the budget, so a short `--timeout` is a
short stop even when the agent or the console does not answer.

Stage 2 runs only for an hvi that leads a process group on a console of its
own: a detached run, or a foreground run whose stdin is not a console. The
state file records this as `vmmGroupLeader`. A foreground run with a console
on stdin shares the user's console and group, and CTRL_BREAK sent there would
reach every process on that console, the user's shell among them, so such a
run goes from stage 1 to stage 3. So does a record an older hull wrote.

When the recorded pid names a process this user cannot open, hull cannot tell
whether it is the VM. `hull stop` and `hull rm --force` then fail and leave the
record and the directory alone, `hull ps` leaves the record as it is, and
`hull rmi` counts the image as in use.

A stop channel in hvi that powers the guest off is owed. When it exists, it
replaces stages 1 and 2. `TerminateJobObject` is used on Ctrl-C of a
foreground `hull run`, and to end an hvi that was started but never recorded.
A foreground `hull run` does not receive the console event.

`hull rm --force` ends a running instance with `TerminateProcess`, after
checking that the process is the hvi recorded for it. The check covers the
process creation time and the full image path, as well as the image name
`hvi.exe`. The process is opened once, checked on that handle, and ended
through the same handle, so a pid that is recycled in between is not ended.
`hull stop` ends a process the same way after its stop budget, and passes the
record's start time and image path to the console-event helper, which checks
them again before it sends CTRL_BREAK. Each instance's hvi is in a Job Object named
`Global\hull-<hash of the store root>-<instance id>`, so a stop from another
session finds it. The job of a foreground run kills its hvi when the run ends.
The name can be guessed, and the namespace is shared by every user, so the job
is created owned by the user with access for that user and SYSTEM only. A name
that is already taken fails the run, and a stop or rm uses a job by name only
when the user owns it.

Ctrl-C at a foreground `hull run` whose hvi has a console of its own is passed
on to hvi as CTRL_BREAK through the same helper. Ctrl-C while `hull run -d
--wait-ip` waits for the guest's address ends the wait and leaves the VM
running.

## Exec

`hull exec [-t] [--cwd <dir>] [--user <uid>] [--env K=V] <id> -- <command>`
talks to the guest agent through hvi's `--agent-sock`. The guest command's exit
code is hull's. Without `-t`, stdin is read as a file or a pipe, and stdout and
stderr are separate streams. The end-to-end run checks the exit code (7), the
`--env` and `--cwd` flags, and a piped stdin.

With `-t` and a console, hull puts the console in raw mode, sets virtual
terminal input and output, sizes the guest's terminal from the console window,
follows a resize by polling every 250 ms, and restores the console on every
way out, Ctrl-Break included. Console input is read with `ReadConsoleW` and
decoded by hull, so a leading Ctrl-Z is data. Without `-t` a console stdin is
read in line mode, and Ctrl-Z Enter ends it. When stdout is redirected the
guest's terminal is sized from the console window through `CONOUT$`. The
end-to-end script does not run `exec -t`. Checked
by hand on the same build, `exec -t` with no console on stdin still gives the
guest a terminal: `tty` printed `/dev/pts/0`, `stty size` printed `24 80`, and
the exit code was 0. The interactive console path (raw mode, virtual terminal
modes, resize polling) has not been run against a real console window. The
console unit tests skip when the process has no console, as under ssh, so no
recorded run covers it.

An hvi without `--agent-sock` support leaves `hull exec` with `cannot reach
guest agent`.

## Foreground runs and the console

A foreground `hull run` keeps hull's console modes while hvi runs, and restores
them afterwards. The hvi these notes were taken from (`hvi 0.0.0+gf2b1bff`)
sets and restores the input modes itself. hull's own handling is kept for an
hvi that does not.

## Facts from the bring-up

These were observed on WHP with the hvi above, before the port was written
against them:

- The published kernel boots under hvi with `tsc_early_khz` on the command
  line. The initrd honours the `block:disk0:ext4` and `block:disk1` markers.
- A tar2ext4 lower works as an overlay lower, with owners and modes intact.
  `e2fsck` reports a padding warning on the tar2ext4 output. The kernel mounts
  it without complaint.
- One lower file can be shared by several running VMs, each with its own
  upper. A directory that holds the lower cannot be renamed while a VM runs on
  it. Files below it can be unlinked, so hull refuses to remove an image that
  an instance holds, and does not rely on the OS to refuse.
- A guest reset and a guest power-off both end hvi with exit code 0.
- Boot time varied from about 12 s on an idle host to about 90 s on a loaded
  one, so the tests allow up to 240 s for a boot.
- A share is served by hvi as `\\?\<path>`, so drive paths with backslashes
  work as given.

## Process isolation

`hull run --isolation process` runs an image built for Windows, its index's
`windows/<arch>` entry, as a process on the host, in an AppContainer of its
own with no capabilities and a job object that holds its tree. Its layers
are unpacked into the store, as they are, and never booted. `--exec-host`,
`--volume` and `--allow-loopback-port` work; the last through a relay, since
an AppContainer reaches no host loopback port. See
[process-isolation.md](process-isolation.md#windows-appcontainer) for what
the container denies, the relay, the lifecycle and the limits, all measured
on Windows Server 2025.

The relay does not listen on `127.0.0.1`: ports are one namespace for the
whole machine, and the host's own service holds `127.0.0.1:N`. It listens
on an address of the instance's own in `127.0.0.0/8`.

- Clients in the instance must connect to `$HULL_LOOPBACK_ADDR:N`; the
  variable is set for every process instance, the run's and each exec's.
- `hull inspect` prints the address as `loopbackAddr`. brig builds the
  instance's URLs from that field, which says `127.0.0.1` on macOS.
- A host service bound to a wildcard address, `0.0.0.0:N` or `[::]:N`,
  cannot be relayed: it holds `N` on every loopback address. Bind it to
  `127.0.0.1:N`.

The instance's first process is hull's init, unless `--init none` runs the
command as the first process. The init starts the command in the same job
and AppContainer (see [The init](process-isolation.md#the-init)). `--idle`
runs the init with no command, ignoring the image's entrypoint and cmd, so
the instance stays up for `hull exec` until it is stopped (see
[Idle](process-isolation.md#idle)). With `--exec-host`, `--idle` grants and
pins the `.exe` as a run that runs it does, and runs nothing: `hull run -d
--isolation process --idle --exec-host C:\tools\tool.exe` names no image,
and `hull exec INSTANCE C:\tools\tool.exe` runs it after checking its
sha256.
`--gateway-sock` joins a gateway as a proxy member. The proxy is reached through
the relay, at the instance's loopback address, and `HTTP_PROXY` and the other
proxy variables name it. The proxy applies the gateway's egress policy to each
connection (see
[network-egress.md](network-egress.md#process-instances-on-macos-and-windows)).

## What is not ported

Each of these fails before anything is created or pulled, with the message
shown. This is the complete set of not-ported errors in the code.

- `hull checkpoint`: `hull checkpoint is not ported to Windows yet`
- `hull restore`: `hull restore is not ported to Windows yet`
- `hull prune`: `hull prune is not ported to Windows yet`
- `hull store`: `hull store is not ported to Windows yet`
- `hull compose`: `hull compose is not ported to Windows yet`
- `hull telemetry`: `hull telemetry is not ported to Windows yet`. Telemetry
  is not built into the Windows binary.
- `--unattended` and `--dnt`: `telemetry (--unattended) is not ported to
  Windows yet` and `telemetry (--dnt) is not ported to Windows yet`
- `hull network-gateway --project`: `hull network-gateway --project (compose
  supervision) is not ported to Windows yet`
- `hull run --shared-dir-fd`, `--gui`, `--gui-title`, `--rosetta`,
  `--qemu-path` and `--rootfs-type`: `hull run --<flag> is not ported to
  Windows yet`
- `hull run --hypervisor <name>` for any name other than `hvi`: `hull run
  --hypervisor <name> is not ported to Windows yet`
- A local bundle directory as the image: `hull run with a local bundle
  directory (<path>) is not ported to Windows yet`
- An image that carries its own kernel: `hull run of an image that carries its
  own kernel is not ported to Windows yet`

One refusal is not "not ported". `--no-boot-assets` is refused because a run
on Windows needs a kernel and an initrd from the host. The two annotations that
name them (`ociclient.BootKernelAnnotation` and
`ociclient.BootInitrdAnnotation`) are taken as host paths, as on macOS, and
must be given together; brig passes both for an image that carries no kernel.
With neither, the run boots the published boot assets. Any other
`--annotation` is accepted and merged into the spec's annotations, where
nothing on Windows reads it.

## Environment variables

- `HULL_HVI`: the path to `hvi.exe`. The file must be named `hvi.exe`,
  because hull finds its VMM again by that image name; hull refuses any other
  name. The recorded path is compared with the running process's image after
  the system resolves both, so short names, junctions and `subst` drives do
  not matter. It wins over the file beside `hull.exe`
  and over `PATH`.
- `HULL_TSC_KHZ`: the guest's TSC frequency in kHz, when the platform does not
  supply it. See [The kernel command line](#the-kernel-command-line).

## What was not tested

- Re-pulling an image while an instance runs on it. The code keeps the image
  and warns, as described above, but no run exercised that path.
- Guest-to-guest traffic through the gateway's netstack.
- `exec -t` with a real console window. The end-to-end script runs it without
  one, and the console unit tests skip without a console.
- A stop channel in hvi. It is owed, so stop uses the stages above.
- Whether hvi's lockdown holds against a guest that tries to escape. The
  end-to-end run reads `lockdown: on` in the log and runs guests under it,
  but it does not attack the process. The lockdown does not restrict which
  files hvi can open.
- Stop stage 2, the console event, against an hvi that runs with its lockdown
  on. The run recorded for that stage may predate the lockdown.
- The `windows-unit` CI job. It is written to run `go test` on a hosted Windows
  runner, and it has not run, since this clone is not pushed.
- The features in the not-ported list.
