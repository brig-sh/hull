Decisions below; I verified each one that depends on code or tooling, read-only.

## Decisions

**1. Order: store first, gateway second.**
The store workload needs no hull change and covers two of your three example guarantees. It also has the densest crash-fix history (4fe6e84, 198f90f, 9d1718c, 06f845a). The gateway's cost is the guest simulator, so it waits.

**2. Hull assertions: committed build-tagged hook pair, per package.**
- `antithesis_on.go` (`//go:build antithesis`) defines small hook functions that call the SDK's `assert.*` with literal messages.
- `antithesis_off.go` (`//go:build !antithesis`) defines the same functions with empty bodies.
- Call sites are one-line `hookX(...)` calls that pass only values already computed.

Why this and not the alternatives:
- **Inline SDK calls:** the SDK's own no-op tag `no_antithesis_sdk` still links the SDK and evaluates arguments (Go SDK docs; `assert_noop.go` in v0.9.0). That touches the release binary.
- **A generic wrapper shim:** the instrumentor catalogs literal `assert.*` calls, so a wrapper would hide them and a never-reached assertion would pass silently.
- **A build-only patch:** CI never compiles it, so it goes stale as the tree moves.

The cost is that the feature branch's root `go.mod` gains the SDK require, because `go mod tidy` sees all tags. No SDK code is compiled into a release build. The `antithesis` tag is unused today; only darwin, linux and unix tags exist.

**3. Power loss: expected, not a bug. Exclude it from guarantees.**
- The only fsync in `pkg/store`, `pkg/ociclient` and `internal/bootassets` is `SaveInstance`'s (`pkg/store/store.go:508`, comment at `:505`).
- The docs promise "synced" only for `state.json` (`docs/storage.md:525`) and say nothing about power loss for images.

So guarantee assertions cover process kills only: the driver SIGKILLs one or all workers, with the page cache intact. Node kills stay on, because partitions come only with `high_availability`. The agent wipes and re-creates the store at every container boot and bumps an epoch. The driver resets its model and discards any check that straddles an epoch.

Before wiping, the agent logs (no assertion) whether the cache was torn, so the report can say how often it happens. This also removes the dependency on whether a named volume survives a node kill.

**4. Prune/rmi extraction: defer, zero budget now.**
It is a refactor of shipped darwin code (`cmd/hull/prune.go:179`, `cmd/hull/rmi_darwin.go:153`, `:192`). That is the riskiest change against "no release behaviour change", and it cannot be validated on Linux.

Its dangerous input is already covered at the store layer in phase 1: an unreadable `image.json` goes straight to `DeleteImage` with no re-read (`prune.go:241`, `removePruneTargets`). Revisit only if that assertion fails, or if 40 hours remain after phase 3.

**5. Budget: revised to 0 / 72 / 72 / 60 / 96.**

| Phase | Hours | Use |
|---|---|---|
| 0. Local checks | 0 | See item 7 |
| 1. Store | 72 | 12 `resilient` shake-out, 12 + 24 `high_availability`, 24 for one rerun |
| 2. Gateway | 72 | Same shape |
| 3. Deepen | 60 | Hooks, rival gateway, second storehost, fake DNS. Boot assets only if hours are spare |
| Reserve | 96 | 48 to verify fixes for findings, 48 for a final soak (24 per workload) |

Rules: no 24-hour run until a 12-hour run of that workload passes its checks. Unused rerun hours roll into the reserve. Stop and report at 300.

**6. Judgment calls.**
- **`ListImages` missing a published image during a concurrent pull: bug. Assert it, with its own message.**
  - Hull fixed the identical defect in `state.json` and called it a bug (`store.go:481`).
  - The consequences are concrete: `cachedDigest` resolves from `ListImages` (`cmd/hull/run.go:2757`), and prune deletes "no readable metadata".
  - The driver checks under a non-blocking store lock, so only the unlocked `SaveImage` (`store.go:252`, `:278`) can cause a failure.
- **Store shared across PID namespaces: supported by intent, tested later.** The code names the case (`pkg/store/staging.go:97`, `pkg/store/image.go:84`), but macOS never produces it. Phase 1 uses one container. A second storehost comes in phase 3, and findings that only reproduce there are labelled lower severity.
- **Documented open windows: do not assert.** The driver's model avoids them (holders are saved before the pull starts). A log marker records when one is reached, and the report lists them as known.

**7. Phase 0: what could kill the plan, and the checks in order.**

Already confirmed:
- **Hegel for Go exists:** v0.10.4 embeds `libhegel-linux-amd64.so` and loads it with dlopen, with no network at runtime. It needs Go 1.26.1 or later; hull is on 1.26.11. It writes the library to `~/.cache` or a temp directory, so the driver image needs one writable.
- **SDK:** v0.9.0, in the local module cache.
- **Instrumentation mode:** hull has no `go:embed`, cgo or linkname, so the default mode should work.
- **Dependency drift:** hull's `x/sys`, `x/tools`, `x/mod` and `x/sync` are already at or above what hegel and the SDK require, so nothing gets upgraded.

Checks to run, stopping at the first failure:
1. **Nested module resolves.** `antithesis/go.mod` with `replace github.com/brig-sh/hull => ..`, the two root replaces mirrored (`go.mod:125`, `:131`), and `godebug multipathtcp=0`. Build a trivial worker that calls `store.New` for linux/amd64. Fallback: harness mains inside the root module under the `antithesis` tag.
2. **Instrumentor reaches hull packages.** Build that worker with the toolexec, cgo on, and `ANTITHESIS_INSTRUMENT=github.com/brig-sh/hull`. Hull's sources sit outside the nested module's directory, so the default may skip them. Confirm `/symbols` names `pkg/store` files. If this and the fallback from check 1 both fail, the plan loses coverage guidance and thread pausing; this is the real kill check.
3. **Hegel driver starts.** A hello-world state machine in a `debian:trixie-slim` linux/amd64 container, non-root. Fallback: a Rust driver, with the store checks moved to a Go checker process.
4. **Instrumented gateway builds and serves.** Build `hull` with the toolexec and the `netgo` tag, start `network-gateway`, and connect to its `.qemu` socket.
5. **Non-root pull works.** Pull from `registry.localhost:5000` over HTTP and confirm it takes the manual-extractor route (`pkg/ociclient/unpack.go:263`, `:282`). Fallbacks: a baked CA; or accept the root path and state the fidelity gap.
6. **`flock` on directory descriptors** works across processes on the named volume (`staging.go:60`).
7. **`snouty validate`, then the 12-hour shake-out.** This is also the first test of the Antithesis-only unknowns: the `registry.localhost` container name and, for phase 2, user-defined subnets.

## Housekeeping

- The checkout is on `main` with an untracked `hvi-vmm/`. All work goes on a feature branch, for example `antithesis/workload`, in its own worktree.
- Findings go to `antithesis/FINDINGS.md` on that branch, plus the chat summary.

### Critical Files for Implementation
- pkg/store/store.go
- pkg/store/staging.go
- pkg/ociclient/client.go
- cmd/hull/gateway.go
- go.mod