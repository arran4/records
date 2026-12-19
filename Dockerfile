# syntax=docker/dockerfile:1

FROM alpine:3.21 AS runtime-base
RUN apk add --no-cache ca-certificates wget \
    && addgroup -g 10001 -S records \
    && adduser -u 10001 -S -G records -H -s /sbin/nologin records \
    && mkdir -p /data \
    && chown -R records:records /data

ENV RECORDS_DATA_DIR=/data \
    RECORDS_LISTEN=:8080

VOLUME ["/data"]
EXPOSE 8080

USER 10001:10001

HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/records"]
CMD ["serve"]

# Stage used by GoReleaser dockers_v2 (pre-built multi-arch binaries in build context)
FROM runtime-base AS goreleaser
ARG TARGETPLATFORM
COPY --chmod=755 $TARGETPLATFORM/records /usr/local/bin/records

# Source builder for local Docker builds
FROM golang:1.25-alpine AS builder
ARG RECORDS_VERSION=dev
ARG RECORDS_COMMIT=none
ARG RECORDS_DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${RECORDS_VERSION} -X main.commit=${RECORDS_COMMIT} -X main.date=${RECORDS_DATE}" -o /out/records ./cmd/records

# Default target for local `docker build`
FROM runtime-base AS local
COPY --from=builder --chmod=755 /out/records /usr/local/bin/records
