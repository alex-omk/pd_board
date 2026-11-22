# syntax=docker/dockerfile:1
# Build context is ../src (see docker-compose.yml):
#   docker build -f docker/Dockerfile src

# The build stage runs on the builder's own platform and cross-compiles for
# the target one, so multi-platform images (amd64 + arm64) build fast.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/pdboard ./cmd/pdboard \
    && mkdir -p /out/data

# distroless/static ships CA certificates (needed for https://api.pagerduty.com)
# and runs as an unprivileged user; tzdata is embedded in the binary.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/pdboard /pdboard
# /data holds pdboard.db (per-user settings, SQLite) and session.key; mount a
# volume there to keep them across restarts.
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV DB_FILE=/data/pdboard.db
USER nonroot:nonroot
ENTRYPOINT ["/pdboard"]
