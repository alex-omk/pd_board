# syntax=docker/dockerfile:1
# Built from the project root; .dockerignore lets only src/ in:
#   docker build --build-arg VERSION="$(git describe --tags --always --dirty)" -t pdboard:local .

# The build stage runs on the builder's own platform and cross-compiles for
# the target one, so multi-platform images (amd64 + arm64) build fast.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY src/go.mod src/go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY src/ .
# The version shown at the bottom of the board (git describe: v1.2.3 on a
# tag); declared here so a new version doesn't redo the download above.
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/pdboard ./cmd/pdboard \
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
