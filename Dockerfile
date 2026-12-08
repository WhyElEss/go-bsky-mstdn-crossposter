# Static Go binary in an empty (scratch) image. Every RUN is in the build
# stage, which runs on the build machine and cross-compiles; the target
# stage only copies files, so no step runs under emulation.

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=docker
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" -o /out/crossposter ./cmd/crossposter && \
    mkdir -p /out/data

FROM scratch
LABEL org.opencontainers.image.source=https://github.com/WhyElEss/go-bsky-mstdn-crossposter
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/crossposter /crossposter
# Owned by the runtime user so a fresh named volume inherits a writable /data.
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
WORKDIR /data
ENV DATA_DIR=/data
VOLUME ["/data"]

# Healthy while a cycle finished within 3 run intervals (state.json).
HEALTHCHECK --interval=1m --timeout=10s --start-period=5m --retries=3 \
  CMD ["/crossposter", "health"]

ENTRYPOINT ["/crossposter"]
CMD ["run"]
