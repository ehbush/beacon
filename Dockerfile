# syntax=docker/dockerfile:1
FROM docker.io/library/golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/beacon .

FROM docker.io/library/alpine:3
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 beacon \
 && mkdir -p /config /data && chown beacon:beacon /config /data
COPY --from=build /out/beacon /usr/local/bin/beacon
ENV BEACON_CONFIG=/config/config.yaml \
    BEACON_DATA=/data \
    BEACON_LISTEN=:8080
USER beacon
VOLUME ["/config", "/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/beacon"]
CMD ["serve"]
