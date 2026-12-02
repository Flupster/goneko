# syntax=docker/dockerfile:1

# ---- build ----
# Runs on the build machine's own architecture and cross-compiles for the
# target, so multi-arch images (linux/amd64 + linux/arm64) build quickly
# without emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src

# Download modules first so they're cached between code changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG TARGETOS TARGETARCH
# Set by the release workflow (e.g. v1.2.3); "dev" for local builds.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/goneko .

# ---- runtime ----
# distroless/static has CA certs (the binary also carries its own fallback)
# and runs as a non-root user; there's no shell, so debug with
# `docker compose logs`.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/goneko /goneko
EXPOSE 9050
ENTRYPOINT ["/goneko"]
