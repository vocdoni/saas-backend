ARG GOLANG_VERSION
FROM golang:${GOLANG_VERSION} AS builder

WORKDIR /src
ENV CGO_ENABLED=1
RUN go env -w GOCACHE=/go-cache
COPY . .
# sequencer-private: vocdoni-sequencer is private until it is published. git reaches it over a
# BuildKit ssh mount (`--ssh default`), so no layer stores a key or token.
ENV GOPRIVATE=github.com/vocdoni/vocdoni-sequencer
RUN --mount=type=cache,target=/go-cache --mount=type=ssh,required=true \
    echo 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl' > /tmp/github-known-hosts && \
    GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0=url.ssh://git@github.com/vocdoni/vocdoni-sequencer.insteadOf \
    GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer \
    GIT_SSH_COMMAND="ssh -o UserKnownHostsFile=/tmp/github-known-hosts -o StrictHostKeyChecking=yes" \
    go mod download
RUN --mount=type=cache,target=/go-cache go build -o=backend -ldflags="-s -w" cmd/service/main.go

FROM debian:bookworm-slim AS base

WORKDIR /app
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

RUN apt-get update && \
	apt-get install --no-install-recommends -y libc6-dev curl && \
	apt-get autoremove -y && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*

# Run as a dedicated unprivileged user with a fixed UID/GID so mounted volumes and
# security policies can rely on stable ids. The service listens on 8080 by default,
# so no extra capabilities are needed to bind it.
ARG APP_UID=10001
ARG APP_GID=10001
RUN groupadd --system --gid ${APP_GID} vocdoni && \
    useradd --system --uid ${APP_UID} --gid ${APP_GID} --home-dir /home/vocdoni \
        --create-home --shell /usr/sbin/nologin vocdoni

WORKDIR /app
# The binary stays root-owned (read-only for the service user).
COPY --from=builder /src/backend ./

USER ${APP_UID}:${APP_GID}

ENTRYPOINT ["/app/backend"]
