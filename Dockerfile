# syntax=docker/dockerfile:1
FROM golang:1.26.11-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/bellwether ./cmd/bellwether

# Distroless static: no shell, no package manager, CA certificates included.
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/Varun0856/bellwether" \
  org.opencontainers.image.description="Bellwether: detect, act on and explain AI agent incidents" \
  org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/bellwether /bellwether
# 8080 gateway, 9090 admin (health and metrics), 9091 read-only API.
EXPOSE 8080 9090 9091
# Inside a container the admin port must listen on all interfaces; publish it
# only to your private network (never the internet).
ENV BELLWETHER_ADMIN_LISTEN=0.0.0.0:9090
# The image has no shell or curl, so the binary checks itself.
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/bellwether", "healthcheck"]
USER nonroot:nonroot
ENTRYPOINT ["/bellwether"]
