# Images for the store workload. Build context: the repository root.
FROM golang:1-trixie AS build
RUN go install github.com/antithesishq/antithesis-sdk-go/tools/antithesis-go-toolexec@v0.9.0
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/telemetry/go.mod pkg/telemetry/go.sum* pkg/telemetry/
COPY antithesis/go.mod antithesis/go.sum antithesis/
RUN --mount=type=cache,target=/go/pkg/mod cd antithesis && go mod download
COPY . .
WORKDIR /src/antithesis
# Coverage and cataloging for hull's packages and the workload's own.
# The antithesis tag compiles hull's exploration hooks (antithesis_on.go).
# Tags go in GOFLAGS, never -tags, so the toolexec sees them.
ENV CGO_ENABLED=1 ANTITHESIS_INSTRUMENT=github.com/brig-sh/hull GOFLAGS=-tags=antithesis
ARG COVERAGE=
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out && \
    if [ -n "$COVERAGE" ]; then \
      export ANTITHESIS_SKIP_COVERAGE=true; \
      for b in store-driver store-agent store-worker fixture-registry; do \
        go build -p 2 -toolexec=antithesis-go-toolexec -cover -covermode=atomic \
          -coverpkg=github.com/brig-sh/hull/... -o /out/$b ./cmd/$b || exit 1; \
      done; mkdir -p /symbols; \
    else \
      for b in store-driver store-agent store-worker fixture-registry; do \
        go build -p 2 -toolexec=antithesis-go-toolexec -o /out/$b ./cmd/$b || exit 1; \
      done; \
    fi

FROM debian:trixie-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl jq procps util-linux tree file && \
    rm -rf /var/lib/apt/lists/* && \
    useradd -u 1000 -m hull && \
    mkdir -p /store /ctl /coverage/registry /coverage/storehost /coverage/driver && chown -R 1000:1000 /store /ctl /coverage
COPY --from=build /symbols /symbols

FROM base AS registry
COPY --from=build /out/fixture-registry /usr/local/bin/
CMD ["/usr/local/bin/fixture-registry"]

FROM base AS storehost
COPY --from=build /out/store-agent /out/store-worker /usr/local/bin/
USER 1000
CMD ["/usr/local/bin/store-agent"]

FROM base AS driver
COPY --from=build /out/store-driver /usr/local/bin/
COPY antithesis/store/first_start_workload /opt/antithesis/test/v1/main/first_start_workload
RUN chmod 755 /opt/antithesis/test/v1/main/first_start_workload
USER 1000
CMD ["/usr/local/bin/store-driver"]
