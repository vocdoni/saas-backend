# Base stage — install deps and modules (shared by all targets)
FROM golang:1.27 AS base

WORKDIR /src

ENV CGO_ENABLED=1 \
    GOCACHE=/go-cache \
    GOPATH=/go

RUN apt-get update && \
    apt-get install --no-install-recommends -y \
      libc6-dev ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./
# sequencer-private: vocdoni-sequencer is private until it is published. The token is a BuildKit
# secret passed to git through the environment of this RUN only, so no layer stores it.
ENV GOPRIVATE=github.com/vocdoni/vocdoni-sequencer
RUN --mount=type=cache,target=/go-cache --mount=type=secret,id=seq_token,required=true \
    GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/seq_token)@github.com/vocdoni/vocdoni-sequencer.insteadOf" \
    GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer \
    go mod download

COPY . .

# API target
FROM base AS api
RUN go build -o /usr/local/bin/api ./cmd/service/main.go
CMD ["/usr/local/bin/api"]

# Local SMTP target (used for local testing)
FROM base AS localsmtp
RUN go build -o /usr/local/bin/localsmtp ./cmd/localsmtp/main.go
CMD ["/usr/local/bin/localsmtp"]

# CSP login hash repair target (one-shot maintenance; dry run unless --apply)
FROM base AS repairlogins
RUN go build -o /usr/local/bin/repairlogins ./scripts/repairlogins/main.go
CMD ["/usr/local/bin/repairlogins"]
