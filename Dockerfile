ARG GOLANG_VERSION
FROM golang:${GOLANG_VERSION} AS builder

WORKDIR /src
ENV CGO_ENABLED=1
RUN go env -w GOCACHE=/go-cache
COPY . .
# sequencer-private: vocdoni-sequencer is private until it is published. The token is a BuildKit
# secret passed to git through the environment of this RUN only, so no layer stores it.
ENV GOPRIVATE=github.com/vocdoni/vocdoni-sequencer
RUN --mount=type=cache,target=/go-cache --mount=type=secret,id=seq_token,required=true \
    GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/seq_token)@github.com/vocdoni/vocdoni-sequencer.insteadOf" \
    GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer \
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
