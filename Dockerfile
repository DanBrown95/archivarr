# syntax=docker/dockerfile:1

# Multi-arch: the web and build stages run natively on the builder's platform
# ($BUILDPLATFORM) and Go cross-compiles for each target (pure Go, CGO off), so
# only the small runtime stage needs emulation when building other arches.

# --- Stage 1: build the Vue frontend (platform-independent output) ---
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# --- Stage 2: build the Go binary with the frontend embedded ---
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Replace the committed placeholder dist with the freshly built assets.
COPY --from=web /web/dist ./web/dist
ARG VERSION=dev
# Set by BuildKit from --platform (e.g. linux/arm64); empty GOARCH means native.
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build \
    -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/archivarr ./cmd/archivarr

# --- Optional: run the Go test suite on Linux (docker build --target test .) ---
FROM build AS test
RUN go test ./...

# --- Stage 3: minimal runtime ---
FROM alpine:3.20
# /config is created owned by the app user BEFORE the VOLUME line: Docker seeds
# anonymous and new named volumes from the image's directory (contents and
# ownership), so without this they're root-owned and the DB can't be created.
# Bind mounts are unaffected; they keep the host directory's permissions.
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 1000 archivarr && \
    adduser -D -u 1000 -G archivarr archivarr && \
    mkdir -p /config && chown archivarr:archivarr /config
WORKDIR /app
COPY --from=build /out/archivarr /app/archivarr
VOLUME ["/config"]
EXPOSE 7979
ENV ARCHIVARR_CONFIG_DIR=/config
# NOTE: PUID/PGID-style runtime remapping (linuxserver convention) is a later
# enhancement. For now the image runs as a fixed uid/gid 1000.
USER archivarr
ENTRYPOINT ["/app/archivarr"]
