# 在构建机上交叉编译，两个 Linux 目标共享依赖层。
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder

# 禁用 CGO
ENV CGO_ENABLED=0

# 设置工作目录
WORKDIR /app

# 复制 go.mod 和 go.sum 并下载依赖
COPY go.mod go.sum ./
RUN go mod download

# 复制源代码并构建应用
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -tags=nomsgpack -trimpath -ldflags "-s -w" -o /app/duck2api .

# 时区数据与 CPU 架构无关，目标镜像只需复制文件。
FROM --platform=$BUILDPLATFORM alpine:latest AS zones
RUN apk add --no-cache tzdata

# 使用 Alpine Linux 作为最终镜像
FROM alpine:latest AS runtime

# 设置工作目录
WORKDIR /app
COPY --from=zones /usr/share/zoneinfo /usr/share/zoneinfo

# 暴露端口
EXPOSE 8080

CMD ["/app/duck2api"]

FROM runtime AS prebuilt
ARG TARGETARCH
COPY --chmod=755 ${TARGETARCH}/duck2api /app/duck2api

FROM runtime AS source
COPY --from=builder /app/duck2api /app/duck2api
