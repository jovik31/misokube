FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
WORKDIR /misokube
ARG TARGETARCH
RUN test "$TARGETARCH" = amd64 || { echo "MisoKube requires linux/amd64" >&2; exit 1; }
COPY go.mod go.sum ./
RUN go mod download && go mod verify

ARG BINARY
RUN case "$BINARY" in \
      daemon) apt-get update && apt-get install -y --no-install-recommends clang-14 libbpf-dev \
        && ln -s /usr/bin/clang-14 /usr/local/bin/clang && rm -rf /var/lib/apt/lists/* ;; \
      orchestrator|cni) ;; \
      *) echo "Use BINARY=daemon, orchestrator or cni" >&2; exit 1 ;; \
    esac
COPY . .
# Build the programs that will actually be attached on workers from this revision.
RUN if [ "$BINARY" = daemon ]; then go generate ./pkg/ebpf/loader; fi
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -trimpath -buildvcs=false \
    -o /out/component "./cmd/$BINARY"

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
ARG BINARY
# The package transaction log embeds the wall clock in an otherwise identical layer.
RUN if [ "$BINARY" = daemon ]; then apk add --no-cache iptables nftables && rm -f /var/log/apk.log; fi
COPY --from=builder /out/component /${BINARY}
RUN ln -s "/$BINARY" /usr/local/bin/misokube
ENTRYPOINT ["/usr/local/bin/misokube"]
