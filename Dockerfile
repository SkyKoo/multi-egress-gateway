FROM golang:1.22-alpine AS builder
WORKDIR /src

COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/multi-egress-gateway ./cmd/multi-egress-gateway

FROM alpine:3.21
RUN apk add --no-cache ca-certificates iproute2 iptables

COPY --from=builder /out/multi-egress-gateway /usr/local/bin/multi-egress-gateway

ENTRYPOINT ["/usr/local/bin/multi-egress-gateway"]
CMD ["serve"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD sh -c 'wget -q -T 3 -O /dev/null "http://${EGRESS_HEALTH_ADDR:-127.0.0.1:18090}/healthz" || exit 1'
