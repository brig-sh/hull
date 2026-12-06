# Antithesis work log (agent working notes)

Branch: test/antithesis.
Budget: 300 compute hours total (default; user gave none). Split per notes/DECISIONS.md.
Task started: 2026-12-05.

## Skill pages read (re-read after compaction)
SKILL.md; antithesis/explainer.md; workflows/MODULE.md; workload/{MODULE,surface,languages,languages/go,layout,driver,harness,images,local-loop,run-loop}.md;
patterns/MODULE.md; properties/{MODULE,assertions,checks}.md; launch/MODULE.md.
Still to read when reached: triage/*, antithesis/faults.md.

## Runs launched
| run id | workload | hours cap | faults | result |
|---|---|---|---|---|
| 86732f7550bab7a138752060f8572f63-67-43 | store | 12 | resilient | all reached guarantees pass; workload fixes: one Always unreachable by construction; "full parallelism" efficiency warning |
| 032ae351e146ae5546e4ab32b9dc5c65-67-43 | store | 12 | high_availability | all properties pass; storehost restarted in 28 timelines; "full parallelism" warning |
| 79a826314f19068d6fb4456b0af5ff74-67-43 | gateway | 12 | high_availability | finding 5 (gateway panic, 19 timelines); trap never reached; workload bugs: upstream IPs change on restart, attach-failure log flood (11 GB) |
| b747f2bc98c950a49fbc9664c78109df-67-43 | gateway | 12 | high_availability | no crash with the guard; trap never reached; eventually passes 108x; forward-listing failed 17x: workload bug (stale DELETE from a timed-out request ran when a paused gateway resumed) |
| e5008275f2d0efe4f3b0cc579d09ed7c-67-43 | store | 24 | high_availability | all store properties pass (storehost restarted in 32 timelines, eventually 91x); "peak memory" 20x and "full parallelism" warnings. Store workload passes its exit check. Debug session showed store-driver at 19 GB RSS: rules started a goroutine per call and spun when no slot was free. |
| b37576cf29381468f9017cea8d7793b8-67-43 | gateway | 24 | high_availability | trap never reached; forwards, recovery (292x), reattach pass; workload bugs: driver concurrent map write (exit 2), a stale DNS reply on a reused guest port failed the refusal check once |
| 3b4c1c0f37e725677b6a2c6b2e144465-67-43 | store | 24 | high_availability | memory and parallelism now pass; hooks reached; finding 6 (commit fails behind a metadata refresh: 60 rollbacks, 22 refresh failures); 22 GB of driver logs (fixed) |
| 2f79cd861d9d7fbd831f2a244fb163eb-67-43 | store (verify branch: tests + fixes, read-only fixture files restored) | 24 | high_availability | fixes hold: metadata readable 524x, no vanished-directory failures, no failed commits (60 before), every fixture pulls 197x. Finding 7 (holder path leaves a bare directory). Workload bugs: eventually judged leftovers while a timed-out worker still ran (24x); "not complete" log flood |
| d76d7e28247f442a1dc7fc816860ffb4-67-43 | store (verify branch: #190-#195 after review, read-only fixtures restored) | 24 | high_availability | fixes hold: metadata readable 501x, no failed commits, no vanished-directory failures, every fixture pulls and no leftovers 187x. Instance readable/listed failed 1 of 460: workload bug (model reset on restart forgot a delete still in flight). Log limit still exceeded: per-ref messages escaped dedup |
| 83474e7a0845dc4ce99993271729f9ee-67-43 | gateway (test branch + #196, gvisor-tap-vsock v0.9.1, no patch) | 24 | high_availability | v0.9.1 holds: no container exits, trap never reached, all gateway properties pass, eventually 241x, log limit now passes. Five store/pull hooks unreached (cataloged into the gateway build; workload fix: no catalog for that build) |
| 83e3e305be4712b83f3c43300ad4558b-67-43 | store (final workload, all fixes merged) | 24 | high_availability | every store property passes (instance checks 506x, eventually 180x, storehost restarted in 86 timelines); memory and parallelism pass. Only "Logging output was limited" fails, ~19.6 GB, unchanged by the driver log fixes: most events are the SDK start-up record of each short-lived worker process |
| 392e6fd2b22eb3aea525751e75964f9a-67-43 | gateway (final workload, gvisor-tap-vsock v0.9.1) | 24 | high_availability | every gateway property passes (trap never reached, eventually 269x, stale socket hook 337x); logging, parallelism, container exits pass. Only "Peak memory usage" fails, 63 of 18k samples |

## Log
- Phase 0 check 1 passed: nested module with replace => ../ builds linux/amd64; hegel v0.10.4, SDK v0.9.0.
- Phase 0 checks 2-6 passed: instrumentor covers pkg/store (521 edges) and pkg/ociclient (534); hegel runs non-root in trixie-slim; registry.localhost container name resolves; flock across driver and storehost works.
- Local loop found findings 1-3 (FINDINGS.md) at 0 compute hours.
- `snouty validate` passes for store.
- First launch failed: the default docker config pushes through the user's
  gcloud helper, which may not push to the tenant registry. Fixed: launch.sh
  uses the Antithesis service account's docker config in
  ~/.antithesis/docker-config, as the brig workloads do.
- Gateway workload built; local loop and eventually pass. Planted violations
  confirmed both oracles fail when they should: an edited file in a published
  rootfs fails the tree check, a connection to the trap fails the Unreachable.
- Findings 3 and 4 confirmed natively on macOS.
- Final state, 2026-12-06: both workloads pass a 24-hour high_availability run of their final versions with every fix merged. Remaining failures are efficiency properties only: the store run's log volume (per-process SDK start-up records) and occasional peak memory in the gateway run. 240 of 300 compute hours used.
