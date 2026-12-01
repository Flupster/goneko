# syntax=docker/dockerfile:1

# ---- build ----
FROM golang:1.27-alpine AS build
WORKDIR /src

# Download modules first so they're cached between code changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goneko .

# ---- runtime ----
# distroless/static has CA certs (needed for https://nyaa.si) and runs as a
# non-root user; there's no shell, so debug with `docker compose logs`.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/goneko /goneko
EXPOSE 9050
ENTRYPOINT ["/goneko"]
