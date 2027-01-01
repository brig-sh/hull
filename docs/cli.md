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

There are twenty-one top-level commands. On macOS, `network-gateway` is the only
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
| `pause <id>` | pause a running `hvi` instance |
| `resume <id>` | resume a paused instance |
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

Twenty-seven flags:

| Flag | Default | What it does |
|---|---|---|
| `--detach`, `-d` | off | run in the background and print the instance id |
| `--net <mode>` | `none` | `none` or `shared` |
| `--pull <policy>` | `missing` | `missing`, `always` or `never`. A cached tag is not re-resolved, so use `always` to pick up a republished tag |
| `--mem <MB>` | 512 | memory in MB |
| `--cpus <n>` | 1 | number of vCPUs |
| `--ulimit <name=soft[:hard]>` | the guest kernel's (`nofile` 1024:4096) | a resource limit for the guest's application and every exec session, with docker's names and syntax. A single value sets both soft and hard. Examples: `nofile=65536`, `nofile=1024:65536`, `core=0:unlimited`. Use `-1` or `unlimited` for no limit, except for `nofile`, which goes up to 1048576. urunit applies the limits. On a container boot that is the urunit of the boot assets, which must support it: see [Combinations hull rejects](#combinations-hull-rejects). On an image whose init is urunit it is the image's own urunit, and an older one ignores the limits, so hull warns. Repeatable. macOS only |
| `--max-open-files <n>` | hvi's, 16384 | the most files hvi may hold open on the host for this guest, passed to `hvi boot`. It includes the files the guest holds open in shared directories, so raise it for a workload that opens many shared files. hvi refuses a value below what the VM needs: its own reserve, plus 64 when the VM shares a directory. `hvi` only |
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

### Combinations hull rejects

These fail before anything starts, rather than being documented and ignored:

- `--pull` with any value other than `missing`, `always` or `never`
- `--gateway-sock` without `--gateway-cidr`, and the reverse
- `--gateway-sock` together with `--net none`
- `--net` other than `none` on the `hvi` backend without `--gateway-sock`,
  because hvi's built-in stack forwards no traffic. The error names the gateway
- `--gui` or `--rosetta` on any backend but `vz`
- `--max-open-files` of 0, or on any backend but `hvi`
- `--ulimit` with an unknown name, a soft limit above the hard one, the same name twice, or `nofile` above 1048576
- `--ulimit` on a guest whose init is not urunit, and on a container boot whose boot assets predate resource limits
- `--gui-title` without `--gui`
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

`hull exec` propagates the guest command's exit code as its own exit status.

On macOS, SIGHUP, SIGINT and SIGTERM sent to `hull exec` go to the guest
command, with `-t` or without. hull then waits for the command and exits with
its status. The signal goes to the command alone, not to its process group. A
command that ignores it keeps hull waiting: an interactive shell ignores
SIGTERM, so use SIGHUP to end one. With `-t` on a terminal, Ctrl-C reaches the
guest as a byte, not as a signal. A SIGHUP or SIGINT that hull was started with
ignored, as `nohup` ignores SIGHUP, stays ignored.

A signal that cannot be sent to the guest ends hull instead, as if hull had
not caught it. This is so when the instance's VMM process is stopped, as after
`hull pause`, and when the signal cannot be written to the guest within 2
seconds, for example because the command does not read its stdin. If the same
signal comes again while the first still waits, hull gives the first another
0.2 seconds rather than the full 2. The guest kills the command when the
session closes.

If the terminal on hull's stdin closes, the command gets SIGHUP. If it has
not ended 2 to 4 seconds later, hull closes the session, which kills the
command, and exits with status 1. This does not apply under `nohup`, or when
stdin is not a terminal. When stdin was opened as `/dev/tty`, hull sees the
terminal close only once the shell that controls it has exited. To read the
command's own status, keep the terminal open until hull exits.

On Linux `hull exec` runs the command through containerd and urunc, which
changes what `--user` takes, which signals reach the command, and how `-t`
sizes and filters the terminal; see [Building on Linux](build.md#building-on-linux).

## `hull pause` and `hull resume`

```
hull pause <id>
hull resume <id>
```

`pause` stops an instance's VMM process with `SIGSTOP`, so the guest runs no
instructions, and `resume` continues it with `SIGCONT`. Both take no flags,
print nothing on success and exit 0. Pausing a paused instance and resuming a
running one do nothing and exit 0. A stopped or unknown instance is an error.

Each reads the process state back. If it does not show the wanted state within
2 seconds, the command fails with `pause not confirmed` or `resume not
confirmed`. When a failure can leave the VMM stopped, including a record that
cannot be saved, the error says so and that `hull resume <id>` continues it.
hull does not resume it on its own.

Only the `hvi` backend can pause, on macOS and on Linux. On any other backend
the commands change nothing, exit 7 and print `unsupported: backend_no_pause`.

hull goes by the state of the VMM process. A VMM that something else stopped
counts as paused, and so does one whose state cannot be read. On macOS the
instance record also says paused, as a hint. On Linux there is no such
record: containerd keeps the task as running, and hull reads the VMM process
each time. hull signals the VMM itself and does not ask the shim, so a
container's cgroup is not frozen and its other processes keep running.

While an instance is paused:

- `ps` shows `paused`. `inspect` keeps `"status": "running"` and has
  `"paused": true`. If something else continued the VMM, `ps` shows `running`
  and `inspect` has `"paused": false`; the next `pause` or `resume` corrects the
  record.
- `exec` and `checkpoint` fail with `instance is paused: resume it first`. So
  do `compose exec` and `compose` hooks. On macOS they also fail while the
  record says paused, even if something else continued the VMM. `compose ps`
  still shows `running`.
- Compose exec healthchecks are refused too, and retry until their budget ends.
  hull does not refuse TCP probes (`x-healthcheck-tcp`), but a paused guest
  does not answer them, so they time out until their budget ends.
- On a backend hull cannot pause (`vz`, `qemu`), a VMM that something else
  stopped is refused the same way, and the message names the `kill -CONT` that
  continues it, because `hull resume` does not apply there.
- `stop` and `rm --force` kill the VMM without resuming it, so there is no
  graceful shutdown of the guest. If something else continued the VMM, so that
  it reads as running, `stop` shuts it down gracefully. On Linux `stop` also
  shuts down gracefully a VMM whose state it cannot read.

**Pause does not close network connections.** Peers see a guest that does not
answer, and may time out or drop the connection.

Pause does not survive a reboot of the host or the death of the VMM: the
instance then reads as stopped.

## Other commands

| Command | Flags |
|---|---|
| `pull <image>` | `--platform` |
| `ps` | `--all`, `-a` (accepted for compatibility with `docker ps -a`; `ps` always lists stopped instances too). Columns: ID, STATUS, EXIT, PID, IP, CREATED. No JSON mode. On Linux the status comes from containerd; see [Building on Linux](build.md#building-on-linux) |
| `stop <id>` | `--timeout`, `-t <secs>` force-kill timeout |
| `rm <id>` | `--force`, `-f` remove a running instance. On Linux it removes a containerd container; see [Building on Linux](build.md#building-on-linux) |
| `logs <id>` | `--follow`, `-f`; `--tail`, `-n <lines>` |
| `inspect <id>` | none. Always prints JSON. On Linux some fields are empty; see [Building on Linux](build.md#building-on-linux) |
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
| `up` | `--detach`, `-d` (accepted for compatibility; `up` always detaches); `--subnet <cidr>`, default `10.87.0.0/24` |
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
| `--api <path>` | | HTTP API socket path: the health probe, `/forwards`, which publishes and withdraws host ports, and [`/cut`](network-egress.md#cutting-the-network). Chmodded `0600` |
| `--qemu-socket <path>` | derived from `--socket` plus `.qemu` | stream netdev socket. Carries **both QEMU and hvi** members |
| `--subnet <cidr>` | `10.87.0.0/24` | virtual subnet |
| `--gateway-ip <ip>` | `10.87.0.1` | gateway address on that subnet |
| `--forward <spec>` | | host port forward, `hostaddr:port=guestip:port`. Repeatable |
| `--host <name=ip>` | | static DNS A record served by the gateway. Repeatable |
| `--egress-default <verdict>` | unset, meaning unfiltered | `allow` or `deny` for a connection no rule matches |
| `--egress-allow <rule>` | | `host=<glob>` or `cidr=<cidr>`. Repeatable |
| `--egress-deny <rule>` | | same forms. Repeatable |
| `--egress-refresh <dur>` | 30s | how often to re-resolve named hosts in the rules. 0 disables |
| `--cut` | off | start with the network cut. See [Cutting the network](network-egress.md#cutting-the-network) |
| `--project <name>` | | compose project to supervise, which enables restart policies |
| `--supervise-interval <dur>` | | liveness poll interval of the supervision loop |

Each socket gets a claim file beside it, `<socket>.claim`, created `0600`. The
gateway holds a lock on it for as long as the socket is open, and removes the
socket before it lets go. The file stays after the gateway exits. One socket
path in a shared sticky directory such as `/tmp`, used by gateways of several
users, is not supported: the first user's claim file keeps the others off it.

See [networking.md](networking.md) and
[network-egress.md](network-egress.md).

## Exit statuses

| Status | Meaning |
|---|---|
| 0 | success |
| 1 | any command error, printed as `error: <message>` on stderr. Also an unknown flag |
| 2 | a panic on the main goroutine, after printing the stack and queueing a crash report |
| 3 | an unknown command, `No help topic for '<name>'`, from the CLI library |
| 7 | this platform or backend cannot do what was asked, printed as `unsupported: <reason>` on stderr. Only `pause` and `resume` use it |

`hull --help` and `hull` with no arguments exit 0.

One asymmetry to know when scripting: `hull exec` propagates the guest's exit
code, and `hull compose exec` propagates the code of the `hull exec` it
re-executes. But **`hull run` in the foreground does not.** It returns the VMM
process's wait error, so any nonzero VMM exit becomes hull exit status 1 with
`error: exit status N`. Do not read a foreground `hull run` status as the
workload's status.

## JSON output

Three commands emit JSON: `hull images --json`, `hull version --json`, and
`hull inspect`, which always does and takes no flags.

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
      "cut": true
    },
    "run": {
      "hostname": true
    },
    "pause": {
      "hvi": true
    },
    "exec": { "ttySignals": true }
  }
}
```

| Key | True when |
|---|---|
| `gateway.api` | `hull network-gateway` takes `--api` |
| `gateway.egressDefault` | `hull network-gateway` takes `--egress-default` |
| `gateway.divert` | `hull network-gateway` takes `--divert` |
| `gateway.divertLinkLocal` | `--divert` takes an address in `169.254.0.0/16` |
| `gateway.cut` | `hull network-gateway` takes `--cut` and serves `/cut` |
| `run.hostname` | `hull run` takes `--hostname` |
| `pause.hvi` | `hull pause` and `hull resume` work on an `hvi` instance |
| `exec.ttySignals` | `hull exec -t` on a terminal passes SIGHUP and SIGTERM to the command and exits with its status. On Linux under urunc, either one reaches the command as SIGHUP, with SIGKILL 2 seconds later |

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
| `HULL_TERMINAL_FILTER` | `off`, `0`, `none` or `false` turns off the filter hull puts between guest output and your terminal, which blocks OSC 52 clipboard reads, DCS passthrough and cursor-position queries. Anything else leaves it on |
| `HULL_ROOTFS_MODE` | `overlay-block` boots a container (hvi and vz) from two disks: a read-only ext4 of the image, built once per image at `<store>/images/<digest>/rootfs.ext4` (during the pull on macOS), as the overlay lower (serial `disk0`), and a per-instance sparse 16 GiB ext4 as the upper (`disk1`). Unset keeps the default root. Any other value is refused, and outside a container boot it is ignored with a warning. It takes images from the store only: a local bundle (`hull run ./dir`) is refused. It cannot be checkpointed. See [storage.md](storage.md#where-the-guests-root-filesystem-actually-is) |
| `HULL_PULL_LOWER` | macOS. `0` skips building `rootfs.ext4` during a pull; the first `overlay-block` run builds it instead. Unset builds it during the pull |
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
