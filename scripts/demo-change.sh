#!/usr/bin/env bash
# 演示：改 ConfigMap -> 控制器打 hash 注解 -> Deployment 滚动更新 -> 新 Pod 读到新配置。
# 前提：集群已起、demo-app 已部署、控制器在跑（go run . --kubeconfig=... -v=2）。
set -euo pipefail
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.kube/config}

echo "== 改之前"
kubectl get deploy demo-app -o jsonpath='  注解: {.spec.template.metadata.annotations}{"\n"}'
kubectl get rs -l app=demo-app --no-headers | awk '{print "  RS:", $1, "desired=" $2}'

echo
echo "== 改 ConfigMap（只改内容，加一个 v2 字段）"
kubectl patch configmap demo-config --type merge \
  -p '{"data":{"app.properties":"greeting=hello-from-k3s\nlevel=debug\nv=2\n"}}'

echo
echo "== 等滚动更新"
kubectl rollout status deploy/demo-app --timeout=120s

echo
echo "== 改之后"
kubectl get deploy demo-app -o jsonpath='  注解: {.spec.template.metadata.annotations}{"\n"}'
kubectl get rs -l app=demo-app --no-headers | awk '{print "  RS:", $1, "desired=" $2}'
echo "  新 Pod 里的配置："
kubectl logs -l app=demo-app --tail=6 | sed 's/^/    /'
