# Ready-made images for x86-64 and 64-bit ARM: ghcr.io/myst1crule/vitals
# (built by .github/workflows/image.yml). Run with docker compose up -d, see
# compose.yaml.
# Build:  docker build -t vitals .
# With Netdata's collectors (downloaded from Netdata's releases while building):
#   docker build -t vitals:full --build-arg NETDATA_PLUGINS=all .
#   docker build -t vitals:god  --build-arg NETDATA_PLUGINS=go.d,python.d .
#   (packaging/netdata-plugins.sh --list shows the plugins; NETDATA_VERSION=v2.13.0 pins a release)
# Run without Compose (monitor the host):
#   docker run -d --name vitals --restart unless-stopped \
#     --network=host --pid=host --uts=host --cap-add=SYS_PTRACE \
#     -v /proc:/host/proc:ro -v /sys:/host/sys:ro -v /etc/os-release:/host/etc/os-release:ro \
#     -v /var/run/docker.sock:/var/run/docker.sock:ro \
#     -v vitals-data:/var/lib/vitals \
#     ghcr.io/myst1crule/vitals
# VITALS_NETDATA_PLUGINS=go.d (or "all") makes the container download Netdata's
# plugins into its data volume at start instead (packaging/docker/entrypoint.sh).
# Collector configuration for plugins built in goes in
# /opt/vitals/netdata/etc/netdata (mount a directory there). Children can stream to a parent with
# VITALS_STREAM_DESTINATION and VITALS_STREAM_API_KEY. VITALS_NETDATA_API_LISTEN=:19999
# serves Netdata's API on Netdata's port (publish it with -p 19999:19999
# when not using --network=host).

# Go cross-compiles, so the build stage runs natively even when the image is
# for another CPU (docker buildx build --platform linux/arm64).
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /out/vitals ./cmd/vitals

# Netdata's plugins, only when NETDATA_PLUGINS is set. Netdata's static build
# is self-contained, so its plugins run on Alpine.
FROM alpine:3.21 AS plugins
ARG NETDATA_PLUGINS=""
ARG NETDATA_VERSION=latest
COPY packaging/netdata-plugins.sh /netdata-plugins.sh
RUN mkdir -p /opt/vitals && if [ -n "$NETDATA_PLUGINS" ]; then \
      apk add --no-cache curl tar findutils && \
      sh /netdata-plugins.sh --only "$NETDATA_PLUGINS" "$NETDATA_VERSION"; \
    fi

FROM alpine:3.21
LABEL org.opencontainers.image.title="Vitals" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
ARG NETDATA_PLUGINS=""
# curl, GNU tar and find let the entrypoint download Netdata's plugins when
# VITALS_NETDATA_PLUGINS is set. python.d.plugin needs python3; charts.d.plugin
# and ioping.plugin need bash (the entrypoint adds them when those are chosen).
RUN apk add --no-cache ca-certificates tzdata curl tar findutils && \
    case ",$NETDATA_PLUGINS," in *,all,* | *,python.d,*) apk add --no-cache python3 ;; esac && \
    case ",$NETDATA_PLUGINS," in *,all,* | *,charts.d,* | *,ioping,*) apk add --no-cache bash ;; esac
COPY --from=build /out/vitals /usr/local/bin/vitals
COPY --from=plugins /opt/vitals /opt/vitals
COPY packaging/netdata-plugins.sh /usr/local/bin/netdata-plugins
COPY packaging/docker/entrypoint.sh /usr/local/bin/vitals-entrypoint
COPY packaging/docker/vitals.yaml /etc/vitals/vitals.yaml
VOLUME /var/lib/vitals
EXPOSE 19990
ENTRYPOINT ["/usr/local/bin/vitals-entrypoint"]
