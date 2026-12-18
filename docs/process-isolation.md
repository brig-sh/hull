# Process isolation

`hull run --isolation process` runs an image as a process on the host. The
default, `--isolation microvm`, boots the image as a virtual machine with its
own kernel. This page is about the process mode. It says what the mode is, when
to pick it, and above all what it does not protect you from.

Read [The boundary](#the-boundary) before you use it for anything you would
put in a VM.

## What the mode is

A process instance has no guest kernel. The image's files and command run as
ordinary processes of the host kernel. Two mechanisms keep them apart from the
rest of your system:

- On macOS, the process runs under `/usr/bin/sandbox-exec` with a profile that
  hull generates for each instance. The profile denies writes outside the
  paths the instance may use, denies reads under your home, `/Volumes` and the
  store, and denies most of the system services a process can reach.
  Everything else is readable (see
  [What macOS denies and what it reads](#what-macos-denies-and-what-it-reads)).
- On Linux, the container runs under `runc`, through containerd, in a user
  namespace of its own when the host can give one. It has containerd's default
  seccomp profile, `no_new_privs`, masked and read-only paths, and AppArmor
  when the host enforces it. Its capabilities are set out in
  [Linux hardening](#linux-hardening-and-what-it-is-not).
- On Windows, the process runs in an AppContainer of its own with no
  capabilities, inside a job object (see
  [Windows: AppContainer](#windows-appcontainer)).

The mode needs no boot assets, because it boots no kernel.

## When to choose it

Choose `--isolation process` for a workload you trust to share your kernel.
Examples are a build step, a test run or a tool you already run on the host and
want to confine a little.

Do not choose it for a workload you do not trust. An agent that runs code it
was given, or an image from a source you have not checked, belongs in a
microVM. A process instance does not stop a kernel bug from turning into a host
compromise.

## The boundary

The process shares the host kernel on every system. This is the one fact the
rest of this page depends on. `hull inspect` prints it as
`"sharedKernel": true` for every process instance.

On macOS, the sandbox does not protect a secret in the environment. Any process
of the same user can read another process's environment through `sysctl`, and
that includes every other process of yours that runs in the sandbox. macOS
27.2 hands it over; 27.0.1 returned it empty in our tests, and that is not
something to count on. A secret passed with `--env` is readable by any of
your processes, sandboxed or not.
Keep secrets out of the environment of a process instance, or put them in a
microVM.

On macOS, a loopback port the sandbox may reach, named with
`--allow-loopback-port`, can be taken by another local process once its owner
is gone. The client then connects to a port that a different process answers.
The client cannot know who answers. Do not send anything sensitive to a
loopback port that another local process could bind. The sandbox allows the
port on `127.0.0.1` only, never on `::1`, so a process that binds `[::1]` on
the port while the owner holds only `127.0.0.1` is not reached from the
sandbox. A client that tries `::1` first for `localhost` is refused there at
once and goes on to `127.0.0.1`.

On macOS, a named POSIX semaphore or shared memory object that a process
instance creates and does not unlink outlives the instance. It stays until
reboot: `hull stop` and `hull rm` do not know its name, so they cannot remove
it. A process instance that creates such objects in a loop fills the system's
table (`kern.posix.sem.max`, 10000 semaphores by default). Until reboot,
`sem_open` with `O_CREAT` then fails with `ENOSPC` for every program of the
host. This is a denial of service only; the objects give the process no read
or write past the profile. hull keeps POSIX IPC open because common runtimes
need it, Python's `multiprocessing` among them.

A kernel bug that an unprivileged process can reach is an escape from the
sandbox. Both kernels have had such bugs, and neither the sandbox nor the container
removes them. A bug in a guest kernel stays inside the VM, unless it is also a
hypervisor escape.

## What macOS denies and what it reads

The profile allows by default, then takes things away. These are denied:

- network: all outbound traffic except the loopback ports named with
  `--allow-loopback-port` and the gateway proxy's port. Nothing listens on
  an IP address at all.
- name lookups. The profile denies `/private/var/run/mDNSResponder` and the
  `mDNSResponder` and `dnssd` mach services, so `getaddrinfo` of any name
  outside `/etc/hosts` fails: the process has no address it could reach
  directly anyway. A name it sends through the gateway's proxy is resolved by
  the gateway, under the gateway's policy. `localhost` still resolves.
- unix sockets, which count as network here, except the instance's own
  (see [Unix sockets](#unix-sockets)). The SSH agent and every other daemon
  socket of yours are out of reach.
- the login keychain, through `SecurityServer`, and the pasteboard.
- the preference domains of yours, through `cfprefsd`, which reads and
  writes them for the caller from outside the sandbox.
- SysV IPC, entirely: shared memory segments, semaphores and message queues,
  those other programs made and new ones alike. A SysV object answers to its
  key across the whole system, and one the process made would outlive the
  instance in one of the system's few slots, so the process cannot create one
  either. POSIX shared memory and POSIX semaphores stay open, so the process
  can use its own (Python's `multiprocessing` needs them). Their names are per
  user, not per instance: a process instance can open a POSIX object another
  program of yours made, if it knows the name. They can also outlive the
  instance (see [The boundary](#the-boundary)).
- `lsopen`, which starts work outside the sandbox through LaunchServices
  (`open -a Calculator` fails), and sending Apple events
  (`(deny appleevent-send)`). On macOS 27.2 an event sent from inside the
  sandbox fails with `procNotFound` (-600), and the live test fails rather
  than skips when one is delivered. `osascript -e 'tell application "Finder"
  to get name'` still prints `Finder`: AppleScript answers an application's
  name from its bundle and sends no event, so that command proves nothing
  either way.
- the raw and block disk devices (`/dev/disk*`, `/dev/rdisk*`) and the
  `.sparseimage` behind a store: they hold the bytes of the closed store.
- bpf devices, `TIOCSTI` on a terminal, mounts and DiskArbitration. An
  `hdiutil attach` may still map an image to a device, but nothing mounts.
- `nsurlsessiond`, which runs downloads outside the sandbox.
- signals to any process outside the sandbox.
- every write, except `/dev/null`, the terminal and descriptors the process
  already holds open.
- the other terminals of yours (`/dev/ttys*`): the process cannot open one.
  It can still name the one it holds, so `tty` and `GPG_TTY=$(tty)` work, and
  it can make a pseudo-terminal of its own through `/dev/ptmx`, as `script`,
  `expect` or a pty library do. Opening `/dev/ptmx` gives the process a
  sandbox extension for the one terminal it made, and the profile opens a
  `/dev/ttys*` node only with that extension.

Reads are closed in three places: your home directory, `/Volumes`, and the
store directory, the whole of it, with its images and crash logs, and the
`.sparseimage` behind it. Your home is the one the user database names for
your account, and also `$HOME` when it names another: a run with `HOME`
pointed elsewhere, as a CI job has it, still cannot read your real home. The
process cannot read another instance's files or your files. Each directory on
the way down stays resolvable, so a `cd` into the instance's home works. The
process cannot list the directories on the way.

Only the store the instance runs from is closed. hull does not know of other
stores, so a second store outside your home and `/Volumes`, as a CI runner
keeps one per job under its work directory with `--store-dir`, stays readable
from a process instance of the first: its instances' home and tmp
directories, its state files, its images and crash logs, and its sparse
image. Keep each store under your home, or give each its own account.

The process reads these, and only these, from the closed places:

- the image's root file system, which hull maps under the store (see
  [Platform and image paths](#platform-and-image-paths));
- the instance's home and tmp directories, which it reads and writes;
- each volume you named with `-v`;
- for `--exec-host`, the binary's own directory with everything below it
  (see [`--exec-host`](#--exec-host)). On Linux the instance gets the binary
  alone, or the directory `--exec-host-dir` names (see
  [`--exec-host` on Linux](#--exec-host-on-linux)).

Everything else outside those closed places is readable as the system allows:
the system paths, the libraries, and any file in a directory that is not one
of the closed ones.

A volume with `:ro` is readable and not writable. Under your home, a `:ro`
volume is read-only because the profile allows it back for read alone. A `:rw`
volume is readable and writable.

Volumes may lie inside one another, at any depth and in any order of kinds:
`-v ~/p -v ~/p/x/ro:ro -v ~/p/x/ro/out -v ~/p/x/ro/out/keys:ro` keeps each
level as its own `-v` says. The profile writes the rules shallowest first, and
Seatbelt takes the last rule that matches, so the deepest volume that holds a
path decides. A rename would carry a read-only level out of the rule written
for its path, so the directories that hold a read-only volume inside a
writable one, and a writable volume inside a read-only one, cannot be renamed
or removed themselves. What is inside them is written as usual. The same path
given as both `:ro` and `:rw` is refused.

Paths are compared as the default APFS volume compares them, without regard
to case, and hull writes each rule in the case the volume stores the name in:
Seatbelt matches the path the kernel resolved, so a rule spelled in another
case would match nothing. `-v ~/code/secrets:ro` under `-v ~/Code` is
read-only, and `-v ~/.HULL/STORE` is the store and is refused.

### Unix sockets

A process instance may bind, listen on and connect to a unix socket under its
own home and tmp directories, and nowhere else. An agent keeps its local IPC
there: Claude Code with `CLAUDE_CODE_TMPDIR=$TMPDIR` serves its messaging
socket under the instance's tmp, which a profile without the allow refused
(`Failed to listen at <tmp>/cc-socks/<pid>.sock`). The profile allows
`network-inbound` (bind and listen) on a local `unix-socket` address and
`network-outbound` (connect) to a remote one, each under those two
directories, as the kernel resolved the path:

```
(allow network-inbound (local unix-socket (subpath "<instance>/home")))
(allow network-outbound (remote unix-socket (subpath "<instance>/home")))
(allow network-inbound (local unix-socket (subpath "<instance>/tmp")))
(allow network-outbound (remote unix-socket (subpath "<instance>/tmp")))
```

Every other unix socket stays denied: the sockets of the host's unsandboxed
agents under `/tmp` (Claude Code's `/tmp/claude-<uid>` and `/tmp/cc-socks`),
the SSH agent and the other daemons of yours, mDNSResponder's, and another
instance's sockets, which lie in that instance's directories. A symlink in
the instance's tmp to a socket elsewhere does not help, since Seatbelt
matches the resolved path, and Seatbelt refuses a hard link to one. The
instance cannot bind a socket elsewhere either, as it writes only its own
directories. The rules match no IP socket, so nothing listens on an address.

### Setuid programs do not run

macOS refuses the exec of a setuid or setgid binary to any process under a
Seatbelt profile, whatever the profile allows:
`sandbox-exec -p '(version 1)(allow default)' /bin/ps` fails with `EPERM`,
while a copy of `/bin/ps` without the setuid bit runs. So `/bin/ps`, `top`,
`login`, `su` and `sudo` fail inside a process instance. A program that calls
them gets the error: Claude Code's `/bin/ps` calls fail, and Claude Code goes
on without them.

### `/var/folders` is not writable

macOS keeps per-user caches and temporary files under `/var/folders`. The
process cannot write there. A tool that writes there without honoring
`TMPDIR` fails. hull sets `TMPDIR` to the instance's tmp directory, so most
tools write to the right place. A tool that hard-codes `/var/folders` does not.

## Linux hardening and what it is not

On Linux, each process instance is a container under `runc`, created through
containerd with these settings:

- containerd's default seccomp profile;
- no capabilities, when the process runs as a user other than root. Root
  in a user namespace, the default, gets the short set listed under
  [User namespace](#user-namespace); root without one gets containerd's
  default capability set;
- `no_new_privs`, so a setuid binary cannot raise its privileges;
- containerd's masked and read-only paths;
- the `hull-default` AppArmor profile, but only when the host enforces
  AppArmor and hull runs as root.

### User namespace

By default, `--userns auto` gives a process instance a user namespace of its
own when the host can map one. Container ids 0 to 65535 map to the 65536 ids
of the invoking user's range in `/etc/subuid` and `/etc/subgid`, so container
uid 0 maps to the first subordinate id of that range, not to the invoking user.
A file the process writes outside a share is owned by a subordinate id on the
host. On a share, only the process's own uid and gid, the image user's, map
to the invoking user; a process that runs as another uid has no mapping
there. All 65536 subordinate ids of the range are in reach of the instance,
and the invoking user through a share; no other host uid is.

The host must give hull all of these:

- a subuid range and a subgid range of at least 65536 ids for the invoking
  user, matched by name or by uid. The name comes from `getent passwd` when
  the host has `/usr/bin/getent`, so a user that SSSD or LDAP serves is
  matched by name too; without getent it comes from `/etc/passwd`;
- a `max_user_namespaces` above zero;
- `mount_setattr`, which Linux 5.12 or later has;
- for each share, a file system that takes id-mapped mounts: ext4, xfs, f2fs
  or vfat on Linux 5.12 or later, btrfs on 5.15 or later, or tmpfs on 6.3 or
  later;
- an image user and group below 65536, which the namespace maps. Under
  `auto`, an image whose USER is 65536 or above runs without a namespace, with
  a notice that names the uid; under `on` it is refused.

The daemon must also be containerd 2 or later, and the runc it runs must be
1.2 or later. hull asks containerd for that runc's version: containerd runs
the `io.containerd.runc.v2` shim, which reports `runc features` from the runc
on the daemon's PATH. The runc on hull's own PATH does not count. Its
snapshotter must report the `remap-ids` capability, or hull must run as euid
0. The image's root file system is remapped through containerd's remapper
labels. Shares and the `--exec-host` binary, or its `--exec-host-dir`
directory, are id-mapped binds.

Container root gets a short capability set: `CAP_CHOWN`, `CAP_DAC_OVERRIDE`,
`CAP_FOWNER`, `CAP_FSETID`, `CAP_KILL`, `CAP_NET_BIND_SERVICE`, `CAP_SETFCAP`,
`CAP_SETGID` and `CAP_SETUID`. A package manager needs these, and a bind below
port 1024 needs `CAP_NET_BIND_SERVICE`. They act only on what the namespace
owns. containerd's default set also has `CAP_NET_RAW`, `CAP_MKNOD`,
`CAP_AUDIT_WRITE`, `CAP_SETPCAP` and `CAP_SYS_CHROOT`, and hull drops them.
A non-root image user gets no capabilities, as it does without a namespace.

`--userns on` refuses a run the host cannot map. `--userns off` runs without
a namespace. Under `auto`, a host that cannot map ids gets the run without one,
described below, with a notice that gives the reason. `hull inspect` prints
`userns` as `on` or `off`, and `usernsFallback` with the reason, which is
`--userns off` when you asked for that.

### Without a user namespace

Without a user namespace, the process's uid is a uid on the host. The
process runs as the user the image names, when that is not root. Otherwise
it runs as the user who ran hull:

- hull run as root through `sudo`: the user `sudo` ran it for, from
  `SUDO_UID` and `SUDO_GID`;
- hull run as another user against a daemon that runs as root: that user;
- hull run as root outside `sudo`: root.

A rootless daemon runs the container in a user namespace of its own, where
uid 0 is the user who started the daemon. A run against it from that user
runs as uid 0 of that namespace, which is that user on the host.

A process that is not root gets no capabilities. It cannot open a raw
socket, so busybox's `ping` fails in it. A process that runs as root on the
host keeps containerd's default capability set.

AppArmor is not applied to a rootless run, so a rootless run has the seccomp
profile and the capability set but not the AppArmor profile.

The Linux mode does not add a separate file system view. The image's root file
system is the container's root, and it is not the host's.

## Windows: AppContainer

On Windows each process instance runs in an AppContainer of its own, with
no capabilities, inside a job object that holds its whole tree. The image
must have a `windows/<arch>` entry, and the process shares the host's
kernel, as on the other systems.

### What the AppContainer denies

hull creates one AppContainer profile per instance, named
`hull.<id>.<8 hex of the store>`, and removes it with `hull rm`. The process
gets the profile's SID and nothing else: no capability, and no loopback
exemption. Measured on Windows Server 2025 (10.0.26100):

- It reads what Windows gives every AppContainer, which is the system's own
  directories (`C:\Windows\System32` and the like), and nothing of yours: not
  your profile, not `C:\Windows\Temp`, not another drive's folders, not the
  store, not another instance's home.
- It reaches no network: `1.1.1.1:443` is refused, and so is every host
  loopback port. A loopback listener inside the same AppContainer is
  reachable, which is what the relay below uses.
- It reaches no AF_UNIX socket but one whose access list names its SID: a
  socket of another program of yours is refused (`WSAEACCES`).
- It cannot open the `NUL` device. A program that starts a child with an
  unset standard stream, as Go's `os/exec` does by opening `NUL`, fails to
  start it; hand the child the parent's own streams instead.

What it may use is given to its SID by access entries, inherited by
everything below the path, and recorded in the instance record (`grants` in
`hull inspect`):

- read and run: the image's unpacked root, the `--exec-host` binary's
  directory, the copy of hull the relay runs from, and each `-v path:ro`;
- read, write and delete: the instance's `home` and `tmp`, and each
  `-v path`.

An entry is never put on a drive root, on a user profile root or on a
directory that holds one, or on the store or a directory that holds it, and
a volume inside the store is refused. A read-only `-v` inside a writable
one is refused too: the entries for one SID add up, so the inner directory
would stay writable. `hull rm` takes every entry back and deletes the
profile. Every run has a profile, and so a SID, of its own, so an entry that
could not be taken back (a path that moved, a failed revoke) is never
inherited by a later run of the same name. Edits of an access list are
serialized across the hull processes on a store, from any logon session,
by a lock on `acl.lock` in the store root. It is not a named kernel object,
which another user could create first and hold: the file is made
owner-only, one owned by another user is refused, and a wait for the lock
gives up after two minutes with an error.

Windows sets `TEMP`, `TMP` and `LOCALAPPDATA` of an AppContainer process to
`<USERPROFILE>\AppData\Local\Packages\<profile>\AC`. hull sets `USERPROFILE`
and `HOME` to the instance's home, so those folders are in the home, and
creates them.

### Mitigations

The process also starts with these process mitigations, chosen so ordinary
command-line tools keep working: heap termination on corruption, bottom-up
ASLR, strict handle checks, legacy extension points disabled, no image loads
from a remote share or with a low mandatory label, and system32 preferred
for image loads. There is no child-process policy, since agents start
children, no prohibition of dynamic code, which a JIT needs, and no win32k
lockout.

### Loopback ports: the relay

`--allow-loopback-port N` reaches the host's `127.0.0.1:N` through a relay in
two halves. Neither is the loopback exemption, which opens every port at once
(measured), and which Windows Firewall rules do not narrow, since the firewall
does not filter loopback.

- The container half is `hull __relay`, run from a copy of hull in the
  instance's `bin` directory, in the instance's AppContainer and job. It
  listens on `<addr>:N` for each allowed port and carries each connection to
  an AF_UNIX socket in the instance's `sock` directory, one per port.
- The host half listens on those sockets, outside the container. Each
  socket's access list names the instance's SID, and nothing else of the
  directory is given. A connection opens with one line naming the port, and
  the host half connects it to `127.0.0.1:N` only when the line names its
  socket's port. A foreground run serves it in hull itself; a detached run
  leaves `hull __process-host` behind for it (see below).

`<addr>` is not `127.0.0.1`. Ports are one namespace for the whole machine,
so the container half cannot listen on `127.0.0.1:N` while the host's own
service holds it, and that service is the one it is there to reach
(measured: the bind fails). Each instance gets an address of its own in
`127.0.0.0/8`, from a hash of its name, whether it allows ports or not.

- A client in the instance must connect to `$HULL_LOOPBACK_ADDR:N`. A client
  that connects to `127.0.0.1:N` is refused, as every host loopback port is.
- `hull inspect` prints the address as `loopbackAddr`, as it prints
  `127.0.0.1` on macOS, and brig builds the URLs it hands the instance from
  that field, so the same caller works on both.
- A host service that listens on a wildcard address, `0.0.0.0:N` or
  `[::]:N`, holds `N` on every loopback address, so the relay cannot listen
  for it and the run fails, naming the port. Bind the service to
  `127.0.0.1:N` to relay it.
- The proxy of a gateway member (`--gateway-sock`) is reached through the same
  relay, at the instance's loopback address, on a port of its own. The proxy
  variables name that address.

### Lifecycle on Windows

Each instance has a job object, `Global\hull-<16 hex of the store>-<id>`,
owned by you and closed to other users, that kills every process in it when
its last handle closes. The command, each `hull exec`, the relay and the
command's children are all in it.

- A foreground run holds the job itself. When the command ends, hull
  terminates the job, which ends whatever the command left.
- A detached run (`-d`) starts `hull __process-host <id>` in the job and
  outside the AppContainer. It holds the job open, serves the host half of
  the relay, waits for the command to end, records the exit, and terminates
  the job, itself with it.
- The first process is hull's init, which runs from the copy of hull in the
  instance's `bin` directory, unless `--init none` runs the command as the
  first process. See [The init](#the-init).
- `hull stop` terminates the job, waits up to `--timeout` for its processes
  to go, and records the instance stopped. `hull rm` refuses a running
  instance, and `hull rm --force` stops it first; then it takes back the
  access entries and deletes the profile.
- `hull exec` runs the command in the instance's AppContainer and job, with
  the instance's environment, after checking an `--exec-host` binary's
  sha256 again. `--user` is refused unless it names you.
- `hull ps` shows `process` in the ISOLATION column, and `hull inspect`
  prints the boundary's mechanism as "a host process in an AppContainer
  with no capabilities, its tree held by a job object".

Output to a console goes through the same guest output filter as a
microVM's. The command never holds hull's console: it starts on a console
of its own that has no window, its output reaches a console through a pipe
that hull filters, and a console input is copied to it through a pipe, so it
can neither write keystrokes into the buffer your shell reads next nor open
`CONOUT$` to write around the filter. A detached run's output goes to the
instance's log, which `hull logs` reads.

### Images, `--exec-host` and volumes on Windows

hull pulls the index's `windows/<arch>` entry, and an image without one is
refused with the platforms its index has. The layers are unpacked as they are
into the image's `rootfs` directory in the store: the files under a Windows
layer's `Files/`, or the whole of a plain tar; registry hives are skipped,
and so are symbolic links, which NTFS makes only with a privilege. Each path
the image names, `C:\app\run.exe` or `/app/run.exe`, is read under that
root, as on macOS; a bare command name is looked up on the image's `PATH`,
mapped under the root, and then on yours.

`--exec-host C:\path\tool.exe` runs a host `.exe` in place. hull records its
sha256 and checks it before the start and before every exec, and refuses a
binary in the store or in a read-write volume, or one reached through a link.
With `--idle` the binary is granted and pinned the same way but does not run,
and `hull exec` runs it (see [Idle](#idle)).

`-v C:\path`, `-v C:\path:ro` and `-v C:\path:C:\path` name a host directory
the process may use at its own path. A destination other than the source,
a path through a link, a drive root, your profile root and the store are
refused.

`--mem` and `--cpus` are refused: a process instance on Windows has no limit
yet. So are `--net` other than `none`, `--gateway-cidr`, `--hostname`,
`--add-host`, `--annotation` and the other VM flags.

### What the AppContainer does not cover

- The process shares the host kernel. A kernel bug an AppContainer process
  can reach is an escape.
- Named objects: the process has a namespace of its own for the objects it
  creates, but a named object another program created with an access list
  that admits ALL APPLICATION PACKAGES is reachable.
- Your other processes are not confined. A program of yours outside the
  container can open the instance's processes, write its home, and connect
  to the relay's sockets, as it can any of your files.
- Anything Windows grants ALL APPLICATION PACKAGES is readable, which is
  most of `C:\Windows` and `C:\Program Files`.

## Network

A process instance has one of three network modes.

- `--net none`, the default on both systems: no network device. On macOS
  that means no IP network at all, except the loopback ports named with
  `--allow-loopback-port`.
- `--net shared` on Linux: the container joins a CNI network, as it does
  under the microVM mode.
- `--gateway-sock` with `--gateway-cidr` and `--net shared` on Linux: the
  container joins a `hull network-gateway`, through a tap device. The hook
  that runs when the container starts creates the tap in the container's
  network namespace, with the static address, the gateway as default route and
  resolver. It hands the tap to the gateway, and the gateway pumps the same
  Ethernet frames it gets from a VM. Egress rules apply unchanged. Creating the
  tap needs `CAP_NET_ADMIN`, so this works only for a root hull and a root
  daemon. When the container stops, the hook deletes the tap and the gateway
  forgets the member. The tap's descriptor, which the gateway holds, is
  opened in the host's namespace, not the container's, so it does not keep
  the container's namespace alive: should the delete fail, the kernel deletes
  the tap when that namespace goes. See [networking.md](networking.md) and
  [network-egress.md](network-egress.md).

On macOS and Windows, a process instance joins a gateway as a proxy member.
It takes `--gateway-sock` alone, and it has no address on the gateway's
subnet, so `--gateway-cidr` and any `--net` value other than `none` are
refused. The connection that keeps the member on the gateway is held by
hull's init on macOS, so `--init none` cannot be combined with
`--gateway-sock` there. On Windows hull holds it for a foreground run, and
`hull __process-host` for a detached one, so `--init none` is accepted.

The member, and the proxy's listener with it, lives as long as that
connection: the instance's whole life, not one request. The loopback port the
sandbox or the relay allows is the listener's, so the instance must not
outlive it, or another local process could take the port and the instance
would reach it. When the gateway ends the member, because it exits, restarts
or drops the connection, the holder stops the instance:

- On macOS the init kills the command's group and then every process of its
  sandbox, itself included, with `kill(-1)`. The profile lets a process
  signal its own sandbox alone, so nothing else of yours is touched. The
  instance ends killed by `SIGKILL`, after the init writes the reason to its
  stderr. A `hull exec` running in the instance sees the init gone and stops
  every process of the instance, its own command included. A process an
  earlier exec left behind in a sandbox of its own is not reached until
  `hull stop` or `hull rm`.
- On Windows hull, or `hull __process-host`, terminates the instance's job,
  with exit status 125, which ends every process in it. A foreground run
  then fails, naming the gateway. So does `hull run -d` when the gateway
  ends the member before the command has started: the run removes the
  instance, and nothing is left running or recorded.

hull checks the control socket before it joins: the socket must be a socket
that you or root own, in a directory that you or root own and that nobody
else may enter. The gateway's reply names the port the sandbox allows, so a
socket someone else served would let them pick it.

The gateway runs an HTTP proxy for the instance. hull sets `HTTP_PROXY`,
`HTTPS_PROXY` and their lowercase forms to the proxy's address. It sets
`NO_PROXY` to the instance's loopback address and `localhost`. The proxy's
address is `proxyAddr` in `hull inspect`. The gateway applies its egress policy
to each connection the proxy opens. Traffic that does not use the proxy is
still denied. See
[network-egress.md](network-egress.md#process-instances-on-macos-and-windows).

### Loopback ports

A client in a process instance reaches an allowed loopback port at
`$HULL_LOOPBACK_ADDR:<port>`, not at a literal `127.0.0.1`. On macOS the
address is `127.0.0.1`: the profile allows the named ports on the host's own
IPv4 loopback, and not on `::1`. hull sets `HULL_LOOPBACK_ADDR` in the
command's environment and in every `hull exec`'s, and `hull inspect` prints
the same address as `loopbackAddr`, which is what a caller such as brig
builds the instance's URLs from. On Linux the container has a network of its own, through CNI or
a gateway, and neither is set.

## Volumes

On macOS, `-v` (or `--volume`) names a host directory the process may use at
the same path. The forms are `/path`, `/path:ro`, `/path:rw`, and the same with
the destination repeated, such as `/path:/path:ro`.

There is no chroot. The process sees the host's file system at the host's
paths, so a destination other than the source is refused. The source must be
an absolute path. A symbolic link at or below the first directory you can
write to is refused, and so is a path inside the store, and a volume that is
or holds your home, `/Volumes` or the store.

A read-write volume must be under your home or `/Volumes`. The profile denies
every write and gives writes back only under those closed places, so a `:rw`
volume elsewhere, such as `/opt/work`, is refused rather than run read-only.
A `:ro` volume elsewhere is accepted, and is readable as the rest of the
system is.

A tool installed under your home is closed with it: Xcode in
`~/Applications`, Homebrew in a prefix under your home, pyenv, nvm, rustup or
a virtualenv. A process instance that runs one needs the tool's directory as a
`:ro` volume, such as `-v ~/Applications/Xcode.app/Contents/Developer:ro`, or
the exec fails with `Operation not permitted`. Run it by its real path: the
shims in `/usr/bin`, `/usr/bin/python3` among them, look the tool up with
`xcrun`, which keeps its cache under `/var/folders`. `python3 -c 'import
sys; print(sys.executable)'`, run outside the instance, names the interpreter.

On Linux, `--shared-dir /host/path:/guest/path[:ro|rw]` binds a host
directory into the container, as it shares one with a microVM. In a user
namespace, the bind is non-recursive and id-mapped: the files keep their
owners, and the process's own uid reads as the invoking user on the host. The mounts below
the host directory are not part of the share. Under `sudo`, the files it makes
in a share belong to you.

Without a user namespace, the process uses the share as its own uid, which is
a uid on the host (see [Linux hardening](#linux-hardening-and-what-it-is-not)).

A process that would run as root on the host takes no share. With no user
namespace, it could write any of the host's files through the share. Such a
run is refused before anything is created, with the reason. This is the
case of root's hull outside `sudo` with an image that names root or no user.
Run hull through `sudo` from the account that should own the files, or as
that account, or use an image whose `USER` is not root.

Without a user namespace, `hull exec --user 0` (or `--user root`) is refused
in a process instance that has shares. An exec without `--user` runs as the
instance's user.

Without a user namespace, a share is a recursive bind, so the mounts below the
host directory are in the share too. A `:ro` share is read-only all the way down: hull asks runc to
make the whole tree read-only (`rro`), which needs `mount_setattr(2)`, Linux
5.12 or later. On an older kernel a `:ro` share with no mount below it stays
plain read-only, and one with mounts below it is refused, naming them.

`hull version --json` reports `capabilities.run.processShares` as true. A
hull without the key refuses `--shared-dir` for a process instance on Linux.

## Platform and image paths

On macOS, hull pulls the image's `darwin/<arch>` entry from the image index.
The arch is the one hull runs under, so `darwin/arm64` on Apple silicon. An
image without that entry is refused with an error that lists the platforms
its index carries, so you can see which image to use. The image config must
also name an OS and an architecture, or the run is refused.

There is no chroot. The image's root file system lives under the store's
image directory, and hull maps each path the image names under that directory:

- an absolute entrypoint or command is read under the image's root;
- a relative command is found on the image's `PATH`, which hull maps under the
  root, followed by your host `PATH`;
- the image's `WorkingDir` is used when it is a directory in the image or a
  volume's path. Otherwise the instance's home is used.

The entrypoint or the command must exist in the image. An absolute path that
is not in the image fails to start. A bare name is looked up on the image's
`PATH` first and then on the host's.

Use `--exec-host` (below) to run a binary from the host instead.

## `--exec-host`

`--exec-host PATH` runs a host binary under the instance's sandbox profile. On
macOS and Windows it runs instead of an image (see
[Windows: AppContainer](#windows-appcontainer)). On Linux it runs inside the
image (see below). It works only with `--isolation process`. hull
runs the binary where it is, by its real path, so a binary that loads its
libraries through `@rpath` or `@loader_path`, as Homebrew's `node` or a JDK's
`java` do, finds them beside it. hull records the real path and the binary's
sha256, and computes the digest again before the process starts and before
every `hull exec`, and refuses to go on if it changed.

The instance must not be able to change the binary, so hull refuses a binary
the instance could write, or whose directory, or any directory above it, the
instance could write: one inside the store, which holds the instance's own
home and tmp, and one inside a read-write volume. A binary in a `:ro` volume,
or beside a read-write volume rather than in it, runs. The digest check is
what guards against a change made from outside the instance, by you or by
another program of yours, between the run and an exec; it does not close the
moment between the check and the exec itself.

When the binary sits under a closed place, such as your home, hull also opens
its directory, with everything below it, for read, so the binary and a file
or library it names by a path beside its own open. Mind which directory that
is: `--exec-host ~/Downloads/tool` makes all of `~/Downloads` readable to the
process. A directory that is your home itself, or holds the store, is
refused; put the binary in a directory of its own.

Put `--` before the binary's arguments, so hull does not read them as its own
flags. With `--idle` the binary does not run: hull's init idles, and the
binary runs through `hull exec` (see [Idle](#idle)).
The host binary has no image, so it sees the host's `PATH` and the host's
root file system, as far as the profile allows.

### `--exec-host` on Linux

On Linux the binary runs inside an image, which is still the first argument:

```
hull run -d --isolation process --exec-host /opt/tool/bin/tool IMAGE -- --flag
```

The image's entrypoint and command are ignored, and the binary runs with the
arguments after `--`. hull binds the binary alone read-only at its real path,
a bind of the one file, so nothing else of its directory is in the container.
The image must provide the userland the binary needs, since the binary runs in
the image's root file system: build it static, or against a libc the image
has.

A binary that loads libraries or files from beside it needs its directory.
`--exec-host-dir DIR` binds `DIR` read-only at its real path instead, and `DIR`
must hold the binary:

```
hull run -d --isolation process --exec-host /data/tool/bin/tool \
  --exec-host-dir /data/tool IMAGE -- --flag
```

The instance sees all of `DIR`, so hull refuses a directory that would show it
more than the tool. `DIR` is refused when it is `/`; when it is or is under
`/bin`, `/sbin`, `/lib*`, `/usr`, `/etc`, `/boot`, `/dev`, `/proc`, `/sys`,
`/run`, `/var`, `/srv`, `/mnt`, `/opt` or `/tmp`; when it is, holds or is under
a user's home directory: every home `getent passwd` enumerates and
`/etc/passwd` lists, `$HOME`, and the homes of the user `sudo` ran hull for and
of the user hull runs as, each looked up through `getent passwd`, so an SSSD or
LDAP user's home counts even when that source does not enumerate its users;
and when it overlaps hull's or containerd's state. A user whose home is `/`
counts only for `/` itself. hull checks the path you give and its real path,
with the links resolved, by the same rules. A read-write share that holds
`DIR` or its mount point, a read-write share whose source lies inside `DIR`,
which would let the instance change files the binary loads, and a share that
would sit under `DIR` are refused too. `--exec-host-dir` is Linux only: on
macOS and Windows the instance reads the binary's directory already, and
`hull run` refuses the flag there.

hull records the binary's sha256 in the instance's labels. It checks the
digest when the run starts and at every `hull exec`, and refuses to go on when
it changed. A change does not stop a running process. The next run or exec
refuses it.

With `--idle` the image is still the first argument, and nothing follows it:
the binary, or `DIR`, is bound and pinned as above, hull's init idles, and
`hull exec` runs the binary:

```
hull run -d --isolation process --idle --exec-host /opt/tool/bin/tool IMAGE
hull exec INSTANCE /opt/tool/bin/tool --flag
```

A binary in hull's or containerd's state, which holds the instance's own
root file system, under a read-write share, or where a read-write share would
hold its mount point is refused, with the reason. containerd's state is
`/var/lib/containerd` and `/run/containerd`, and the directories the daemon
reports once hull has reached it: the root of its content store and
metadata, each snapshotter's root, and the state directory of its `--state`
or its configuration file. A daemon run with a root or a state elsewhere is
covered too. The `--exec-host-dir` directory may not overlap any of them.

## The init

The first process of a process instance is hull's init, or the command
itself, as `--init` says. The init reaps the processes that end under it,
forwards signals to the command and exits with the command's status. With no
command, it stays up until it is told to stop, so a run with no command keeps
the instance up.

`--init` takes four values:

- `auto`, the default, picks hull's init when hull's binary can run as the
  init. Otherwise it runs the command as the first process and prints a
  notice. With no command and no usable init, the run fails. `auto` never
  picks urunit.
- `hull` requires hull's init. The run fails when hull cannot serve as one.
- `none` runs the command as the first process. A run with no command is
  refused. On macOS, `none` cannot be combined with `--gateway-sock`, since
  the init holds the gateway connection. On Windows `none` is accepted, and
  the command is the instance's first process.
- `urunit` runs the image's urunit as the first process. urunit reboots the
  instance when its app exits, and it exits with status 1 whatever the app's
  status was. It cannot stay up without an app, so a run with no command is
  refused. Only Linux images that ship urunit use it.

Where the init runs depends on the system:

- On Linux, hull's binary is bind-mounted read-only at `/dev/.hull-init` in
  the container, and runs as PID 1 under runc. It must be static, which is why
  `make linux` builds with `CGO_ENABLED=0` (see [build.md](build.md)), and
  executable by the instance's user as the instance sees the file: in hull's
  user namespace by others, and under a rootless daemon by the owner only for
  the daemon's root and only when the daemon runs as the file's owner. A
  read-write share at `/dev` or `/`, or at `/dev/.hull-init` or
  `/dev/.hull-init-status`, is refused: runc would make those mount points in
  the share's host directory.
- On macOS, the init runs inside the Seatbelt profile, from hull's own binary.
  That binary must sit outside the places the sandbox closes: your home,
  `/Volumes` and the store. A binary under one of them is refused when the
  run needs the init, with `hull's binary <path> is under <dir>, which a
  process instance's sandbox closes, so it cannot run as the instance's init;
  install hull outside it, in /usr/local/bin or with Homebrew`, after a prefix
  that names the reason (`--init hull:`, a run with no command, or
  `--gateway-sock`). Otherwise the command runs without the init, and hull
  prints this notice on stderr: `hull: <path> is under <dir>, which a process
  instance's sandbox closes; the command runs without hull's init`.
  `hull version --json` reports `capabilities.run.processInit` false for
  such a binary.
- On Windows, the init runs from the copy of hull in the instance's `bin`
  directory. It starts the command with inherited handles, so the command
  shares the instance's job and AppContainer.

On Linux and macOS, the init forwards `SIGTERM`, `SIGINT`, `SIGHUP`,
`SIGQUIT`, `SIGUSR1`, `SIGUSR2` and `SIGWINCH` to the command's process
group. On Windows, it waits for the command and forwards nothing. The job
object holds the command's processes.

When the command ends, the init exits with its status. A command killed by a
signal exits with 128 plus the signal number. A command that cannot be found
exits 127, and one that cannot be run exits 126. The init exits 125 when it
fails, and when the gateway ends the instance's proxy member (on macOS the
instance then ends by `SIGKILL`, see [Network](#network)). With no command,
the init exits 0 on `TERM`, `INT`, `HUP` or `QUIT` on Linux and macOS, and on
an interrupt on Windows. On Windows `hull stop` and `hull rm --force`
terminate the instance's job with status 1, so the instance's recorded exit
status is 1 after a stop, with a command or without.

On Linux and macOS, when the init owns the terminal, the command is the
terminal's foreground group. A `^Z` stops it, and the init continues it, since
nothing else could. A command stopped by `SIGTTIN` or `SIGTTOU` touched the
terminal while another group was in front, one a descendant put there and
left: the init gives the foreground back to the command's group and then
continues it. When the init does not own the terminal, or cannot give it
back, it leaves the command stopped and says so on stderr, rather than
continuing it into the same stop again and again.

On Linux, a command the init cannot execute fails the run, as it does
without the init, when runc's start fails: `hull run` exits non-zero with the
init's reason, such as `the command did not start: nosuchcmd: command not
found`, and removes the instance. The init reports through a FIFO that hull
makes in the log's directory and binds at `/dev/.hull-init-status`: whether it
executed the command, or that it idles without one. hull waits for that line
before it reports the instance started. On macOS and Windows hull resolves the
command before the process starts, so a missing one fails the run there
already: on macOS, the command must be an executable file, by its path, or
in a directory of the instance's PATH for a bare name, and a detached run
fails rather than report an instance that exits 127.

### Idle

`--idle` runs hull's init with no command, whatever the image names. The
image's entrypoint and cmd are ignored, as if it named none, so the instance
stays up until it is stopped, and `hull exec` runs in it as usual. A stop
ends it at once: the init exits 0 on `TERM`, and on Windows the job ends it.
It suits an image whose command would exit, or do work the caller does not
want, when all the caller wants is a sandbox to exec into.

With `--exec-host`, `--idle` keeps the binary for `hull exec` and runs
nothing: hull binds the binary as it would for a run that runs it, the file
alone or its `--exec-host-dir` directory on Linux, read-only and id-mapped
in a user namespace, and its directory opened for read on macOS and
Windows. It records the binary's sha256, and checks it before every
`hull exec`, which refuses a binary that changed, whatever command the exec
runs. On Linux the image is still the first argument; on macOS and Windows
an `--exec-host` run names no image:

```
hull run -d --isolation process --idle --exec-host /opt/tool/bin/tool IMAGE   # Linux
hull run -d --isolation process --idle --exec-host /opt/tool/bin/tool         # macOS
hull exec INSTANCE /opt/tool/bin/tool --flag
```

`--idle` needs hull's init, so it goes with `--init auto` or `--init hull`.
These are refused before anything is pulled: `--idle` without `--isolation
process`, with a command after the image, with arguments for the
`--exec-host` binary, and with `--init none` or `--init urunit`. A hull that cannot run as the init refuses
`--idle` too, with the reason it cannot: on Linux a hull that is not static,
or that the instance's user cannot execute, and on macOS a hull under a root
the sandbox closes, with the message a run with no command gets.
`capabilities.run.processIdle` in `hull version --json` is true exactly when
`capabilities.run.processInit` is, and so is
`capabilities.run.processIdleExecHost`, which says `--idle` takes
`--exec-host`. `hull inspect` prints `"idle": true` for the instance, beside
`"init": "hull"`, and the binary's path and sha256 in `source`.

## Lifecycle

Every process hull starts for an instance, the run's and each `hull exec`'s,
leads a session of its own, and so a process group, whose ID equals its
process ID. None of them holds your terminal.

A detached run (`-d`) starts the process in a session of its own as well, so
it has no controlling terminal: once `hull run -d` returns, the instance
cannot write to or read from the terminal it was started at. Its output goes
to the log file.

A foreground run on a terminal, with stdin and stdout both terminals, gets a
pseudo-terminal of its own, as `ssh` or `docker run -it` give one. hull puts
your terminal in raw mode, passes what you type to the pseudo-terminal, and
passes what the process prints back through the same filter that microVM
output goes through: OSC 52 clipboard reads and writes, DCS strings and the
queries a terminal answers into its input are dropped (see
`HULL_TERMINAL_FILTER` in [cli.md](cli.md)). A change of window size is passed
on. The process's group is the foreground group of its pseudo-terminal, so a
Ctrl-C or Ctrl-Z you type reaches the process, not hull, and the program
decides what to do with it. hull never changes which group holds your
terminal, so the other commands of a pipeline that hull is part of, a pager
such as `less` after it, keep the terminal. hull restores your terminal's modes
when the process ends.

When stdin and stdout are not both terminals, there is no pseudo-terminal.
Each stream that is a terminal goes through a pipe that hull copies: output
through the same filter, and your input as the terminal's line discipline
hands it over. A stream that is not a terminal is handed to the process as it
is. Ctrl-C then reaches hull, which stops the whole tree.

hull itself stays an ordinary job of your shell. Started in the background
(`&`) on a terminal, it stops as soon as it would set the terminal's modes or
read it, as any job does, and `fg` brings it back with the terminal. Stopped
with SIGTSTP (`kill -TSTP`), it gives the terminal its modes back before it
stops, and `fg` resumes it in raw mode. A signal that reaches hull itself,
SIGINT, SIGQUIT, SIGTERM or SIGHUP, was sent to hull by something else, a
supervisor or `timeout`, and stops the whole tree. When the process ends,
what it left behind is stopped with it: a background child that ignores
SIGINT, a command a `hull exec` started.

`hull stop` works on the instance's tree, which hull finds in four ways: the
run's process, the members of its group, each command a `hull exec` started
and the members of that one's group, and every process of yours that runs in
the instance's sandbox. The kernel answers for the last one, not the
environment, which a process can clear. Before the first process starts, the
run writes an empty marker file in the instance directory, named after a
random value the record keeps, and the profile lets the process read that one
file. The store is closed to every instance, so no other instance's profile
allows it. For each process of yours, hull asks the kernel (`sandbox_check`)
whether it runs in a sandbox, whether that sandbox lets it read the marker,
and whether it denies the instance's `profile.sb`. The last check keeps out a
sandbox that allows the whole directory: those of `cfprefsd` and `secd` on
macOS 27 allow reading under `/private/tmp`, where a store may be. A process
cannot leave its sandbox or change its profile, so a daemon that forked,
called `setsid`, cleared its environment and lost its parent is still found.
A group whose leader has exited counts only its members that run in the
instance's sandbox, since its ID may since have gone to another job. The
run's process and each exec's command are also found by their process ID
and start time, which covers the moment after `sandbox-exec` starts and
before it applies the profile to itself.

`hull stop` sends SIGSTOP to each of those processes and to each of their
descendants, then sends SIGKILL to each one it still knows, and then waits up
to `--timeout` for them to go. It reports any process that survives, so you
can see what is still running. It reports the survivors as an error. A
record that says stopped is not taken at its word: `hull stop` stops a
process instance whose processes are still running whatever the record
says, and so does a retried stop after one that left survivors.

`hull rm` refuses a running instance and removes nothing. `hull rm --force`
removes a running instance. The process may set file flags (`chflags uchg`)
on what it writes; `hull rm` clears them before it removes the directory. A
record still at `starting` with no process ID counts as running, as a
microVM's does: the run may have died between starting the process and
recording it. `hull stop` marks such a record stopped after it has looked for
the processes. A run holds a lock in the instance directory from its
`starting` record until the record names the process, and a stop takes the
same lock, so a stop that lands in that moment waits for the process ID and
then stops the process, and a run that a stop marked first starts nothing.

`hull exec` runs a command under the same profile, in the instance's home.
`--user` is refused unless it names you. The command gets the environment
that hull builds for the instance, with any `--env` you give it on top (see
[Environment](#environment)). In an image instance, `--cwd` names a directory
in the image, as the image's `WorkingDir` does, unless it is at or under a
volume's path. An exec holds the instance's start lock from its check that
the instance runs until it has recorded the command's process ID, so a
`hull stop` either comes first and the exec refuses, or finds the command.

The exec's streams reach your terminal as a foreground run's do: on a
pseudo-terminal of its own when stdin and stdout are terminals, through
filtered pipes for any other stream that is one. A signal that reaches hull,
a Ctrl-C typed without a pseudo-terminal among them, is passed on to the
command's group. When any of its streams is a
terminal, what the command leaves is stopped when it ends, as for a foreground
run: what is left of its group, and every process that runs under the exec's
own marker. Each exec runs under the instance's profile with an allow of one
more marker file added, which hull writes beside the instance's and removes
when the exec ends, so its processes are in the instance's sandbox too and
`hull stop` finds them as it finds the run's. That includes a child that left
the group with `setpgid` or `setsid`, cleared its environment and was adopted
by launchd. The marker is the exec's alone, so the end of one exec does not
stop what another exec or the run of the same instance left. Such a child
cannot read what you type either: when the command ends, the kernel takes its
pseudo-terminal from every process that still holds it. With every stream
redirected, a command
the exec leaves running in the background belongs to the instance until
`hull stop` or `hull rm --force` finds it.

`hull logs` reads the log file of a detached run. A foreground run has no log
file.

hull runs the process through `/bin/sh -c`, which enters the working
directory, sets the command's environment and then runs the command with
`exec`. `/bin/sh` is whichever shell `/var/select/sh` names, bash or dash, so
the command is run with a plain `exec "$@"`, and a command whose name starts
with `-` is refused.

### Environment

`sandbox-exec` starts before the profile applies, so nothing of the
workload's environment reaches it: hull starts it with `PATH` set to the
system directories, `HOME` and `TMPDIR` set to the instance's, and `LANG`, and
nothing else. A variable that the loader or `libmalloc` honors at startup,
such as `DYLD_INSERT_LIBRARIES` or `MallocStackLogging`, would otherwise act
on the launcher, outside the sandbox. The command's own environment is set
inside the sandbox, by the `/bin/sh` that runs the command, from a file hull
writes in the instance directory and unlinks before the process starts. The
values never appear in any process's arguments.

The command gets the variables of yours that hull passes on (`PATH`, `TERM`,
`COLORTERM`, `LANG`, `TZ`, `USER`, `LOGNAME`, `SHELL`, every `LC_*`), `HOME`
and `TMPDIR` in the instance, then the image's `Env` with its `PATH` mapped
into the image, then each `--env` and `--env-fd`, and last `HULL_LOOPBACK_ADDR`, which
neither the image nor `--env` can replace. `DYLD_*` and `LD_*`
variables pass like any other: they reach the sandboxed command only, and
dyld honors them there unless the command is a system binary, from whose
environment dyld removes them. The shell sets each variable, so a name it
cannot set, one that is not letters, digits and `_` or that starts with a
digit, is refused when you give it with `--env` and left out, with a warning,
when the image gives it. A variable that the shell keeps read-only, as bash
keeps `UID`, keeps the shell's value.

## What `inspect` prints

`hull inspect` prints `isolation`, `boundary` and `source` for every
instance. For a process instance, `boundary` names the mechanism and
`sharedKernel` is `true`. `source` is the image digest, or the host binary's
path and sha256 for `--exec-host`. A process instance on macOS also has
`loopbackAddr`, `127.0.0.1` (see [Loopback ports](#loopback-ports)). See
[cli.md](cli.md#json-output).

`hull ps` shows the mode in an ISOLATION column.

## What is refused

`--isolation process` refuses the flags that only make sense for a VM. On
macOS these are `--hypervisor`, `--qemu-path`, `--rootfs-type`, `--gui`,
`--rosetta`, `--shared-dir`, `--shared-dir-fd`, `--add-host`, `--annotation`,
`--no-boot-assets`, `--wait-ip`, `--hostname`, and `--mem` or `--cpus`, since
macOS has no cgroup to enforce them. `--platform` is accepted only when it
names the Mac's own platform.

On Linux, `--hypervisor`, `--no-boot-assets`, and any `--annotation` under
`com.urunc.unikernel.` are refused, because runc reads no urunc annotation.
So are a `--mem` or `--cpus` of 0 or less, and `--shared-dir` for a process
that would run as root on the host, in a run without a user namespace (see
[Volumes](#volumes)). `--userns on` refuses a host that cannot map ids, and
`--init urunit` and `--init none` need a command. `--exec-host` refuses a
binary in hull's or containerd's state, under a read-write share, or where a
read-write share would hold its mount point, and `--exec-host-dir` refuses
what [`--exec-host` on Linux](#--exec-host-on-linux) lists.

On macOS and Windows, `--init urunit` is refused, and on macOS so is
`--init none` with `--gateway-sock`. On every system `--idle` is refused
with a command, with arguments for the `--exec-host` binary, and with an
`--init` other than `auto` or `hull` (see [Idle](#idle)). `--gateway-cidr` is refused, and so is any `--net` value other
than `none`.

On Linux a process instance runs under cgroup limits whether or not you give
`--mem` and `--cpus`: their defaults, 512 MiB and one CPU, the size of a
microVM's guest, apply when they are not given, and a value of 0 or less,
which would turn a limit off, is refused. The memory limit covers swap too:
memory plus swap is set to the same value, so the process gets no swap
beyond it. Its pids cgroup also holds it to 4096 processes and threads, so a
fork bomb does not fill the host's process table.

`hull checkpoint`, `hull restore` and `hull compose` refuse a process
instance by name. Compose has no `--isolation` flag, and `x-isolation: process`
is refused in a compose file.

Telemetry reports the backend as `process` at start and end. The VM backend
names are unchanged. See [telemetry.md](telemetry.md).
