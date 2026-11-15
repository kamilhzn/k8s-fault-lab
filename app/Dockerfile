# ---------- 构建阶段 ----------
# 用固定小版本，避免 latest 带来的不可复现（面试可讲：镜像必须可复现）
FROM golang:1.23-alpine AS builder

WORKDIR /src

# 先只拷依赖文件，利用 Docker 层缓存：
#   代码改动时不会重新下载依赖，构建从 40s 降到 5s
COPY go.mod ./
RUN go mod download

COPY *.go ./

# CGO_ENABLED=0   -> 静态链接，不依赖 glibc，能跑在 scratch 上
# -trimpath       -> 去掉构建机路径（也避免泄露本地目录结构）
# -ldflags        -> 去符号表和调试信息，体积能小 30%+；-s -w 分别去符号表和 DWARF
ARG VERSION=v1
RUN CGO_ENABLED=0 GOOS=linux go build \
      -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/probe .

# ---------- 运行阶段 ----------
# scratch 是最小镜像（0 字节），但缺时区和 CA 证书，排障时不方便
# alpine 约 5MB，保留了 sh 用于 kubectl exec 调试 —— 实验环境选它更实用
FROM alpine:3.20

# ca-certificates: 若将来要调外部 HTTPS
# tzdata: 日志时间可读
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 10001 -S app \
    && adduser  -u 10001 -S app -G app

WORKDIR /app
COPY --from=builder /out/probe /app/probe

# 非 root 运行：容器逃逸后的第一道防线
#   面试可以讲：为什么 K8s 需要 runAsNonRoot + readOnlyRootFilesystem
USER 10001:10001

ENV PORT=8080 \
    TZ=Asia/Shanghai

EXPOSE 8080

# 容器级健康检查（注意：k8s 环境里用 probe 更合适，这里保留是为了 docker run 时可用）
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1 || exit 1

ENTRYPOINT ["/app/probe"]
