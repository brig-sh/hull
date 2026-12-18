# CLI reference

`hull <command> --help` is the authority. This page is the same information in
one place, with the defaults written out.

```
hull [global options] <command> [command options] [arguments]
```

## Global options

These are accepted on every command and subcommand.

| Option | Default | What it does |
|---|---|---|
| `--debug` | off | enable debug logging |
| `--store-dir <dir>` | `~/.hull/store` | where images, instances and boot assets live. A complete isolation boundary |
| `--unattended` | off | skip the telemetry consent prompt. **Telemetry stays on.** Combine with `--dnt` to opt out |
| `--dnt` | off | record a telemetry opt-out, persisted. Same effect as `DO_NOT_TRACK=1` |
| `--help`, `-h` | | show help |
| `--version` | | print the version and the build behind it; the same line as `hull version` |

Every build has the flag, a plain `go build` included: the version is what the
Go toolchain derived from the checkout, not a string stamped at link time. See
[build.md](build.md#what-hull-version-reports)
for the one build that reports `dev`.

## Commands

On Windows the set is smaller, and every command that is not ported names
itself when run. See [hull on Windows](windows.md#what-is-not-ported).

There are nineteen top-level commands. On macOS, `network-gateway` is the only
hidden one: it does not appear in `hull --help`, but it runs and prints its own
help when named. On Linux, `internal` is hidden in the same way: it holds the
OCI hook that attaches an instance to its network. No flag anywhere in the tree
is hidden.

| Command | What it does |
|---|---|
| `pull <image>` | pull an OCI image into the store |
| `run <image> [cmd...]` | create and run an instance. On Linux only in the background, with no network, on a CNI bridge or on a `hull network-gateway`; see [Building on Linux](build.md#building-on-linux) |
| `exec <id> <cmd...>` | run a command in a running instance |
| `ps` | list instances |
| `stop <id>` | stop a running instance |
| `checkpoint <id>` | pause a running `vz` instance, save VM and disk state, resume it |
| `restore <id>` | restore a stopped `vz` instance from its checkpoint |
| `rm <id>` | remove a stopped instance |
| `logs <id>` | show an instance's log |
| `inspect <id>` | print instance details as JSON |
| `images` | list pulled images |
| `rmi <image>` | remove images from the store |
| `prune` | remove images and pull leftovers nothing needs |
| `assets` | manage the boot assets used for images that carry no kernel |
| `store` | manage the volume the store lives on |
| `compose` | run a multi-service compose file, one VM per service |
| `telemetry` | control usage and crash telemetry |
| `version` | print the version and the build behind this binary |
| `network-gateway` | run the user-mode network gateway daemon (hidden) |

## `hull run`

The image reference is the first positional argument. Everything after it
replaces the image's `Cmd`, the way `docker run` does. The image entrypoint is
kept when that entrypoint is `urunit`.

Thirty-two flags on macOS. Two of them, `--allow-loopback-port` and
`--volume`, are on macOS and Windows only. `--isolation`, `--exec-host`,
`--exec-host-dir`, `--init` and `--idle` are registered on every system, though
`--exec-host-dir` is refused outside Linux, and `--userns` is on Linux only. See [process-isolation.md](process-isolation.md) for the
process mode, and its Windows section for how the flags read there.


| Flag | Default | What it does |
|---|---|---|
| `--detach`, `-d` | off | run in the background and print the instance id |
| `--net <mode>` | `none` | `none` or `shared` |
| `--pull <policy>` | `missing` | `missing`, `always` or `never`. A cached tag is not re-resolved, so use `always` to pick up a republished tag |
| `--mem <MB>` | 512 | memory in MB |
| `--cpus <n>` | 1 | number of vCPUs |
| `--name <name>` | auto-generated | instance name |
| `--hostname <name>` | the image's on macOS, the container ID's first 12 characters on Linux | the guest's host name: one DNS label, at most 63 bytes. On macOS it reaches the guest's urunit in `/urunc-hostname`, and the host name field of the kernel's `ip=` on the boots whose command line hull builds; on Linux it is the spec's host name, which urunc hands the guest. A unikernel guest does not take it |
| `--shared-dir <spec>` | | share a host directory: `/host/path:/guest/path[:ro\|rw]`. Repeatable, one share per guest path, and none at `/` |
| `--shared-dir-fd <spec>` | | share a directory the caller already holds open: `FD:/guest/path[:ro\|rw]`. Clear `FD_CLOEXEC` first. Repeatable |
| `--hypervisor <name>` | from image annotation, else `qemu` | `vz`, `hvi`, `qemu`, or `qemu-hvf` |
| `--qemu-path <path>` | `/usr/local/bin`, then `PATH` | path to `qemu-system-aarch64` |
| `--rootfs-type <mode>` | `virtiofs` on `vz` and `hvi`, `9pfs` on `qemu` | `block`, `virtiofs` or `9pfs` |
| `--annotation <k=v>` | | set an OCI runtime annotation. Repeatable |
| `--no-boot-assets` | off | do not fall back to the published boot assets when the image carries no kernel |
| `--env`, `-e <spec>` | | `KEY=VALUE`, or a bare `KEY` to inherit it from the host without putting the value in argv. Repeatable |
| `--env-fd <fd>` | | read NUL-separated `KEY=VALUE` records from a descriptor of 3 or above, to EOF and at most 1 MiB. Clear `FD_CLOEXEC` first and close the write end. The values never pass through hull's own environment or argv. On macOS, a plain image on `vz` or `hvi` refuses a value with a newline. Repeatable; on Linux too |
| `--add-host <host:ip>` | | add an entry to the guest's `/etc/hosts`. Repeatable |
| `--stop-grace <secs>` | 10 | seconds `vz-runner` waits for the guest to answer a stop request before forcing. **No effect on `qemu`** |
| `--wait-ip` | off | with `--detach` and NAT networking, wait for the DHCP lease and record the IP before returning |
| `--gateway-sock <path>` | | join the user-mode gateway at this control socket. Works on all three backends |
| `--gateway-cidr <cidr>` | | static guest CIDR on the gateway subnet, for example `10.87.0.10/24` |
| `--gui` | off | open a graphical window. `vz` only |
| `--gui-title <text>` | | title for that window. Requires `--gui` |
| `--rosetta` | off | run an amd64 rootfs under Rosetta translation. `vz` only; the kernel stays arm64 |
| `--platform <os/arch>` | `linux/arm64` | image platform to pull |
| `--isolation <mode>` | `microvm` | `microvm` boots the image as a VM. `process` runs it as a process on the host kernel: on macOS under `sandbox-exec`, on Linux under `runc`, on Windows in an AppContainer. See [process-isolation.md](process-isolation.md) |
| `--allow-loopback-port <port>` | | macOS and Windows, with `--isolation process`: allow outbound TCP to this loopback port. Repeatable. Without it the process has no IP network at all. The process reaches the port at `$HULL_LOOPBACK_ADDR:<port>`, which `hull inspect` prints as `loopbackAddr`: `127.0.0.1` on macOS, and on Windows an address of the instance's own, where hull's relay listens |
| `--volume <spec>`, `-v <spec>` | | macOS and Windows (`C:\path`, `C:\path:ro` there), with `--isolation process`: a host directory the process may use at its own path, `/path` or `/path:ro`. There is no chroot, so a destination other than the source is refused. A read-write volume must be under your home or `/Volumes`, the only places the sandbox gives writes back; one elsewhere is refused. Volumes may nest at any depth, and the deepest one that holds a path decides. Repeatable |
| `--exec-host <path>` | | with `--isolation process`: run this host binary under the instance's sandbox profile. On macOS and Windows it runs in place, instead of an image, and refuses a binary the instance could write (in the store or a read-write volume). On Linux it runs inside the image, which is still the first argument, from a read-only bind of the binary alone at the same path. hull checks the binary's recorded sha256 at the start and before every exec. Put `--` before its arguments. With `--idle` the binary is bound and pinned the same way but does not run: `hull exec` runs it. See [`--exec-host`](process-isolation.md#--exec-host) |
| `--exec-host-dir <dir>` | | Linux only, with `--exec-host`: bind this directory, which must hold the binary, read-only at the same path instead of the binary alone. Refused when it is `/`, a system directory or under one, is, holds or is under a user's home directory (the homes `getent passwd` and `/etc/passwd` give, SSSD and LDAP users included), overlaps hull's or containerd's state, or holds the source of a read-write share. macOS and Windows refuse it. See [`--exec-host` on Linux](process-isolation.md#--exec-host-on-linux) |
| `--init <mode>` | `auto` | with `--isolation process`: the instance's first process. `auto` runs hull's init when it can, and the command as the first process with a notice when it cannot; `hull` requires hull's init; `none` runs the command as the first process; `urunit` runs the Linux image's urunit and needs a command. hull's init reaps, forwards signals and keeps a run with no command up. See [The init](process-isolation.md#the-init) |
| `--idle` | off | with `--isolation process`: run hull's init with no command. The image's entrypoint and cmd are ignored, the instance stays up until it is stopped, and `hull exec` runs in it. With `--exec-host` the binary, and on Linux its `--exec-host-dir` directory, is bound and pinned as without `--idle`, and `hull exec` runs it after checking its sha256. Needs hull's init, so it is refused with a command after the image, with arguments for the `--exec-host` binary, with `--init none` or `urunit`, and where hull cannot be the init. See [Idle](process-isolation.md#idle) |
| `--userns <mode>` | `auto` | Linux, with `--isolation process`: `auto` runs the process in a user namespace that maps container ids 0 to 65535 to the invoking user's subordinate range, when the host can do so, and runs without one, with a notice, when it cannot. `on` refuses a run the host cannot map. `off` runs without one. See [User namespace](process-isolation.md#user-namespace) |

### Combinations hull rejects

These fail before anything starts, rather than being documented and ignored:

- `--pull` with any value other than `missing`, `always` or `never`
- `--gateway-sock` without `--gateway-cidr`, and the reverse, except for a
  process instance on macOS and Windows, which joins with `--gateway-sock`
  alone, as a proxy member, and refuses `--gateway-cidr`
- `--gateway-sock` together with `--net none`, with the same exception: a
  process instance on macOS and Windows takes `--net none` alone
- `--net` other than `none` on the `hvi` backend without `--gateway-sock`,
  because hvi's built-in stack forwards no traffic. The error names the gateway
- `--gui` or `--rosetta` on any backend but `vz`
- `--gui-title` without `--gui`
- `--isolation process` with `--hypervisor`, `--qemu-path`, `--rootfs-type`,
  `--gui`, `--rosetta`, `--shared-dir`, `--shared-dir-fd`, `--add-host`,
  `--annotation`, `--no-boot-assets`, `--wait-ip`, `--hostname`, or `--mem` and
  `--cpus` on macOS. On macOS also `--gateway-cidr`, `--net` other than `none`, and `--platform`
  other than the Mac's platform. On macOS and Windows, `--gateway-sock` joins a
  gateway as a proxy member, and on macOS `--init none` cannot be combined with it.
  On Linux, `--net` may be `shared`, and `--gateway-sock` with `--gateway-cidr`
  joins a gateway through a tap; see [process-isolation.md](process-isolation.md#network)
- `--allow-loopback-port`, `--volume` or `--exec-host` without
  `--isolation process`, and `--exec-host-dir`, `--init`, `--idle` and
  `--userns` without it. `--exec-host-dir` on macOS and Windows, and without
  `--exec-host`.
- `--idle` with a command after the image, with arguments for the
  `--exec-host` binary (on macOS and Windows an `--exec-host` run names no
  image, so every argument is the binary's), with `--init none` or `--init
  urunit`, and where hull's init cannot run, with the reason it cannot
- `--isolation process` on macOS with a read-write `--volume` outside your
  home and `/Volumes`, a volume that is or holds your home, `/Volumes` or the
  store, the same path as both `:ro` and `:rw`, and an `--exec-host` binary
  inside the store or a read-write volume, or whose directory is your home or
  holds the store
- `--isolation process` on Linux with `--mem` or `--cpus` of 0 or less
- On Linux, `--init urunit` or `--init none` without a command, `--userns on` on a
  host that cannot map ids or for an image whose user or group is 65536 or
  above, `--exec-host` on a binary in hull's or containerd's state (the
  directories the daemon reports included), under a read-write share, or where
  a read-write share would cover it, `--exec-host-dir` on a directory that does
  not hold the binary or that
  [`--exec-host` on Linux](process-isolation.md#--exec-host-on-linux) refuses,
  and, under hull's init, a read-write share at `/dev`, `/`,
  `/dev/.hull-init` or `/dev/.hull-init-status`
- On macOS, a command that is not an executable file by its path, or on the
  instance's PATH for a bare name, so a detached run does not report an
  instance that exits 127
- On Linux, a command hull's init cannot execute: the run fails with the
  init's reason, as runc's start fails it without the init
- `--rosetta` without the virtiofs rootfs mode, a `urunit` init, and a static
  arm64 `busybox` at `/.rosetta/busybox` in the image

Note what is **not** validated: `--net` is only compared against the literal
`none`, and `--rootfs-type` is only validated on the generic container-boot
path. A typo in either is accepted silently.

### `--platform` and `--rosetta` are different switches

`--platform` selects the image platform to pull, and nothing else. `--rosetta`
turns on translation, and if you give it without an explicit `--platform` it
defaults the pull to `linux/amd64`. An explicit `--platform` wins. The image
annotation `com.urunc.darwin.rosetta` also turns the path on, but cannot change
the pull platform, because the platform is decided before the pull.

## `hull exec`

```
hull exec [options] <id> <cmd> [args...]
```

| Flag | What it does |
|---|---|
| `--tty`, `-t` | allocate a pseudo-terminal |
| `--cwd <dir>` | working directory in the guest |
| `--user`, `-u <user>` | guest user |
| `--env`, `-e <spec>` | `KEY=VALUE` or a bare `KEY`. Repeatable |
| `--env-fd <fd>` | NUL-separated `KEY=VALUE` records from a descriptor, as `run --env-fd` reads them. A value may hold a newline. Repeatable |

`exec --env` resolves the same way `run --env` does, but sends the list over
the agent socket rather than writing it to a file. The host `TERM` is applied
as a default that an explicit `--env TERM` beats.

On a process instance, `hull exec` runs the command under the instance's sandbox
profile, in the instance's home. `--user` is refused unless it names you, and
the command gets the environment hull builds for the instance, set inside the
sandbox. On Linux, `--user 0` (or `--user root`) is refused in an instance with
shares when it runs without a user namespace. In an image instance `--cwd` names a directory in the image, as the
image's `WorkingDir` does, unless it is at or under a volume's path. When stdin
and stdout are terminals, the command runs on a pseudo-terminal of its own
whatever `-t` says, and its output reaches your terminal through the same
filter as a guest's. A command the exec leaves running belongs to the
instance, and `hull stop` finds it. See
[process-isolation.md](process-isolation.md#lifecycle).

`hull exec` propagates the guest command's exit code as its own exit status.
On Linux it runs the command through containerd and urunc, which changes
what `--user` takes, which signals reach the command, and how `-t` sizes and
filters the terminal; see [Building on Linux](build.md#building-on-linux).

## Other commands

| Command | Flags |
|---|---|
| `pull <image>` | `--platform` |
| `ps` | `--all`, `-a` (accepted for compatibility with `docker ps -a`; `ps` always lists stopped instances too). Columns: ID, STATUS, EXIT, PID, IP, CREATED, ISOLATION. `-` in ISOLATION marks a record hull cannot read. No JSON mode. On Linux the status comes from containerd; see [Building on Linux](build.md#building-on-linux) |
| `stop <id>` | `--timeout`, `-t <secs>` force-kill timeout |
| `rm <id>` | `--force`, `-f` remove a running instance. On Linux it removes a containerd container; see [Building on Linux](build.md#building-on-linux) |
| `logs <id>` | `--follow`, `-f`; `--tail`, `-n <lines>` |
| `inspect <id>` | `--json`, a no-op kept for scripts. Always prints JSON. On Linux some fields are empty; see [Building on Linux](build.md#building-on-linux) |
| `images` | `--json` prints the store's records with full digests |
| `rmi <image>...` | `--force`, `-f` remove one a stopped instance refers to; `--platform <p>` narrow to one platform. On Linux both mean more; see [Building on Linux](build.md#building-on-linux) |
| `prune` | `--all` also remove every image no instance refers to; `--dry-run` print and remove nothing |
| `checkpoint <id>` | `--timeout <secs>`, default 60 |
| `restore <id>` | `--detach`, `-d`; `--stop-grace <secs>`, default 10; `--wait-ip`; `--gateway-sock <path>` |
| `assets show` | none |
| `assets dir` | none. Prints the directory and nothing else, for scripts |
| `assets pull [REF]` | `--force` download even when the assets are present |
| `store detach` | `--force` detach even with files still open |
| `store compact` | `--force` detach even with files still open, before compacting |
| `telemetry on\|off\|status` | none |
| `version` | `--json` prints the version, full commit, commit time, modified flag, Go version, platform and what this build can do |

`-t` means two different things: a pseudo-terminal on `exec`, and a force-kill
timeout in seconds on `stop`.

`hull checkpoint` refuses an instance that is not running, one whose VMM is not
`vz-runner`, one started without a checkpoint state directory, and one that is
not on a block rootfs.

`hull images` prints `No images found` and `hull ps` prints
`No instances found` on an empty store. Both exit 0. `hull prune` prints
`Nothing to prune` and exits 0 the same way.

`hull rmi` and `hull prune` remove from the image cache; `hull rm` removes an
instance and never touches the cache. Neither returns space to the host on its
own -- the store's sparse image only shrinks under `hull store compact`. See
[storage.md](storage.md#disk-space-and-how-to-get-it-back).

## `hull compose`

| Flag | Environment variable |
|---|---|
| `--file`, `-f <path>` | `COMPOSE_FILE` |
| `--project-name`, `-p <name>` | `COMPOSE_PROJECT_NAME` |
| `--env-file <path>` | |
| `--profile <name>` | `COMPOSE_PROFILES` |

| Subcommand | Flags |
|---|---|
| `up` | `--detach`, `-d` (accepted for compatibility; `up` always detaches); `--subnet <cidr>`, default `10.87.0.0/24`; `--egress-default`, `--egress-allow`, `--egress-deny` and `--egress-refresh`, the project gateway's egress policy, as `hull network-gateway` takes them |
| `down` | `--volumes`, `-v` also delete named volumes |
| `ps` | none |
| `logs` | `--follow`, `-f`, for a single service |
| `config` | none. Prints **YAML**, not JSON |
| `exec` | `-T`/`--no-tty`, `-u`/`--user`, `-e`/`--env`, `-w`/`--workdir`, and a `--` terminator |
| `top` | none |

`hull compose exec` parses its own flags rather than using the CLI parser, so
everything after the service name reaches the guest untouched. One consequence:
`hull compose exec --help` prints a usage line to **stderr** and exits nonzero,
unlike every other command.

See [compose.md](compose.md).

## `hull network-gateway`

Hidden from `hull --help`. `hull compose` starts one per project; a standalone
`hull run` joins one with `--gateway-sock`. It runs on Linux too, where hull
run joins it on hvi, and refuses `--project` there, since compose is macOS
only; see [Building on Linux](build.md#building-on-linux).

| Flag | Default | What it does |
|---|---|---|
| `--socket <path>` | required | control socket path |
| `--api <path>` | | HTTP API socket path: the health probe, and `/forwards`, which publishes and withdraws host ports. Chmodded `0600` |
| `--qemu-socket <path>` | derived from `--socket` plus `.qemu` | stream netdev socket. Carries **both QEMU and hvi** members |
| `--subnet <cidr>` | `10.87.0.0/24` | virtual subnet |
| `--gateway-ip <ip>` | `10.87.0.1` | gateway address on that subnet |
| `--forward <spec>` | | host port forward, `hostaddr:port=guestip:port`. Repeatable |
| `--host <name=ip>` | | static DNS A record served by the gateway. Repeatable |
| `--egress-default <verdict>` | unset, meaning unfiltered | `allow` or `deny` for a connection no rule matches |
| `--egress-allow <rule>` | | `host=<glob>` or `cidr=<cidr>`. Repeatable |
| `--egress-deny <rule>` | | same forms. Repeatable |
| `--egress-refresh <dur>` | 30s | how often to re-resolve named hosts in the rules. 0 disables |
| `--project <name>` | | compose project to supervise, which enables restart policies |
| `--supervise-interval <dur>` | | liveness poll interval of the supervision loop |

Each socket gets a claim file beside it, `<socket>.claim`, created `0600`. The
gateway holds a lock on it for as long as the socket is open, and removes the
socket before it lets go. The file stays after the gateway exits. One socket
path in a shared sticky directory such as `/tmp`, used by gateways of several
users, is not supported: the first user's claim file keeps the others off it.

On Linux, a process instance joins the gateway through a tap device it hands
over, so `GET /members` lists it with transport `tap`. On macOS and Windows a
process instance joins as a proxy member, which `GET /members` lists with
transport `proxy`, and with its `name` and `addr`. See
[networking.md](networking.md) and [network-egress.md](network-egress.md).

## Exit statuses

| Status | Meaning |
|---|---|
| 0 | success |
| 1 | any command error, printed as `error: <message>` on stderr. Also an unknown flag |
| 2 | a panic on the main goroutine, after printing the stack and queueing a crash report |
| 3 | an unknown command, `No help topic for '<name>'`, from the CLI library |

`hull --help` and `hull` with no arguments exit 0.

One asymmetry to know when scripting: `hull exec` propagates the guest's exit
code, and `hull compose exec` propagates the code of the `hull exec` it
re-executes. But **`hull run` in the foreground does not.** It returns the VMM
process's wait error, so any nonzero VMM exit becomes hull exit status 1 with
`error: exit status N`. Do not read a foreground `hull run` status as the
workload's status.

## JSON output

Three commands emit JSON: `hull images --json`, `hull version --json`, and
`hull inspect`, which always does. `hull inspect --json` is accepted and does
the same, for scripts that ask for it.

`hull version --json` leaves `commit` and `commitTime` out, rather than
printing them empty, for a build that carried no VCS data.

### What a build can do

`hull version --json` also prints a `capabilities` object. A tool that drives
hull reads it to learn what this binary supports before it uses a feature.
It does not need to parse `--help` or match error text.

```json
{
  "version": "v0.1.0",
  "commit": "7e50ac3d9a1f4c0b8e2d6f5a3c1b9e7d4f2a0c86",
  "commitTime": "2026-10-30T09:12:44Z",
  "modified": false,
  "goVersion": "go1.26.8",
  "os": "darwin",
  "arch": "arm64",
  "capabilities": {
    "gateway": {
      "api": true,
      "egressDefault": true,
      "divert": true,
      "divertLinkLocal": true,
      "proxyMembers": true
    },
    "run": {
      "hostname": true,
      "isolation": true,
      "processShares": true,
      "processInit": true,
      "processIdle": true,
      "processIdleExecHost": true,
      "processUserns": false,
      "processProxy": true
    }
  }
}
```

| Key | True when |
|---|---|
| `gateway.api` | `hull network-gateway` takes `--api` |
| `gateway.egressDefault` | `hull network-gateway` takes `--egress-default` |
| `gateway.divert` | `hull network-gateway` takes `--divert` |
| `gateway.divertLinkLocal` | `--divert` takes an address in `169.254.0.0/16` |
| `gateway.proxyMembers` | the gateway takes a proxy member, which a macOS or Windows process instance joins with `--gateway-sock` |
| `run.hostname` | `hull run` takes `--hostname` |
| `run.isolation` | `hull run` takes `--isolation` |
| `run.processShares` | a process instance takes a host directory: `--shared-dir` on Linux, `-v` on macOS and Windows |
| `run.processInit` | `hull run` takes `--init`, and this hull can run as a process instance's init. On Linux that takes a static executable of the host's architecture, so a hull built with cgo reports false. On macOS the binary must lie outside every root a process instance's sandbox closes: your home, `/Volumes` and the store `--store-dir` names, so a hull in `~/go/bin` reports false. On Windows it is always true |
| `run.processIdle` | `hull run` takes `--idle`: a process instance runs hull's init with no command, whatever the image names. It is true exactly when `run.processInit` is, since only hull's init idles |
| `run.processIdleExecHost` | `hull run` takes `--idle` with `--exec-host`: the binary is bound and pinned as for a run that runs it, hull's init idles, and `hull exec` runs the binary after checking its sha256. It is true exactly when `run.processIdle` is |
| `run.processUserns` | `hull run` takes `--userns`, and this host can map a user namespace for a process instance. It is the host probe only: it does not ask the daemon. `hull inspect` prints the answer for each instance |
| `run.processProxy` | a process instance joins a gateway as a proxy member: `--gateway-sock` on macOS and Windows. On macOS hull's init holds the member, so it is false wherever `run.processInit` is. It is false on Linux, which joins through a tap |

`run.processUserns` is the one value that probes the host. It checks that
containerd is not rootless, that hull runs through `sudo` or as a user other
than root, that `/etc/subuid` and `/etc/subgid` give the invoking user a range
of 65536 ids, that `max_user_namespaces` is above 0, and that the kernel has
`mount_setattr` (Linux 5.12). It checks no file system, and it does not ask the
daemon. A run can still go without a namespace, or be refused under `--userns
on`, when a share or the `--exec-host` binary sits on a file system that takes
no id-mapped mount, or when the daemon is older than containerd 2 or the runc
it runs, as its `io.containerd.runc.v2` shim reports it, is older than 1.2, or
its snapshotter cannot remap ids and hull is not root. The runc on hull's own
PATH does not count. `hull inspect` has the answer for each instance, in
`userns` and `usernsFallback`. `run.processInit` reads this hull's own binary
on Linux and macOS.

A value says what is built into this binary on this platform. It does not
say what the host allows at the moment. hull reads each value from the code
it describes, so the report and the flags cannot disagree.

The report is a pure read. It starts no process, opens no socket, needs no
instance, and reads or writes no store. It does not ask for telemetry consent
and sends no telemetry event. The one exception is `--dnt`: `hull --dnt version
--json` records the opt-out you asked for.

Keys are only ever added. A key is never renamed or removed. Read a missing
key as "not supported", and ignore keys you do not know. A hull older than the
report prints no `capabilities` object at all.

`hull images --json` prints one record per stored image with whole digests, and
omits `indexDigest` and `platform` from a record that has none rather than
printing them empty.

hull's JSON output escapes the C1 control range, U+0080 to U+009F, as `\u00XX`,
so a hostile image label or instance name cannot drive the reader's terminal.
The result is still valid JSON and decodes to the same string.

`hull inspect` prints `isolation`, `boundary` and `source`. A microVM record:

```json
{
  "id": "web",
  "isolation": "microvm",
  "boundary": {
    "type": "microVM",
    "sharedKernel": false,
    "mechanism": "a guest kernel under a hypervisor"
  },
  "source": { "type": "image", "digest": "sha256:9f3c..." }
}
```

A process instance on macOS, run from a host binary:

```json
{
  "id": "tool",
  "isolation": "process",
  "boundary": {
    "type": "process",
    "sharedKernel": true,
    "mechanism": "a host process under Seatbelt (sandbox-exec)",
    "note": "the process shares the host kernel; a kernel bug reachable by an unprivileged process is an escape"
  },
  "source": { "type": "host", "path": "/usr/local/bin/tool", "sha256": "4b1e..." },
  "loopbackAddr": "127.0.0.1"
}
```

`source.type` is `image` with a `digest` for an image, and `host` with a
`path` and `sha256` for `--exec-host`, on every system. For a process instance,
`inspect` also prints `init`, the first process: `hull`, `none` or `urunit`,
and `"idle": true` for an `--idle` run, whose init runs no command. On
Linux it prints `userns` as `on` or `off`, and `usernsFallback` with the reason
when the instance ran without a namespace, including `--userns off`. On macOS
and Windows it prints `proxyAddr` for an instance that joined a gateway. An
instance record from before the `isolation` field prints `"isolation":
"microvm"`.

`hull inspect` does not print environment values. It does print the full
recorded monitor command line, which includes every share's host path and the
whole kernel command line.

## Environment variables

### Boot assets

| Variable | What it does |
|---|---|
| `HULL_BOOT_ASSETS` | use this directory instead of the store's, for a local build of the assets |
| `BRIG_BOOT_ASSETS` | honored the same way; `HULL_BOOT_ASSETS` wins |
| `HULL_BOOT_ASSETS_REF` | fetch this reference instead of the one for this platform, to pin a version or use a mirror |
| `HULL_REGISTRY_TOKEN` | a token with `read:packages`, for a private bundle or a host whose keychain cannot be unlocked |
| `HULL_VERIFY` | how the bundle's cosign signature is checked: `warn` (default), `require`, `strict`, or `off`/`none`/`0`. Anything unrecognized is `warn` |
| `HULL_BOOT_ASSETS_ALLOW_FOREIGN` | `1`, or the repository being allowed, to fetch from a repository other than the published one |
| `HULL_BOOT_ASSETS_INSECURE` | `1` to fetch from a registry that resolves to a scheme other than https |
| `XDG_DATA_HOME` | consulted only on Linux, and only when it is an absolute path; assets then live under `$XDG_DATA_HOME/brig/assets` |

With no store, the fallback asset directory is `~/.hull/assets` on macOS. Linux
never has a store, and the directory there is `~/.local/share/brig/assets`, the
one brig uses; see [Building on Linux](build.md#building-on-linux).

### Telemetry

| Variable | What it does |
|---|---|
| `HULL_TELEMETRY_DISABLED` | set to 1 to turn telemetry off |
| `DO_NOT_TRACK` | set to 1 to turn telemetry off |
| `HULL_TELEMETRY_DEBUG` | print every payload to stderr instead of sending it |
| `HULL_TELEMETRY_PRODUCT` | the product a wrapper reports events under. brig sets it. Default `hull` |
| `HULL_TELEMETRY_ENDPOINT` | override the build-time collector endpoint |
| `HULL_TELEMETRY_SUPPRESS` | **internal, not an opt-out.** hull sets it on its own child invocations, such as the compose self-exec and the gateway daemon, so one command counts once |

See [telemetry.md](telemetry.md).

### Everything else hull reads

| Variable | What it does |
|---|---|
| `HULL_TERMINAL_FILTER` | `off`, `0`, `none` or `false` turns off the filter hull puts between guest output, or a process instance's, and your terminal, which blocks OSC 52 clipboard reads, DCS passthrough and cursor-position queries. Anything else leaves it on |
| `HULL_ROOTFS_MODE` | `overlay-block` boots a container (hvi and vz) from two disks: a read-only ext4 of the image, built once per image at `<store>/images/<digest>/rootfs.ext4`, as the overlay lower (serial `disk0`), and a per-instance sparse 16 GiB ext4 as the upper (`disk1`). Unset keeps the default root. Any other value is refused, and outside a container boot it is ignored with a warning. It takes images from the store only: a local bundle (`hull run ./dir`) is refused. It cannot be checkpointed. See [storage.md](storage.md#where-the-guests-root-filesystem-actually-is) |
| `HULL_HVI_ROOTFS_UPPER` | hvi container boot only. `virtiofs` or `block` keeps the image's virtio-fs share as a read-only overlay lower and gives the instance an upper: a directory exported as `rootfs-upper`, or a sparse 16 GiB ext4 disk. Unset keeps the APFS clone. Any other value is refused; set for a run it does not apply to (vz, a unikernel, `--rootfs-type block`), it is ignored with a warning. Cannot be combined with `HULL_ROOTFS_MODE` |
| `CI` | counts the session as non-interactive, so the consent prompt never shows |
| `TERM` | forwarded into the guest for a pty `exec` |
| `COMPOSE_FILE`, `COMPOSE_PROJECT_NAME`, `COMPOSE_PROFILES`, `COMPOSE_DISABLE_ENV_FILE` | compose equivalents of the flags above |

A session counts as interactive only when `CI` is unset **and** both stdin and
stderr are terminals.

`HULL_BIN`, `HULL_STORE_DIR` and `HULL_TEST_LOG_DIR` are read only by the
harnesses under [test/](../test/README.md), never by hull itself.

The `vz-runner` component reads no environment variables at all. Every
configuration value reaches it as a command-line argument from hull.
