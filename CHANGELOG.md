# Changelog

All notable changes to hull. Generated from the Conventional-Commits
history with git-cliff (`scripts/changelog.sh`); the release workflow does
not regenerate it, so run the script and commit the result when cutting a
release. History before v0.1.0-rc21 predates the import of this tree and
is kept below as it was generated then; v0.1.0-rc19 and rc20 were re-cut
imports of the same tree as rc21, and rc23 was a version bump only.

## [0.3.3] - 2026-12-09

### Bug Fixes

- Serve an hvi guest's agent connections on one worker thread, bound the control packets a guest can queue, set aside fewer descriptors for the agent, and let no thread under the seccomp filter start another, with hvi 0.1.0-rc.6

## [0.3.2] - 2026-12-06

### Bug Fixes

- Serve an hvi guest's network on a worker thread, take its link down when the gateway goes away, and turn off the offloads a tap's last user left, with hvi 0.1.0-rc.5

## [0.3.1] - 2026-12-06

### Bug Fixes

- Pull, re-pull and remove images that ship read-only directories, such as a 0555 /usr/bin ([#185](https://github.com/brig-sh/hull/pull/185))
- Keep the hard links of an image pulled on Linux ([#185](https://github.com/brig-sh/hull/pull/185))
- Remove instances made from images with read-only directories in hull rm ([#191](https://github.com/brig-sh/hull/pull/191))
- Keep the image another pull of the same digest published, rather than replace it under a run reading it ([#187](https://github.com/brig-sh/hull/pull/187))
- Keep image metadata whole when pulls, hull rmi and hull prune run at once, and leave no image without its files ([#190](https://github.com/brig-sh/hull/pull/190))
- Keep every hull exec of a burst of parallel ones, with boot-assets 0.2.3 ([#189](https://github.com/brig-sh/hull/pull/189), [#188](https://github.com/brig-sh/hull/issues/188))
- Let one network gateway at a time claim a socket, without making brig wait on its own lock ([#193](https://github.com/brig-sh/hull/pull/193))
- Keep the network gateway up when a write to one of its guests fails ([#197](https://github.com/brig-sh/hull/pull/197))
- Keep a gateway guest that stops reading from stalling the others ([#198](https://github.com/brig-sh/hull/pull/198), [#174](https://github.com/brig-sh/hull/issues/174))
- Retry the release dmg detach for longer ([#182](https://github.com/brig-sh/hull/pull/182))

### Tests

- Cover whiteouts and link replacements under read-only directories ([#192](https://github.com/brig-sh/hull/pull/192))

## [0.3.0] - 2026-12-03

### Bug Fixes

- Check the host name in the initrd
- Pass --hostname to the container boot

### Build

- Require Go 1.26.11

### Documentation

- Add 0.2.0

### Features

- Boot the release hull is built for
- Boot hull's guests through /init
- Add --hostname for the guest's host name
- Add --env-fd to keep guest env out of hull's own environment

### Miscellaneous

- Move hvi to 0.1.0-rc.4
- Move to boot-assets 0.2.2
- Move to brig-sh/boot-assets
- Move urunc to NOFireAI/urunc_fork

## [0.2.0] - 2026-11-19

### Bug Fixes

- Name the published urunc that joins hvi to a gateway
- Keep readiness probes of the QEMU socket off the switch
- Fail a Linux run whose task is not a VM
- Give a Linux instance the default seccomp profile
- Accept index entries typed as image configs
- Leave telemetry alone in hull version
- Retry in hull rm a detach that failed at postStop
- Warn when the gateway check never sees the task
- Forget a departed guest's MAC in the gateway's ARP cache
- Boot a Linux instance on hvi again
- Keep commas in the values of run's and exec's flags
- End the execs a killed hull left when an instance stops
- Ignore a relative XDG_RUNTIME_DIR for the containerd socket
- Start the test containerd without SIGHUP ignored

### Build

- Disable MPTCP listeners with godebug in go.mod

### Documentation

- Match the hvi facts to the 0.1.0-rc.3 release
- Say what divertLinkLocal is read from, and what version drops
- Say what forgetDeparted's read order does not cover
- Name urunc's own switch for its terminal filter
- Add the 0.1.0 changelog section

### Features

- Show a Linux gateway guest's address and MAC
- Print a Linux instance's monitor command line in inspect
- Report the guests on a gateway in GET /members
- Report what the build can do in hull version --json
- Print a Linux instance's gateway socket in hull inspect
- Join a Linux instance to a network gateway
- Run hull network-gateway on Linux
- Read CONTAINERD_ADDRESS and CONTAINERD_NAMESPACE on Linux
- Take the instance names nerdctl takes on Linux
- Boot a Linux instance on rc21's urunc and its hvi monitor
- Take --shared-dir on Linux
- Report a Linux instance's network in hull inspect
- Accept ps -a
- Attach a Linux instance to a CNI network with --net shared
- Give each Linux instance a container ID of its own
- Take --env-file on Linux
- Take --snapshotter on Linux
- Run commands in instances through containerd on Linux

### Miscellaneous

- Move hvi to 0.1.0-rc.3
- Move the root go.mod to urunc 5c6bc70

### Refactor

- Move the Linux start check out of net_linux.go
- Build the macOS command tree in newApp
- Keep the gateway's member side in a macOS file
- Share the ps command
- Name the bundle's install directories on their own
- Share the stop and rm commands
- Share exec's setup and the following of resizes
- Say where a refused user came from at the caller
- Share the terminal size lookup
- Share the exec command

### Tests

- Check the urunc keys against the bundle's urunc
- Keep the exec test's instance log out of the user's state
- Check that exec's signal and resize loops end
- Check the grace after SIGKILL without a racing daemon
- Give each test task a cgroup of its own

## [0.1.0] - 2026-10-30

### Bug Fixes

- Take over an owner-less stale lock
- Count hard links once when sizing the overlay-block lower
- Send no metrics sample once the sampler is stopped
- Read the endpoint when an event is sent
- Send no sample once the attach has ended
- Exit when the guest powers off
- Learn no link-local address for a named divert
- Check the namespace and name where the log path is built
- Say when no boot assets have been fetched yet
- Never dial the gateway's own address
- Print image labels after a pull on one line, escaped
- Refuse a --platform with an empty part
- Re-unpack an image whose rootfs lost entries
- Lock staging directories through publication and cleanup

### Build

- Depend on e2fsprogs
- Refuse an hvi release that Apple has not notarized
- Pin a signed hvi release, not a submodule
- Detect the host OS and add a linux target
- Bump github.com/moby/sys/user from 0.4.0 to 0.4.1

### Documentation

- Document HULL_ROOTFS_MODE and HULL_HVI_ROOTFS_UPPER
- Say which boot assets hull needs, and that .local is HTTPS only
- Drop the submodule and Rust from the build prerequisites
- Add the rc31 changelog section

### Features

- Add HULL_ROOTFS_MODE=overlay-block for container boots
- Cache a read-only ext4 image per image digest
- Add --disk and --disk-ro block devices
- Add overlay upper layers for hvi roots
- Read instance logs on Linux
- Stop instances through containerd on Linux
- Divert a link-local address
- Run detached instances through containerd and urunc on Linux
- List, inspect and remove instances through containerd on Linux
- Add hull assets to the Linux CLI
- Log a refused DNS query by type, once per interval
- Remove images through containerd on Linux
- Divert bound destinations to a socket
- Add hull version to the Linux CLI
- Pull images through containerd on Linux
- List images through containerd on Linux
- Connect to containerd in a hull namespace
- Add the Linux command tree with an images verb
- Build the hull CLI on Linux

### Miscellaneous

- Say which runs hand urunit the command in urunit.conf
- Move urunc to feat/linux-hvi-v050
- Bump hvi-vmm for the flock hang

### Refactor

- Set the guest's network in one place
- Put unikernelCommandLine's doc comment back on it
- Take the container boot command line from urunc
- Share the logs command and the log reading
- Move the guest output filter out of exec.go
- Share the stop flag whose meaning does not depend on the OS
- Share the namespace cleanup of the daemon tests
- Split the boot file checks out of run.go
- Share the run flags whose meaning does not depend on the OS
- Move the run arguments shared with Linux out of run.go
- Share the instance table with Linux
- Split assets into the command and the macOS store parts
- Pick the default boot asset directory in per-OS files
- Split the interval check out of rejectLog
- Split rmi into the resolution and the macOS store parts
- Match images against a reference without a store
- Unpack layers with containerd v2's archive package
- Move the pull progress line out of pkg/ociclient
- Move the --platform parser out of pkg/ociclient
- Share the image listing writers with Linux

### Tests

- Check the console and a static address in the boot command line
- Follow go-containerregistry on .local registries
- Remove the e2e harnesses' instances before and after they run
- Give every daemon test a namespace of its own
- Widen the reply wait for the shared CI Mac
- Draw another port when the probed one is taken

## [0.1.0-rc31] - 2026-10-06

### Bug Fixes

- Preserve cancellation and ignored hangups
- Clean up interrupted instance creation
- Publish creating state before image preparation
- Distinguish unreadable instance state from absence
- Keep the queues in debug mode
- Keep the state outside the store
- Send unknown for a stray token

### Build

- Bump golang.org/x/crypto to v0.56.0 and go to 1.26.6
- Bump github.com/cilium/ebpf from 0.17.3 to 0.22.0

### Documentation

- Add the rc30 changelog section

### Features

- Let a wrapper queue an event
- Report the platform and Linux OS
- Let a wrapper send events itself
- Report a wrapper's version

### Miscellaneous

- Pin urunc to the agent output fix
- Bump hvi-vmm for the vsock close and credit fixes
- Route Dependabot pull requests like forks in the signing lanes

### Refactor

- Make the client a module

### Tests

- Ignore SIGHUP with a shell trap instead of nohup
- Cover detached launch and creating record rollback

## [0.1.0-rc30] - 2026-10-04

### Bug Fixes

- Listen on <socket>.qemu when --qemu-socket is not given
- Refuse --net shared on hvi without the gateway
- Match gateway by kernel argv, not command-line substrings
- Stop failed-up teardown in reverse order and report errors
- Name the renderer's repository path in the channel cask banner
- Render the stable hull cask for the tap from the release
- Name the version in the channel cask's url
- Write a hull@main cask Homebrew 7 can tap
- Publish each channel build as its own release

### Build

- Bump google.golang.org/grpc from 1.83.0 to 1.83.2
- Bump github.com/containerd/containerd from 1.7.33 to 1.7.36

### Documentation

- Name the right socket in the gateway pre-flight entry
- Keep the hvi networking rationale in networking.md
- Describe hvi networking as refused, and say why
- Add the rc29 changelog section

### Miscellaneous

- Bump hvi-vmm for FUSE_DAX guests

### Refactor

- Drop the hvi resolver branch the refusal made unreachable
- Extract composeUp teardown into a function

### Tests

- Cover down order, health checks, and service hooks

## [0.1.0-rc29] - 2026-09-25

### Bug Fixes

- Open the cask PR from its own branch
- Name a refused port mapping as the file writes it
- Exit clean on a signalled shutdown
- Divert on a declared family, and say what is not rendered

### Documentation

- Say each point once, and say what the code does
- Describe removing images and reclaiming disk space
- Add the rc28 changelog section

### Features

- Publish a main and an experimental Homebrew channel
- Report the build behind the binary
- Publish a guest port while the gateway is running
- Warn when a guest ignores the address it was given
- Build the guest command line with urunc
- Add hull store compact
- Add hull prune
- Add hull rmi
- Add an image-removal API to the store

### Miscellaneous

- Bump hvi-vmm for the SYNCFS shutdown hang
- Bump hvi-vmm to main
- Pin hvi to main and urunc to the unikraft branch

### Tests

- Fetch a page from a unikernel through the gateway

## [0.1.0-rc28] - 2026-09-11

### Bug Fixes

- Depend on cosign from the generated cask
- Accept a comma decimal separator from ps
- Rearm the sampler after the interval settles, not before
- Let the qemu script's CPU check actually run
- Measure cpu_pct as a rate, not ps' %cpu column
- Refuse to unlink a socket we cannot classify
- Require a checkpoint's named artifacts to exist

### Documentation

- Stop cpu_pct's table row promising a 100 ceiling
- Describe cpu_pct as a rate, and name the hvi backend
- Refresh the brand marks to the pixel wordmark
- Describe the self-test cases as they run now
- Correct what the harnesses and CI actually do
- Repoint the checkpoint citations at the rewritten page
- Correct claims the reference pages made about the code
- Replace the README with a task-oriented documentation set
- Correct three flag help strings that had drifted

### Features

- Promote schema_version to an OTLP attribute

### Tests

- Cover the metrics sample and its failure modes
- Pin the terminal filter policy across Go and Swift
- Drop the timeout dependency from the harness self-test
- Address review findings on the harness and guard tests
- Call hull ps, not hull ps -a
- Give the fuzz targets real invariants and seeds
- Make the boot harnesses fail on real failures
- Stop skipping the stop-intent guard tests

### Miscellaneous

- Validate the release config on every change, rather than first reading it on a tag

## [0.1.0-rc27] - 2026-09-08

### Build

- Bump hvi-vmm to c5305f9: virtio-fs serves FORGET, bounds the host resources a guest can pin and leaves host setuid and setgid bits alone on chmod; the macOS VM ends on a failure instead of hanging; x86 serial moves to vm-superio

### Miscellaneous

- Notarize releases on a runner that reaches Apple
- Sync the hvi-vmm submodule URL before fetching it in CI

## [0.1.0-rc26] - 2026-09-08

### Bug Fixes

- Restore the short flags on run, restore, logs, rm and stop
- Refuse a unix socket path the kernel cannot bind
- Say why a checkpoint failed instead of timing out
- Build hvi from the submodule so its toolchain pin applies
- Serve the DNS records the gateway was started with

### Build

- Pin urunc to urunc-dev/urunc feat/initrd-hvi-backend-v0.8.0

### Documentation

- Say what make macos builds and what CI runs
- Regenerate through rc25 and stop claiming CI does it
- Replace the two legacy READMEs
- Document the gateway flags and the checkpoint knobs
- Say where the state lives and what the prompt prints
- Match the compose reference to the shipped command
- Bring the README up to the hull we ship
- Complete the sentences the import cut
- Add release, CI, coverage, Go and license badges
- Add AI policy
- Say a host rule authorizes an address, not a name
- Say that a policy covers a gateway, so give each sandbox one
- Say that refreshed addresses are not held per guest
- State what egress filtering leaves alone

### Features

- Re-resolve the named hosts in the egress rules on a timer
- Add the --egress-default and --egress-allow/deny flags
- Gate and pin DNS so host globs are enforceable
- Enforce the egress policy in the netstack forwarders
- Add the egress policy rules and the DNS pin table

### Refactor

- Build the netstack in-repo, not via virtualnetwork

### Tests

- Prove egress filtering with real bytes on real sockets

## [0.1.0-rc25] - 2026-08-28

### Miscellaneous

- Correct the copyright holder in file headers
- Bump hvi-vmm to main and follow the xattr rename

## [0.1.0-rc24] - 2026-08-25

### Bug Fixes

- Move reference matching into the store and fix the listing split

### Features

- Print the store's records as JSON with full digests
- Accept a directory handle for a share

## [0.1.0-rc22] - 2026-08-25

### Bug Fixes

- Name the real reason a cached image was rejected
- Stop a pull when its context is cancelled
- Keep an index digest inside its own repository
- Keep matching the reference an image was pulled under
- Resolve a digest reference against the local store
- Record the index digest a pull resolved through

### Documentation

- List every command in the README

### Miscellaneous

- Bump to the last of the descriptor path layer
- Bump to the attribute stages
- Bump to the descriptor path layer
- Bump off the stale-descriptor bug
- Bump to the fd-relative lookup and getattr

### Tests

- Fold the image seeding helpers into one

## [0.1.0-rc21] - 2026-08-19

### Features

- Add hull, a microVM runtime for macOS

## [0.1.0-rc18] - 2026-08-09

### Bug Fixes

- Wait for delivery on exit so detached runs report

## [0.1.0-rc17] - 2026-08-09

### Bug Fixes

- Measure the vz VM's XPC helper, not the launcher

## [0.1.0-rc16] - 2026-08-09

### Features

- Sample detached VMs while a session is attached

## [0.1.0-rc15] - 2026-08-07

### Bug Fixes

- Cap crash stacks below the collector body limit

### Documentation

- Align the consent-version paragraph with the client

### Features

- Crash reporting via queue-and-upload-next-run
- Wire command/start/end/metrics events into the CLI
- Client package, consent flow and telemetry subcommand

## [0.1.0-rc14] - 2026-08-01

### Bug Fixes

- Pin the keychain codesign uses, not the search list

## [0.1.0-rc13] - 2026-08-01

### Bug Fixes

- Refuse to package an ad-hoc signed tarball
- Sign the Homebrew tarball with the Developer ID

## [0.1.0-rc12] - 2026-08-01

### Bug Fixes

- Reject out-of-range and negative mem_limit
- Cap the size of user-supplied text files
- Refuse instance names that escape the store
- Run the rosetta wrapper natively and fix the binfmt mask
- Close the supervision gaps review found
- Record deliberate stops on every path, and prove it
- Keep teardown and deliberate stops ahead of the supervisor
- Pre-warm the one-shot agent session before running the job
- Apply the host TERM as a default, not an override
- Write urunit.conf 0600, it carries the guest env
- Follow resizes on the descriptor the size came from
- Size only from the descriptors handed in, not /dev/tty
- Size the pty from the terminal, not stdout
- Propagate store-dir in compose logs

### Documentation

- Lead the README with installing, not building
- Add contributing guide with the NOFire git guidelines
- Correct stale no-exec-facility claims

### Features

- Wire Rosetta translation for amd64 rootfses
- Allow pulling an explicit platform
- Add a --rosetta translator share
- Honor restart policies in the project supervisor
- Accept a bare --env VAR, inheriting it from the host
- Exec layer: compose exec, exec healthchecks, hooks, top
- Record exit status and run one-shot services as jobs
- Named volumes
- Variable interpolation and env_file
- Add config subcommand and warn on every ignored key

### Miscellaneous

- Add issue and PR templates

### Tests

- Fuzz the compose parsers and the name/volume invariants
- Prove the amd64-under-translation path end to end
- Assert the exit code is reachable, not just recorded
- Drive the real stop path, not just the helper
- Add out-of-scope status and re-base the headline score
- Add compose-spec capability manifest and guards
- Vendor pinned compose-spec JSON schema

## [0.1.0-rc11] - 2026-07-20

### Bug Fixes

- Check the progress writer's error returns
- Make image pulls reliable

### Features

- Report progress while pulling an image

### Performance

- Skip the unpack when the digest is unchanged

### Revert

- Keep containerd's archive.Apply

## [0.1.0-rc10] - 2026-07-19

### Features

- Add --pull to control image resolution

## [0.1.0-rc9] - 2026-07-19

### Bug Fixes

- Heal a store poisoned by an interrupted pull
- Make fetched kernel artifacts host-readable
- Disable Go VCS stamping in guest builds

### Miscellaneous

- Split the guest images into urunc-images

## [0.1.0-rc8] - 2026-07-18

### Bug Fixes

- Re-sign tarball binaries as standalone code

## [0.1.0-rc7] - 2026-07-18

### Bug Fixes

- Mount --shared-dir shares on QEMU

### Tests

- Add shared-folder smoke tests

## [0.1.0-rc6] - 2026-07-18

### Documentation

- Add a usage reference for the compose command
- Document and script the Claude Code guest image build

### Features

- Automate changelog + release notes
- Build =y virtio-fs/gpu arm64 kernel
- Add Claude Desktop guest image
- --gui mode (windowed VZVirtualMachineView)
- --gui flag for windowed instances

### Tests

- Tolerate the job ending before ^C in job-control test ([#34](https://github.com/brig-sh/hull/pull/34))

## [0.1.0-rc5] - 2026-07-17

### Bug Fixes

- Bump every release-anchored tap formula
- Open the tap PR as the org release bot

## [0.1.0-rc4] - 2026-07-17

### Features

- One-shot release workflow

## [0.1.0-rc3] - 2026-07-17

### Bug Fixes

- Apply whiteouts and hard links in the fallback extractor

### Features

- Run sessions as the image-configured or requested user

## [0.1.0-rc2] - 2026-07-17

### Bug Fixes

- Check the deferred Close error in exec
- Fall back to anonymous pull when credentials are unavailable
- Make image pulls atomic
- Don't get suspended by SIGTTOU after the VMM exits
- Raw host tty for the Vz console — kills the double echo
- Terminal-handling pass for foreground runs
- Total timeout budget and pid-identity guard
- Docker-parity review round
- Socket hygiene, fd-passing hardening, service DNS
- Strict --mac and configurable stop grace
- Review round 1 — staging, cleanup, discovery, volumes
- Resolve all golangci-lint findings

### Build

- Consume urunc via the NOFireAI fork instead of a local path

### Documentation

- Document brew trust for the private tap
- Checkpoint/restore guide for the Vz backend
- Log the boot, rootfs and launch-prologue increments
- Darwin upstreaming analysis, convergence progress, and Phase 2 seams
- Add compose stack review notes and macOS landscape comparison
- Review follow-ups
- Mark Phase 3 lifecycle and storage as implemented
- Record the vmnet NAT guest isolation finding
- Add exploration of docker-compose support
- Explain the urunc fork pin and how to refresh it

### Features

- Run commands in a running instance via urunit-agent
- Package a Homebrew tarball and publish releases on tags
- Add checkpoint and restore commands
- Checkpoint and restore VM state
- Adopt the converged urunc fork
- Drag-to-Applications DMG with branded icons
- QEMU services are full citizens
- QEMU gateway networking and tagged shares on both backends
- Accept QEMU stream members
- TCP healthchecks, gated depends_on, all volumes
- Repeatable --shared-dir mounted at the guest path
- Force stop when the guest ignores requestStop
- Try SIGTERM before SIGKILL
- Gateway-backed networking with static IPs and ports
- Join the gateway with --gateway-sock/--gateway-ip
- Back the NIC with an inherited fd via --net-fd
- User-mode network gateway on gvisor netstack
- Up/down/ps/logs for a compose-file subset
- Guest IP discovery, env/command overrides, --add-host
- Instance MAC/IP fields, duplicate-name check, store lock
- Accept --mac for a deterministic NAT device address
- Import hull CLI, vz-runner, docs, and tests

### Miscellaneous

- Bump urunc pin to darwin/converge rebased on latest upstream main
- Pin urunc to cleaned-up darwin/converge branch
- Refresh go.sum for urunc dependency bumps

### Tests

- Checkpoint/restore PTY harness
- Marker-based boot waiting and failure transcripts in the harness


