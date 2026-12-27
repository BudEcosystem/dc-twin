# dc-twin: the dctwin binary (the packs and stacks are built into it), the console and the
# example estates. The assets the packs obtain (captured BMC trees, NVIDIA's NMX-C interface
# definition, the os: twin guest image) are not in the image: some may not be redistributed (D13),
# so `dctwin assets fetch` obtains them where the twin runs, as the chart's init container does.
#
#   docker build -t registry.bud.studio/gpu-foundry/dc-twin:dev .
#   docker buildx build --platform linux/amd64,linux/arm64 -t <registry>/dc-twin:<tag> --push .

FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
# the modules and Go's build cache stay on the builder between builds, outside the image, so a build
# after a change compiles what changed; each step mounts what it needs, a step without finds neither
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd cmd
COPY internal internal
COPY packs packs
COPY stacks stacks
COPY policies policies
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/dctwin ./cmd/dctwin
# the day-0 programs a factory switch runs (18), which the chart's tap substrate copies out to the
# Docker host beside the twin; not beside dctwin, whose directory is not the Docker host's
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/day0/dctwin-day0 ./cmd/dctwin-day0
# the state and assets directories, owned by the nonroot user the image runs as
RUN mkdir -p /out/var/lib/dctwin/state /out/var/lib/dctwin/assets

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/dctwin /usr/local/bin/dctwin
COPY --from=build /out/day0 /opt/dctwin/day0
COPY --from=build --chown=65532:65532 /out/var/lib/dctwin /var/lib/dctwin
COPY console /opt/dctwin/console
COPY examples /opt/dctwin/examples
COPY LICENSE /opt/dctwin/LICENSE
ENV DCTWIN_STATE=/var/lib/dctwin/state DCTWIN_ASSETS=/var/lib/dctwin/assets
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/dctwin"]
CMD ["help"]
