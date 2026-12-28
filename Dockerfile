# syntax=docker/dockerfile:1

FROM node:22-alpine AS frontend
WORKDIR /src/web/admin
COPY web/admin/package.json web/admin/package-lock.json ./
RUN npm ci
COPY web/admin/ ./
RUN npm run build

FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/web/admin/dist ./web/admin/dist
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/many-mouth ./cmd/gateway \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/updater ./cmd/updater

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 many-mouth \
    && adduser -S -D -H -u 10001 -G many-mouth many-mouth \
    && mkdir -p /app/data \
    && chown -R many-mouth:many-mouth /app
WORKDIR /app
COPY --from=builder /out/many-mouth /app/many-mouth
COPY --from=builder /out/updater /app/updater
COPY --from=builder ["/src/user tool", "/app/user tool"]
COPY --from=builder /src/.env.example /app/.env.example
COPY --from=builder /src/VERSION /app/VERSION
ENV TRAE_MOUTH_HOST=0.0.0.0 \
    TRAE_MOUTH_PORT=18792 \
    TRAE_MOUTH_DATA_DIR=/app/data \
    TZ=Asia/Shanghai
VOLUME ["/app/data"]
EXPOSE 18792
USER many-mouth
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -qO- "http://127.0.0.1:${TRAE_MOUTH_PORT:-18792}/healthz" >/dev/null || exit 1
ENTRYPOINT ["/app/many-mouth"]
CMD ["-root", "/app"]
