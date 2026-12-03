# syntax=docker/dockerfile:1
FROM golang:1.26.11-alpine3.24 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/bellwether ./cmd/bellwether

# Distroless static: no shell, no package manager, CA certificates included.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bellwether /bellwether
EXPOSE 8080 9090
# Inside a container the admin port must listen on all interfaces; publish it
# only to your private network (never the internet).
ENV BELLWETHER_ADMIN_LISTEN=0.0.0.0:9090
USER nonroot:nonroot
ENTRYPOINT ["/bellwether"]
