# Antithesis workloads for hull

[Antithesis](https://antithesis.com) runs a Docker Compose deployment in a
deterministic simulation, injects faults, and reports which assertions held.
It runs Linux x86-64 containers with no nested virtualization, so it cannot
boot a guest. These workloads test the parts of hull that run without one.

Findings are in [FINDINGS.md](FINDINGS.md). The plan and the decisions behind
it are in [notes/](notes/).

This is a Go module of its own, so the Antithesis SDK and hegel stay out of
hull's `go.mod`. It builds hull's packages from this tree through a `replace`.

## store

Tests `pkg/store` and the pull path in `pkg/ociclient` under concurrent
operations, killed processes, network faults and restarts.

- `registry`: an in-memory OCI registry serving generated fixture images
  (`internal/fixtures`): whiteouts, an opaque directory, hard links,
  case-differing names, root-owned files, a multi-arch index, one manifest
  under two repositories, and a tag the driver moves.
- `storehost`: `store-agent` runs each operation as its own `store-worker`
  process, as separate hull commands would, and kills one when asked. It
  wipes the store at every boot. Faulted.
- `driver`: a hegel state machine (`cmd/store-driver`). It pulls, removes
  images, sweeps, writes and deletes instance records, moves the tag, kills
  workers, and reads the store from the shared volume as another hull
  process would. Not faulted.

Properties:

- A complete published image holds exactly its fixture's tree, is never
  short of the entry count its pull recorded, and its `image.json` is readable
  and names its own digest. Checked under the store lock.
- Every published image directory names a fixture digest.
- A pull resolves a reference to an image the registry serves for it.
- A pull with no concurrent removal of its image never fails because a
  directory it used vanished.
- An instance record whose first save finished is readable, listed, and reads
  back the latest acknowledged save or one that overlapped the read.
- Once faults stop: every fixture pulls and is complete, a sweep succeeds and
  leaves no staging directories, and the store lock is free.

Known cost: the store run exceeds Antithesis's "Logging output was limited"
property (about 20 GB in 24 compute hours). The driver's own logging is
rate-limited; the volume comes from one short-lived worker process per
operation, each starting the SDK. That design is what lets a kill land inside
a single "hull command".

Power loss is out of scope: hull syncs only `state.json`, so the storehost
wipes its store at boot rather than judge what a restart left.

### Run it

```sh
store/scripts/local.sh 300                           # local loop, coverage builds
EVENTUALLY_AFTER_SECONDS=90 store/scripts/local.sh 150   # local loop with the eventually
store/scripts/launch.sh 12 high_availability         # Antithesis run, 12 compute hours
```

Local evidence goes to `runs/` (git-ignored). The images build for
linux/amd64; on Apple Silicon that is emulated and takes about five minutes
cold.

## gateway

Tests `hull network-gateway`, the real Linux binary, built with
instrumentation. Guests are simulated: `internal/guest` runs a gVisor network
stack whose link is the gateway's QEMU stream socket.

- `gateway`: `hull network-gateway` with `--egress-default deny`, allowing
  `up-allowed` by name and `up-cidr` by address. Faulted.
- `up-allowed`, `up-cidr`: echo servers that name themselves first.
- `trap`: a destination no rule allows. Any TCP connection or UDP datagram
  that reaches it fails `a guest's traffic reaches a destination the egress
  policy denies`.
- `up-allowed`, `up-cidr` and `trap` are kept out of container faults
  (`scripts/launch.sh`). A restarted container comes back on a new address,
  and the gateway's cidr rule and the driver's view of which address is the
  trap are fixed at start, so the trap property is sound only while these
  addresses hold. Partitions and faults on the gateway still cut it off from
  them.
- `driver`: three guests that attach and detach, resolve names through the
  gateway, connect out, try the trap, and publish, withdraw and use host
  forwards into themselves through the gateway's API.

Properties: nothing reaches the trap; a query for a name no allow rule covers
is refused; an allowed name resolves to its address; allowed connections
reach the destination dialed and carry bytes unchanged; a host forward reaches
the guest it was published to, carries bytes unchanged, and is listed until
withdrawn; once faults stop, the API serves and every guest reaches an allowed
destination.

```sh
gateway/scripts/local.sh 150
EVENTUALLY_AFTER_SECONDS=60 gateway/scripts/local.sh 120
gateway/scripts/launch.sh 12 high_availability
```
