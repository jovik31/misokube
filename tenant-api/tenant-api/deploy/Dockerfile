FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder

WORKDIR /app
ARG TARGETARCH
RUN test "$TARGETARCH" = amd64 || { echo "MisoKube requires linux/amd64" >&2; exit 1; }

COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -trimpath -buildvcs=false -o tenant-api .

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

ARG VCLUSTER_CHART_VERSION=0.37.8
ARG VCLUSTER_CHART_SHA256=c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96

RUN apk add --no-cache ca-certificates helm && \
    rm -f /var/log/apk.log && \
    mkdir -p /usr/local/share/vcluster && \
    cd /usr/local/share/vcluster && \
    chart="vcluster-${VCLUSTER_CHART_VERSION}.tgz" && \
    helm pull vcluster --repo https://charts.loft.sh --version "$VCLUSTER_CHART_VERSION" && \
    printf '%s  %s\n' "$VCLUSTER_CHART_SHA256" "$chart" | sha256sum -c - && \
    helm show chart "$chart" | grep -Fx "version: $VCLUSTER_CHART_VERSION" && \
    printf '%s\n' "$VCLUSTER_CHART_VERSION" > chart-version && \
    mv "$chart" chart.tgz

# The 0.37 and 0.38 charts enable cluster-scoped snapshot permissions by default.
# 0.36 rejects this setting and already omits those permissions.
RUN case "$VCLUSTER_CHART_VERSION" in \
      0.37.*|0.38.*) printf 'rbac:\n  enableVolumeSnapshotRules:\n    enabled: false\n' ;; \
      *) printf '{}\n' ;; \
    esac > /usr/local/share/vcluster/chart-values.yaml

WORKDIR /
COPY --from=builder /app/tenant-api .

# Omit the build date in the locked service account's password-age field.
RUN addgroup -S -g 10001 tenant-api && adduser -S -u 10001 -G tenant-api tenant-api && \
    sed -i 's/^\(tenant-api:[^:]*:\)[0-9]*:/\1:/' /etc/shadow && \
    mkdir -p /home/tenant-api/.cache /home/tenant-api/.config && \
    chown -R tenant-api:tenant-api /home/tenant-api

ENV HOME=/home/tenant-api
USER tenant-api

EXPOSE 8080

ENTRYPOINT ["/tenant-api"]
