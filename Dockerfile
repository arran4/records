FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/records ./cmd/records

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && addgroup -g 10001 -S records \
    && adduser -u 10001 -S -G records -H -s /sbin/nologin records \
    && mkdir -p /data \
    && chown -R records:records /data

COPY --from=builder /out/records /usr/local/bin/records

ENV RECORDS_DATA_DIR=/data \
    RECORDS_LISTEN=:8080

VOLUME ["/data"]
EXPOSE 8080

USER 10001:10001

HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/records"]
CMD ["serve"]
