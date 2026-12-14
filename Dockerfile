# Build:  docker build -t vitals .
# Run (monitor the host):
#   docker run -d --name vitals --pid=host --network=host \
#     -v /proc:/host/proc:ro -v /sys:/host/sys:ro -v /etc/os-release:/host/etc/os-release:ro \
#     -v /var/run/docker.sock:/var/run/docker.sock:ro \
#     -v vitals-data:/var/lib/vitals \
#     -e VITALS_HOSTNAME="$(hostname)" vitals
# Children can stream to a parent with VITALS_STREAM_DESTINATION and VITALS_STREAM_API_KEY.
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/vitals ./cmd/vitals

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/vitals /usr/local/bin/vitals
COPY packaging/docker/vitals.yaml /etc/vitals/vitals.yaml
VOLUME /var/lib/vitals
EXPOSE 19990
ENTRYPOINT ["/usr/local/bin/vitals", "-config", "/etc/vitals/vitals.yaml"]
