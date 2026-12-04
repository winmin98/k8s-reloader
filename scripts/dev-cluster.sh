#!/usr/bin/env bash
# 用一个 k3s 容器在本机起单节点 Kubernetes，专门用来验证 k8s-reloader。
#
#   ./scripts/dev-cluster.sh up       # 起集群 + 导入需要的镜像 + 生成 kubeconfig
#   ./scripts/dev-cluster.sh status   # 看节点状态
#   ./scripts/dev-cluster.sh down     # 删掉容器
#
# 为什么不用 kind：kind 会自己再拉一层 docker 子进程，在某些受限环境
# （沙箱、安全软件限制命名管道）下会报
#   permission denied while trying to connect to the docker API at npipe:////./pipe/dockerDesktopLinuxEngine
# k3s 容器方案只依赖 docker CLI 本身，路径更短、更好排查。
set -euo pipefail

# Windows Git Bash：别把 /etc/... 这类集群内路径转成 C:\...
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'

NAME=${NAME:-k3s}
PORT=${PORT:-6443}
IMAGE=${IMAGE:-rancher/k3s:v1.31.5-k3s1}
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
KUBECONFIG_FILE="$ROOT/.kube/config"

# k3s 自带的这些镜像在容器内可能因为 DNS 被污染拉不下来，
# 先在宿主机 pull 好，再塞进容器里的 containerd。
IMAGES=(
  rancher/mirrored-pause:3.6
  rancher/mirrored-coredns-coredns:1.12.0
  rancher/local-path-provisioner:v0.0.30
  busybox:1.36
  nginx:alpine
)

up() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker run -d --name "$NAME" --privileged -p "$PORT:6443" \
    "$IMAGE" server --disable=traefik --tls-san=127.0.0.1 >/dev/null
  echo "k3s 容器已启动，等待节点 Ready ..."

  for _ in $(seq 1 40); do
    if docker exec "$NAME" kubectl get nodes 2>/dev/null | grep -q " Ready "; then
      break
    fi
    sleep 3
  done

  mkdir -p "$ROOT/.kube"
  docker exec "$NAME" cat //etc/rancher/k3s/k3s.yaml > "$KUBECONFIG_FILE"
  echo "kubeconfig 已写出: $KUBECONFIG_FILE"

  for img in "${IMAGES[@]}"; do
    printf '  import %-45s' "$img"
    docker pull -q "$img" >/dev/null 2>&1 || { echo "pull 失败，跳过"; continue; }
    if docker save --platform linux/amd64 "$img" \
        | docker exec -i "$NAME" ctr -n k8s.io images import - >/dev/null 2>&1; then
      echo ok
    else
      echo "import 失败（多平台索引问题可忽略，kubelet 会重试）"
    fi
  done

  export KUBECONFIG="$KUBECONFIG_FILE"
  kubectl get nodes
  echo
  echo "下一步："
  echo "  export KUBECONFIG=$KUBECONFIG_FILE"
  echo "  kubectl apply -f deploy/example/app.yaml"
  echo "  go run . --kubeconfig=\$KUBECONFIG -v=2"
}

status() {
  docker ps --filter "name=$NAME" --format '{{.Names}} {{.Status}}'
  KUBECONFIG="$KUBECONFIG_FILE" kubectl get nodes 2>/dev/null || echo "（kubectl 连不上，先执行 up）"
}

down() {
  docker rm -f "$NAME" >/dev/null 2>&1 && echo "已删除容器 $NAME" || echo "容器 $NAME 不存在"
}

case "${1:-up}" in
  up) up ;;
  status) status ;;
  down) down ;;
  *) echo "用法: $0 {up|status|down}"; exit 1 ;;
esac
