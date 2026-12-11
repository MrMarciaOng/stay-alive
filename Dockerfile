FROM golang:1.25-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=2.1.0
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/stay-alive .

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 stayalive \
 && mkdir -p /data && chown stayalive:stayalive /data
COPY --from=builder /out/stay-alive /usr/local/bin/stay-alive

# DATABASE_URL (Neon) is the recommended storage. Without it, targets and
# history fall back to JSON files in /data.
ENV STAY_ALIVE_ADDR=":8080" \
    STAY_ALIVE_CONFIG="/data/config.json" \
    STAY_ALIVE_HISTORY="/data/history.json"

USER stayalive
VOLUME ["/data"]
EXPOSE 8080
# Probe whatever port STAY_ALIVE_ADDR listens on (e.g. ":8080", "0.0.0.0:9090").
HEALTHCHECK --interval=60s --timeout=5s --start-period=30s \
  CMD port="${STAY_ALIVE_ADDR##*:}"; wget -qO- "http://127.0.0.1:${port:-8080}/api/health" >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/stay-alive"]
