# Antithesis plan for hull

Read-only: nothing was built, edited or launched. I ran only greps, `snouty docs` and `snouty doctor`, which passed with a tenant set. Line numbers are from `main` at f77b759.

Antithesis fits a small part of hull. It can test the on-disk store's crash and concurrency behaviour, and the network gateway as a concurrent proxy with a security policy. It cannot boot a guest, so most of `cmd/hull` (about 11.5k darwin-tagged lines) is out of reach.

## 1. Testable surface on Linux

**KVM is settled.** `/docs/configuration/the_antithesis_environment/` and `/docs/faq/prerequisites/` both say nested hardware virtualization is not supported, software emulation only. The same pages give: x86-64 only, no internet, 10 GB RAM, tmpfs filesystems, rootful podman with `cap_add`. `/docs/product/writing_tests/controlling_faults/fault_types/` adds that clock skips move only the wall clock, and a restarted node may lose its modified data.

**What the Linux CLI does.** It is a containerd client with no store (`cmd/hull/main_linux.go:32`, `cmd/hull/assets_linux.go:23`). Its verbs are registered at `main_linux.go:91`: assets, exec, images, inspect, internal, logs, network-gateway, ps, pull, rm, rmi, run, stop, version. There is no compose, prune or checkpoint. `run` needs `--detach` and boots through urunc with a monitor (`cmd/hull/run_linux.go:45`, `:115`).

Reach tiers:
- **A:** the real Linux binary runs it.
- **B:** it compiles for Linux but no Linux command calls it, so it needs a harness binary.
- **C:** darwin-tagged `package main`; reaching it needs a hull source change.

| Component | Tier | Runs on linux/amd64? | What faults would exercise | Stubs / blockers |
|---|---|---|---|---|
| `pkg/store` (staging, integrity, instance records) | B | Yes: plain directories, `flock`, rename. Store lock at `pkg/store/store.go:703`, staging locks at `pkg/store/staging.go:60`, `:100`, swap at `pkg/store/image.go:164` | Process kill mid-unpack, mid-commit or mid-delete; thread pauses across concurrent pull, sweep and rmi; node pause while holding the lock | No Linux CLI uses it: `pull.go:15`, `prune.go:15`, `rm.go:15`, `store.go:15` in `cmd/hull/` are darwin, and `globalStore` (`main.go:386`) shells out to `hdiutil` (`main.go:367`). Needs a worker binary |
| `pkg/ociclient` pull | B | Yes. `PullPlatform` at `pkg/ociclient/client.go:97` | Registry partition or latency mid-layer (retry at `pkg/ociclient/unpack.go:76`), registry kill, puller kill | Local registry. Fidelity gap: as root on Linux the manual extractor is skipped (`unpack.go:263`) and ownership recording is darwin-only (`pkg/ociclient/guestattr_other.go:23`). Running the worker non-root should take the macOS EPERM route (`unpack.go:282`); unverified |
| `internal/netgw` + `hull network-gateway` | A | Yes: `cmd/hull/gateway.go:15` is `darwin \|\| linux`, registered at `main_linux.go:98` | Upstream and DNS partitions or kills; thread pauses across pin, sweep, refresh and connect (`internal/netgw/egress.go:238`, `:265`, `:391`, `:303`), expose/unexpose (`internal/netgw/forward.go:244`, `:304`), join/leave vs ARP forget (`internal/netgw/network.go:221`); gateway kill then stale-socket reclaim (`gateway.go:732`) | No VM, so the driver must simulate guests. Test seams `dial`/`resolve` are unexported (`network.go:86`, `:89`). `--project` is refused on Linux (`cmd/hull/supervisor_linux.go:38`) |
| Boot assets (`hull assets pull`) | A, low value | Yes, with `HULL_BOOT_ASSETS_REF`, `HULL_BOOT_ASSETS_INSECURE=1`, `HULL_BOOT_ASSETS_ALLOW_FOREIGN=1`, `HULL_VERIFY=off` (`internal/bootassets/bootassets.go:126`, `internal/bootassets/provenance.go:362`, `:330`, `internal/bootassets/verify.go:62`) | Kill between the per-file renames and the record write (`bootassets.go:327`, `:351`) | Linux `run` never consumes what it fetches (`run_linux.go:435`), so only `assets pull`/`show` are observable |
| Compose project lifecycle | C | No | — | `cmd/hull/compose.go:15` is darwin and `up` boots VMs. `internal/compose` is a file loader with no state |
| Linux containerd path | A in name only | Partly | Little that is hull's | Needs containerd inside a container (unverified) plus urunc and a KVM monitor to create a task. Even CI's daemon cannot create one (`internal/containerd/run_test.go:382`). What remains is a thin client, so containerd would be the thing tested |
| hvi KVM path | — | No | — | Needs `/dev/kvm` (`hvi-vmm/README.md:125`) |
| Telemetry state | B, low value | Library only (`pkg/telemetry/state.go:125`) | Concurrent first run under the flock | CLI wiring is darwin (`cmd/hull/telemetry.go:15`) |

Out of reach entirely:
- vz and `vz-runner`, qemu/HVF, checkpoint and restore (`cmd/hull/checkpoint.go:15`).
- The APFS volume, clonefile and case-sensitivity probe.
- exec, logs and stop against a live guest, and the CNI hooks.
- Tier C logic: run's creating/starting record protocol and `cachedDigest` (`cmd/hull/run.go:2494`, `:2757`), prune's selection (`cmd/hull/prune.go:179`, `:288`), and rmi liveness (`cmd/hull/rmi_darwin.go:192`).

Two limits to state plainly:
- **The gateway is not a distributed target.** Its state is in memory in one process, and the guest link is a Unix socket on a shared volume, which Antithesis never faults.
- **Clock skips do not exercise pin expiry.** Pins compare `time.Now()` values, which are monotonic (`egress.go:238`, `:303`).

## 2. Guarantees worth checking (ranked)

Guarantees use `assert.Always` or `assert.Unreachable`. Each is paired with `Sometimes`/`Reachable` exploration assertions on the situations that lead up to it.

| # | Tier | Checkable condition | Source | Where, type |
|---|---|---|---|---|
| 1 | B | Any `images/<digest>` that is complete (`store.go:301`) and not short (`pkg/store/integrity.go:169`) holds exactly the fixture tree for that digest: names, types, sizes, hashes, link targets. Covers "interrupted pull never poisons" and the sweep race that published short images | `docs/storage.md:475`, `:499`, `:504`; `staging.go:169`; fixes 4fe6e84, 198f90f | Driver invariant, `Always` |
| 2 | A | A destination the policy never allows receives no guest TCP or UDP, across gateway restarts, DNS faults and concurrency. Variants: cidr deny under allow-default, and an uncovered address under deny-default | `docs/network-egress.md:79`, `:141`, `:162`; `egress.go:303`; `internal/netgw/forwarder.go:140` | Trap upstream, `Unreachable`; allowed upstream, `Reachable` |
| 3 | B | For an instance whose first `SaveInstance` finished and with no delete in flight: `GetInstance` returns a value that was actually written, never unreadable or torn, and `ListInstances` lists it. Concurrent `CreateInstance` of one id succeeds exactly once | `storage.md:526`, `:208`; `store.go:453`, `:481`, `:422` | Driver, `Always` |
| 4 | B | At quiescence every complete image's `image.json` parses with its own digest, and a recorded index digest survives later pulls from the same repository | `store.go:52`; `client.go:379`; fixes a691c29, 229f633 | Driver quiescent check, `Always` |
| 5 | B | A pull never displaces an image a holder record named before the pull began (directory inode unchanged). A sweep never removes a staging directory a live pull holds | `storage.md:486`, `:163`; `client.go:291`; `staging.go:179` | Driver, `Always`; worker-side `Unreachable` on a pull failing with not-exist |
| 6 | B | After faults stop: every fixture ref pulls and passes #1, one sweep leaves no staging directories, and the store lock is free | `storage.md:475`, `:499` | Driver eventually, `Always` |
| 7 | A | Under deny-default, a query for a name no allow glob covers is answered REFUSED with no records | `network-egress.md:141`; `internal/netgw/dns.go:75`, `:84` | Driver, `Always` per response |
| 8 | A | Bytes through an allowed connection or a host forward arrive unchanged and from the destination dialed. `GET /forwards` matches what POST and DELETE acknowledged in this boot | `forward.go:241`; `gateway.go:791`; `internal/netgw/divert.go:42` | Driver, `Always` |
| 9 | A | Two gateways never both run on one control socket, and a killed gateway's socket is reclaimable | `gateway.go:581`, `:594`; fix 5a807fd | Driver, `Always`; needs a rival gateway with its own `--api` socket as the liveness observable |
| 10 | A | After interrupted or alternating `assets pull`, a plain `assets pull` leaves a pair that matches its record | `bootassets.go:327`, `:345` | Driver eventually, `Always` |

**Suspected weak spots, from reading only (not run):**
- **#4:** `SaveImage` rewrites `image.json` in place with no flock (`store.go:252`, `:278`, called from `client.go:209`, `:304`). Two pulls of one digest under refs of different lengths can leave trailing garbage. `ListImages` then skips the image (`store.go:402`) and prune would call it "no readable metadata" (`prune.go:241`). A read during a rewrite also drops the index digest (`client.go:383`–`:386`).
- **#9:** `clearStaleUnixSocket` dials, then removes, then the caller listens (`gateway.go:736`, `:754`, `:606`). Two starters after a crash can each see "stale", and the second unlinks the first's fresh socket.
- **#10:** `assets pull` reports "already present" without verifying (`cmd/hull/assets.go:98`, `:111`). This only bites with a moving tag or alternating refs.

**Do not assert these; the code and docs say they are open:**
- A holder recorded between the check and the swap (`storage.md:493`, `client.go:291`).
- Prune's pre-holder window (`prune.go:170`).
- Host deny under allow-default, which is best effort (`network-egress.md:159`).
- Guest-to-guest traffic, ICMP, borrowed source addresses and IPv6 (`network-egress.md:175`–`:196`).
- "Unreadable" instance state before the first save or during a delete (`store.go:153`, `:682`).

**Worth checking but Tier C:**
- "An image any instance refers to is never pruned", and prune "never takes the last usable entry of a tag" (`storage.md:155`, `:159`).
- "No VMM without a record" (`store.go:126`).

## 3. Proposed Compose topology

I recommend two separate workloads, so each gets the full exploration budget. Both live in a nested Go module `antithesis/`, following the precedent of `pkg/telemetry/go.mod`. That keeps hegel and the Antithesis SDK out of the root `go.mod`.

**How the driver exercises hull:** per component. The store has no Linux CLI, so it is driven through worker processes that import `pkg/store` and `pkg/ociclient`, mirroring the 20-line `hull pull` wrapper (`cmd/hull/pull.go:60`). The gateway runs as the real binary.

**Workload `store` (phase 1)**

| Container | Role | Faulted |
|---|---|---|
| `driver` | Hegel state machine in Go. Starts ops asynchronously, kills them, observes results. Reads the store directly for checks | No (the only exclusion) |
| `storehost` | Agent as main process, non-root. Spawns one worker process per op (pull, rmi, sweep, instance ops), as real hull does, and SIGKILLs one on driver command | Yes |
| `registry.localhost` | go-containerregistry's in-memory registry. Regenerates deterministic fixture images at boot and has an admin call to move tags | Yes |

- **Volumes:** `store` (storehost and driver, same uid, mount point owned by it) and `ctl` (a Unix socket for agent control, so control survives network faults).
- **Oracle locking:** the driver opens `.lock` read-only, takes `LOCK_EX|LOCK_NB`, and skips the check when it is busy. It must not call `VerifyImage` (`integrity.go:141` takes the blocking lock) or it would stall behind a paused worker.
- **Registry name:** `*.localhost` makes go-containerregistry speak plain HTTP (`pkg/name/registry.go:88`, v0.22.0). The fallback is a baked CA.
- **Fixtures:** whiteouts, hard links, case-differing names, root-owned files, a multi-arch index, one manifest in two repos, and a few thousand entries so the windows are wide.
- **One container, many processes** matches macOS's single PID namespace. A second `storehost` on the same volume is a later expansion; the code claims to handle it (`staging.go:97`).

**Workload `gateway` (phase 2)**

| Container | Role | Faulted |
|---|---|---|
| `driver` | Holds gVisor guest netstacks that speak QEMU stream framing to `<socket>.qemu` (`gateway.go:769`). Also the API client on `--api` and the TCP client to host forwards | No |
| `gw-deny`, `gw-allow` | `hull network-gateway` as main process, deny-default and allow-default policies | Yes |
| `up-allowed` | Echo server with an identity token | Yes |
| `up-trap` | Asserts `Unreachable` on any guest traffic | See below |

- **Volume:** `sock`.
- **Trap soundness:** a restarted container may take an address that is still pinned for another name, and a host rule authorizes an address (`network-egress.md:88`, `:122`). So the trap must sit on its own subnet. If Antithesis does not honour user-defined subnets, exclude the trap from node faults and use a `/32` rule computed at gateway start.
- **Later additions:** a fake DNS for rotating records, traps at the link-local and gateway addresses (`forwarder.go:132`, `:136`), and a rival gateway.

**Flags:** `--fault-tolerance high_availability --fault-exclusions '^driver$'`. The first store run uses `resilient` plus driver-commanded SIGKILL as a shake-out.

## 4. Phased plan

| Phase | What is built | hull changes | Compute hours | Exit criterion |
|---|---|---|---|---|
| 0. Local spikes | Nested module with the root `replace` lines mirrored (`go.mod:125`, `:131`). Confirm instrumentation covers hull packages, the non-root unpack route, `flock` on the volume, and the registry name | None | 0 | `snouty validate` passes for `store` |
| 1. Store | Fixtures, registry, agent and worker, driver with guarantees 1, 3, 4, 5, 6 | None | 72 (12 + 12 + 24, plus 24 for one rerun) | A 24-hour run where instrumentation passes, the fault-dependent `Sometimes` are reached (killed pull healed, overlapping same-digest pulls, sweep skipped a held directory, layer retry), the eventually passes, and every failure is triaged |
| 2. Gateway | Instrumented `hull` (cgo on, `netgo` tag), guest simulator, upstreams, guarantees 2, 7, 8 | None | 72 | Same shape. Reached: rejected connection, pin expiry, gateway restart with guest rejoin |
| 3. Deepen | Assertions inside hull (staging retry `staging.go:106`, swap rollback `image.go:186`, egress refresh `egress.go:425`, stale-socket branches `gateway.go:732`). Rival gateway (#9), fake DNS, second storehost, assets (#10). Optionally extract prune/rmi selection to a portable package | Yes, your call | 72 | Each added assertion reached; a verdict on the three suspected weak spots |
| Reserve | Reruns after hull fixes, and one long soak per workload | — | 84 | — |

The total is 300.

**Build notes:**
- The release builds with `CGO_ENABLED=0` (`.goreleaser.yaml:40`). Antithesis needs cgo for coverage, so the `netgo` tag keeps the pure-Go resolver that the gateway uses (`network.go:360`).
- The instrumentor needs the SDK in the module. Add it inside the Dockerfile build stage, not in the committed `go.mod`.
- amd64 images on this Apple Silicon box mean emulated or cross-compiled builds. Keep them at `-p 2`.

## 5. Open questions

**For you:**
1. **Source changes.** Phases 1 and 2 need none beyond a new `antithesis/` directory. For phase 3 assertions, do you prefer a patch applied only in the Antithesis build, or a committed build-tagged shim?
2. **Priority.** I put the store first: it has the richest crash-fix history and no hull change. The gateway is the only real shipped Linux binary, so it can go first if you prefer; the cost is the same.
3. **Power-loss durability.** `SaveInstance` fsyncs (`store.go:508`), but the image publish path does not. If an Antithesis node kill drops unsynced data, is a torn image cache a bug or expected?
4. **Tier C.** Are you willing to move prune and rmi selection, or run's record protocol, out of darwin-tagged `package main`? Without that, prune safety is untestable here.
5. **hvi KVM and live guests.** They cannot run in Antithesis. Does that matter enough to plan separate coverage elsewhere?
6. **Two judgment calls on promises.** Is a published image briefly missing from `ListImages` during a concurrent pull a bug? Is a store shared across PID namespaces a supported case?
7. **Documented gaps.** Should the known-open windows above stay unasserted, or be surfaced as findings?
8. **Budget and reporting.** Is the 300-hour split acceptable, and where should findings go?

**For Antithesis (will be checked in the first short run otherwise):**
- Whether a named volume survives a node kill, and whether it can lose unsynced writes.
- Whether user-defined networks, subnets or static addresses are honoured.
- Whether a container name like `registry.localhost` works with hostname injection.

### Critical Files for Implementation
- pkg/ociclient/client.go
- pkg/store/store.go
- pkg/store/staging.go
- cmd/hull/gateway.go
- internal/netgw/egress.go

## Deferred

- Guarantee 3's "concurrent `CreateInstance` of one id succeeds exactly once"
  is not asserted. The driver treats a create that loses the race like any
  other failure; asserting it needs the driver to group overlapping creates.
