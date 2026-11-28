# syntax=docker/dockerfile:1

# ---------- build ----------
FROM golang:1.25-alpine AS build
WORKDIR /src

# 国内网络默认走 goproxy.cn；构建时可用 --build-arg GOPROXY=... 覆盖
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY} GOSUMDB=off CGO_ENABLED=0

# 依赖清单单独一层：改代码不会重新下载依赖
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=1.1.1
# -X 的包路径必须与 go.mod 的 module 名一致（oneoss），
# 否则 Go 不报错但静默不注入，--version 会输出源码里的默认值。
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath \
      -ldflags "-s -w -X oneoss/internal/version.Version=${VERSION}" \
      -o /out/oneoss ./cmd/ossd \
 && /out/oneoss --version | grep -qx "${VERSION}"

# ---------- runtime ----------
FROM alpine:3.20

RUN apk add --no-cache tzdata su-exec \
 && addgroup -g 1000 -S oneoss \
 && adduser  -u 1000 -S -G oneoss -H -s /sbin/nologin oneoss \
 && mkdir -p /data /buckets \
 && chown -R oneoss:oneoss /data /buckets

COPY --from=build /out/oneoss /usr/local/bin/oneoss
COPY docker/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh

ENV OSS_DATA_DIR=/data \
    OSS_PORT=9100 \
    OSS_ADMIN_ADDR=0.0.0.0:9101 \
    OSS_ADMIN_AUTH=basic \
    OSS_GATEWAY_PREFIX=/ \
    OSS_ROOTS=/buckets \
    OSS_LOG_LEVEL=info \
    PUID=1000 \
    PGID=1000 \
    TZ=Asia/Shanghai

EXPOSE 9100 9101
VOLUME ["/data"]

# /healthz 在认证白名单里（见 internal/admin/admin.go 的 ServeHTTP），
# 所以这里不需要凭据；若被挪到认证之后，容器会一直 unhealthy。
HEALTHCHECK --interval=30s --timeout=3s --start-period=20s --retries=5 \
  CMD wget -qO- http://127.0.0.1:9101/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["/usr/local/bin/oneoss"]
