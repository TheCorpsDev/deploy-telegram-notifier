# syntax=docker/dockerfile:1
#
# Installer image: it carries only the static binary and copies it to a host
# directory mounted at /host-bin, where docker-digest-updater executes it. The
# container never sends notifications itself. See docs/UPDATER-INTEGRATION.md.

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/deploy-telegram-notifier ./cmd/deploy-telegram-notifier

FROM scratch
COPY --from=build /out/deploy-telegram-notifier /deploy-telegram-notifier
ENTRYPOINT ["/deploy-telegram-notifier"]
CMD ["install", "--target", "/host-bin", "--hold"]
# Exec form: the image has no shell. Healthy only when the host copy has the
# same SHA-256 as this image's binary; docker-digest-updater waits for it.
HEALTHCHECK --interval=10s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/deploy-telegram-notifier", "install", "--target", "/host-bin", "--check"]
