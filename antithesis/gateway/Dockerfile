# Images for the gateway workload. Build context: the repository root.
FROM golang:1-trixie AS build
RUN go install github.com/antithesishq/antithesis-sdk-go/tools/antithesis-go-toolexec@v0.9.0
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/telemetry/go.mod pkg/telemetry/go.sum* pkg/telemetry/
COPY antithesis/go.mod antithesis/go.sum antithesis/
RUN --mount=type=cache,target=/go/pkg/mod go mod download && cd antithesis && go mod download
COPY . .
# FINDINGS.md 5: gvisor-tap-vsock v0.8.9 crashes the gateway when a frame is
# sent to a member that was just disconnected. With PATCH_GTV set and an
# unguarded switch in the module hull builds against, hull is built against a
# copy with upstream's guard (v0.9.1) applied, so runs can explore past that
# known crash. A hull that already has the guard, from #194's fork or from
# v0.9.1, is built as is. Set PATCH_GTV= to test hull as shipped.
ARG PATCH_GTV=1
RUN --mount=type=cache,target=/go/pkg/mod \
    d=$(go list -m -f '{{if .Replace}}{{.Replace.Dir}}{{else}}{{.Dir}}{{end}}' github.com/containers/gvisor-tap-vsock) && \
    if [ -n "$PATCH_GTV" ] && grep -q '^		conn := e.conns\[id\]$' "$d/pkg/tap/switch.go"; then \
      cp -r "$d" /gtv && chmod -R u+w /gtv && \
      sed -i 's/^		conn := e.conns\[id\]$/		conn, ok := e.conns[id]\n		if !ok {\n			return nil\n		}/' /gtv/pkg/tap/switch.go && \
      grep -q 'conn, ok := e.conns\[id\]' /gtv/pkg/tap/switch.go && \
      go mod edit -replace github.com/containers/gvisor-tap-vsock=/gtv && \
      echo "gvisor-tap-vsock switch guard applied"; \
    else \
      echo "gvisor-tap-vsock switch built as is"; \
    fi
ENV CGO_ENABLED=1 ANTITHESIS_INSTRUMENT=github.com/brig-sh/hull GOFLAGS=-tags=netgo,antithesis
ARG COVERAGE=
# hull itself, with coverage but no assertion catalog. The binary carries
# the store and pull hooks too, which this workload never reaches; cataloged,
# each would fail its run as never reached. Uncataloged, a hook reports only
# when it is hit. (ANTITHESIS_EXCLUDE would be the narrower tool, but the
# instrumentor panics with it.)
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    export ANTITHESIS_SKIP_CATALOG=true && \
    mkdir -p /out && \
    if [ -n "$COVERAGE" ]; then \
      ANTITHESIS_SKIP_COVERAGE=true go build -p 2 -toolexec=antithesis-go-toolexec -cover -covermode=atomic \
        -coverpkg=github.com/brig-sh/hull/... -o /out/hull ./cmd/hull; mkdir -p /symbols; \
    else \
      go build -p 2 -toolexec=antithesis-go-toolexec -o /out/hull ./cmd/hull; \
    fi
WORKDIR /src/antithesis
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    for b in gw-driver gw-upstream; do \
      if [ -n "$COVERAGE" ]; then \
        ANTITHESIS_SKIP_COVERAGE=true go build -p 2 -toolexec=antithesis-go-toolexec -cover -covermode=atomic \
          -coverpkg=github.com/brig-sh/hull/... -o /out/$b ./cmd/$b || exit 1; \
      else \
        go build -p 2 -toolexec=antithesis-go-toolexec -o /out/$b ./cmd/$b || exit 1; \
      fi; \
    done

FROM debian:trixie-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl jq procps dnsutils netcat-openbsd iproute2 && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p /sock /coverage/gateway /coverage/driver /coverage/upstream
COPY --from=build /symbols /symbols

FROM base AS gateway
COPY --from=build /out/hull /usr/local/bin/
COPY antithesis/gateway/gateway.sh /usr/local/bin/gateway.sh
CMD ["/usr/local/bin/gateway.sh"]

FROM base AS upstream
COPY --from=build /out/gw-upstream /usr/local/bin/
CMD ["/usr/local/bin/gw-upstream"]

FROM base AS driver
COPY --from=build /out/gw-driver /usr/local/bin/
COPY antithesis/gateway/first_start_workload /opt/antithesis/test/v1/main/first_start_workload
RUN chmod 755 /opt/antithesis/test/v1/main/first_start_workload
CMD ["/usr/local/bin/gw-driver"]
