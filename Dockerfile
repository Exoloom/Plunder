# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
ARG VERSION=0.1.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/plunder . \
    && mkdir -p /out/data

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/plunder /plunder
# Owned by the nonroot user so a fresh named volume is writable.
COPY --from=build --chown=65532:65532 /out/data /data
EXPOSE 8080 42069/tcp 42069/udp
VOLUME /data
# Plunder listens on :8080 and keeps its database in /data by default; pass --listen or --data
# as the container command to change that. The healthcheck finds the port in /data/listen.addr.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s CMD ["/plunder", "healthcheck"]
ENTRYPOINT ["/plunder"]
