# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine3.25 AS build
ARG TARGETOS TARGETARCH

WORKDIR /src
# Downloading modules before copying the sources keeps them cached across code changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/bookkeeper ./cmd/bookkeeper \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian13:nonroot

LABEL org.opencontainers.image.title="bookkeeper" \
      org.opencontainers.image.description="Keeps a storage budget filled with the torrents that need seeding most." \
      org.opencontainers.image.source="https://github.com/elboletaire/bookkeeper"

COPY --from=build /out/bookkeeper /usr/local/bin/bookkeeper
COPY --from=build --chown=65532:65532 /out/data /data

USER 65532:65532
VOLUME /data
EXPOSE 6881/tcp 6881/udp

HEALTHCHECK --interval=1m --timeout=10s --start-period=2m --retries=3 \
    CMD ["/usr/local/bin/bookkeeper", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/bookkeeper"]
