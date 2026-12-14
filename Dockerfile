# syntax=docker/dockerfile:1
# Builds Plunder from source by default. CI compiles on the runner instead, where Go's build cache
# survives between runs, and passes --build-arg BINARIES=dist to copy dist/<arch>/ from the context.
ARG BINARIES=source

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS source
ARG TARGETOS TARGETARCH
ARG VERSION=0.1.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# Keep these flags in step with the build step in .github/workflows/ci.yml.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/plunder . \
    && mkdir -p /out/data

FROM scratch AS dist
ARG TARGETARCH
COPY dist/${TARGETARCH}/ /out/

FROM ${BINARIES} AS bin

FROM gcr.io/distroless/static:nonroot
COPY --from=bin /out/plunder /plunder
# Owned by the nonroot user so a fresh named volume is writable.
COPY --from=bin --chown=65532:65532 /out/data /data
EXPOSE 8080 42069/tcp 42069/udp
VOLUME /data
# Plunder listens on :8080 and keeps its database in /data by default; pass --listen or --data
# as the container command to change that. The healthcheck finds the port in /data/listen.addr.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s CMD ["/plunder", "healthcheck"]
ENTRYPOINT ["/plunder"]
