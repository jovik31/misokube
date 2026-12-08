FROM golang:1.27.4-bookworm AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o tenant-api ./main.go

# ---

FROM alpine:3.25.0

ARG VCLUSTER_CHART_VERSION=0.37.8
ARG VCLUSTER_CHART_SHA256=c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96

RUN apk add --no-cache ca-certificates helm && \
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

RUN addgroup -S -g 10001 tenant-api && adduser -S -u 10001 -G tenant-api tenant-api && \
    mkdir -p /home/tenant-api/.cache /home/tenant-api/.config && \
    chown -R tenant-api:tenant-api /home/tenant-api

ENV HOME=/home/tenant-api
USER tenant-api

EXPOSE 8080

ENTRYPOINT ["/tenant-api"]
