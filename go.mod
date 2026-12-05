module github.com/brig-sh/hull

go 1.26.11

godebug multipathtcp=0

require (
	github.com/brig-sh/hull/pkg/telemetry v0.0.0-00010101000000-000000000000
	github.com/compose-spec/compose-go/v2 v2.14.0
	github.com/containerd/containerd/v2 v2.4.2
	github.com/containerd/errdefs v1.0.0
	github.com/containerd/log v0.2.0
	github.com/containerd/platforms v1.0.0-rc.5
	github.com/containernetworking/cni v1.3.1
	github.com/containers/gvisor-tap-vsock v0.8.9
	github.com/cyphar/filepath-securejoin v0.7.0
	github.com/distribution/reference v0.6.0
	github.com/google/go-containerregistry v0.22.0
	github.com/hashicorp/go-version v1.9.0
	github.com/inetaf/tcpproxy v0.0.0-20250222171855-c4b9df066048
	github.com/miekg/dns v1.1.72
	github.com/moby/sys/userns v0.2.1
	github.com/opencontainers/go-digest v1.0.0
	github.com/opencontainers/image-spec v1.1.1
	github.com/opencontainers/runtime-spec v1.3.0
	github.com/sirupsen/logrus v1.10.2
	github.com/urfave/cli/v3 v3.14.0
	github.com/urunc-dev/urunc v0.8.2-0.20261201194151-4b4e8a72f618
	golang.org/x/sys v0.50.0
	golang.org/x/term v0.47.0
	gopkg.in/yaml.v3 v3.0.1
	gvisor.dev/gvisor v0.0.0-20240916094835-a174eb65023f
)

require (
	cyphar.com/go-pathrs v0.2.6 // indirect
	github.com/BurntSushi/toml v1.6.0 // indirect
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/Microsoft/hcsshim v0.15.0 // indirect
	github.com/aperturerobotics/protobuf-go-lite v0.19.0 // indirect
	github.com/apparentlymart/go-cidr v1.1.1 // indirect
	github.com/cavaliergopher/cpio v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/checkpoint-restore/go-criu/v8 v8.5.0 // indirect
	github.com/containerd/cgroups/v3 v3.1.3 // indirect
	github.com/containerd/console v1.0.5 // indirect
	github.com/containerd/containerd/api v1.12.0 // indirect
	github.com/containerd/continuity v0.5.0 // indirect
	github.com/containerd/errdefs/pkg v0.3.0 // indirect
	github.com/containerd/fifo v1.1.0 // indirect
	github.com/containerd/log/otel v0.1.0 // indirect
	github.com/containerd/plugin v1.1.0 // indirect
	github.com/containerd/ttrpc v1.2.10 // indirect
	github.com/containerd/typeurl/v2 v2.3.0 // indirect
	github.com/coreos/go-systemd/v22 v22.7.0 // indirect
	github.com/docker/cli v29.7.2+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.3 // indirect
	github.com/docker/go-connections v0.7.0 // indirect
	github.com/docker/go-units v0.5.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-viper/mapstructure/v2 v2.4.0 // indirect
	github.com/godbus/dbus/v5 v5.2.4 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/google/gopacket v1.1.19 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/insomniacslk/dhcp v0.0.0-20240710054256-ddd8a41251c9 // indirect
	github.com/jackpal/gateway v1.2.0 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mattn/go-shellwords v1.0.13 // indirect
	github.com/moby/locker v1.0.1 // indirect
	github.com/moby/sys/capability v0.5.0 // indirect
	github.com/moby/sys/mountinfo v0.7.3 // indirect
	github.com/moby/sys/signal v0.7.1 // indirect
	github.com/moby/sys/user v0.4.1 // indirect
	github.com/mrunalp/fileutils v0.5.1 // indirect
	github.com/nubificus/hedge_cli v0.0.3 // indirect
	github.com/opencontainers/cgroups v0.1.1 // indirect
	github.com/opencontainers/runc v1.5.3 // indirect
	github.com/opencontainers/selinux v1.15.1 // indirect
	github.com/pierrec/lz4/v4 v4.1.33 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/rs/zerolog v1.35.1 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.1 // indirect
	github.com/seccomp/libseccomp-golang v0.12.0 // indirect
	github.com/u-root/uio v0.0.0-20240224005618-d2acac8f3701 // indirect
	github.com/vishvananda/netlink v1.3.1 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	github.com/xhit/go-str2duration/v2 v2.1.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.71.0 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/sdk v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	go.yaml.in/yaml/v4 v4.0.0-rc.4 // indirect
	golang.org/x/crypto v0.58.0 // indirect
	golang.org/x/mod v0.41.0 // indirect
	golang.org/x/net v0.61.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.org/x/tools v0.51.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261019180522-ce908d29299b // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gotest.tools/v3 v3.5.0 // indirect
)

// The darwin work hull depends on -- the Vz backend, exec, console, the GUI
// window flags, the HVI backend, the generic container initrd and its kernel
// command line -- is the brig branch of NOFireAI/urunc_fork: urunc main at
// 310ea12 with the brig line on top. The fork keeps the module path
// github.com/urunc-dev/urunc, so hull requires that path and the replace below
// takes it from the fork, both at the same commit. boot-assets PINS and
// community-images agent.mk pin that commit too. Its command line expects the
// single-binary initrd that boot-assets builds from the same commit. urunc's
// own runs hand that initrd the container's command in urunit.conf. hull's
// macOS runs write it to /urunc-cmd instead.
replace github.com/urunc-dev/urunc => github.com/NOFireAI/urunc_fork v0.8.2-0.20261201194151-4b4e8a72f618

// The telemetry client is a module of its own so that brig, which sends its
// own events through it, can link it without taking hull's dependencies along.
// hull builds it from this tree: a change to the client and its use here land
// in one commit, and the version above is a placeholder the replace resolves.
replace github.com/brig-sh/hull/pkg/telemetry => ./pkg/telemetry

// The network gateway's switch comes from NOFireAI's fork of
// gvisor-tap-vsock: v0.8.9 plus one guard, on the fork's nofire/v0.8.9
// branch. Upstream's switch panics when it sends to a member a failed write
// has just disconnected, and the panic takes the whole gateway down. Upstream
// fixed it in v0.9.1, which needs a newer gVisor and changes APIs netgw uses;
// drop this replace when hull moves to it.
replace github.com/containers/gvisor-tap-vsock => github.com/NOFireAI/gvisor-tap-vsock v0.8.10-0.20261205192200-d4fec98e5b8f
