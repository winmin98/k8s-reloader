# 多阶段构建：编译器和依赖都留在第一阶段，最终镜像只有二进制 + 证书。
FROM golang:1.26 AS builder
WORKDIR /src

# 先只拷依赖描述文件，这样改代码不会让依赖层缓存失效。
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# CGO_ENABLED=0 才能跑在 distroless/static（没有 glibc）里。
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/k8s-reloader .

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /out/k8s-reloader /k8s-reloader
USER 65532:65532
ENTRYPOINT ["/k8s-reloader"]
