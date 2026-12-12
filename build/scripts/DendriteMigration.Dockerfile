# syntax=docker/dockerfile:1

FROM golang:1.27-trixie AS build

WORKDIR /src
COPY . .

ARG BINARY
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -o /out/ ./cmd/${BINARY} ./cmd/generate-config ./cmd/generate-keys && \
    mv /out/${BINARY} /out/homeserver

FROM debian:trixie-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/ /usr/local/bin/
COPY build/scripts/dendrite-migration-entrypoint.sh /usr/local/bin/

EXPOSE 8008 8448
ENTRYPOINT ["dendrite-migration-entrypoint.sh"]
