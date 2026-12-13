# 编译阶段：国内拉不动 Docker Hub 时用 --build-arg BASE_IMAGE=镜像站前缀/golang:1.26-alpine
ARG BASE_IMAGE=golang:1.26-alpine
FROM ${BASE_IMAGE} AS build

WORKDIR /src
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOFLAGS=-trimpath

# 根证书给 Web Push 的 HTTPS 用；tzdata 让消息时间显示成本地时区
RUN apk add --no-cache ca-certificates tzdata

COPY go.mod ./
COPY *.go ./
COPY web ./web

# 零第三方依赖，不需要 go mod download，构建全程不联网
RUN go build -ldflags "-s -w" -o /out/notifyd .

FROM scratch

COPY --from=build /out/notifyd /notifyd
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
# scratch 里没有时区库，不拷这两行所有消息时间都会变成 UTC
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=build /usr/share/zoneinfo/Asia/Shanghai /etc/localtime

ENV DATA_DIR=/data \
    LISTEN=:8080 \
    TZ=Asia/Shanghai

VOLUME ["/data"]
EXPOSE 8080

# 用二进制自带的探针，镜像里不需要 shell、curl
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/notifyd", "-healthcheck"]

ENTRYPOINT ["/notifyd"]