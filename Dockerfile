# syntax=docker/dockerfile:1.7

FROM golang:1.27.4-bookworm AS builder

ARG BINARY
WORKDIR /misokube

COPY go.mod go.sum ./
RUN go mod download
COPY . .


# Dinamically build the binary based on the passed CMD_PATH (e.g. cmd/orchestrator or cmd/daemon)
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/${BINARY} ./cmd/${BINARY}

FROM alpine:3.25.0
RUN apk add --no-cache iptables nftables

ARG BINARY
WORKDIR /
COPY --from=builder /misokube/bin/${BINARY} /
