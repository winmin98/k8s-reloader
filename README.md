# k8s-reloader

用 Go + client-go 写的一个 Kubernetes 控制器：**ConfigMap 内容一变，自动滚动更新引用它的 Deployment**。

```
ConfigMap(带 label) --watch--> informer --事件--> 限速队列 --> worker
                                                             |
                                       算出内容 hash --patch--> Deployment
                                                             |
                                              Pod 模板变了 --> 滚动更新
```

## 它解决什么问题

K8s 的 ConfigMap 以 volume 或 env 的方式注入 Pod 之后，改 ConfigMap **不会**让已经在跑的 Pod 重新加载配置：
volume 里的文件最终会更新（kubelet 定期同步，最长约 1 分钟），但进程不会重读；env 注入的值则永远不会变。
官方没有"改了配置就重启工作负载"的能力，社区常见做法是 [Reloader](https://github.com/stakater/Reloader) 这类控制器，或者在建 Deployment 时自己塞一个配置 hash 注解。
本项目就是这类控制器的最小实现。

## 一个关键设计：为什么用内容 hash 做注解

`kubectl rollout restart` 的本质是给 Pod 模板打一个 `kubectl.kubernetes.io/restartedAt: <时间戳>` 注解。
时间戳方案的问题：只要执行就重启，哪怕内容没变。

这里改成 **`k8s-reloader.io/hash-<configmap名>: <内容sha256前16位>`**：

- 内容变了 → 注解变 → Pod 模板变 → 触发一次滚动更新
- 内容没变（比如只改了 label，或者 informer resync 触发 Update 事件）→ 注解不变 → 不重启
- 同一个 Deployment 引用多个 ConfigMap 时互不覆盖（注解 key 带 ConfigMap 名字）

## 目录结构

| 路径 | 作用 |
| --- | --- |
| `main.go` | 装配：kubeconfig、clientset、informer factory、信号处理 |
| `internal/controller/controller.go` | 控制器本体：informer 事件 → 队列 → 调谐 → patch |
| `internal/controller/controller_test.go` | 用 fake clientset 做的单测，不需要真集群 |
| `deploy/rbac.yaml` | 最小权限：ConfigMap 只读，Deployment 只读 + patch |
| `deploy/deployment.yaml` | 控制器自己的部署清单 |
| `deploy/example/app.yaml` | 演示用的业务负载 + ConfigMap |
| `Dockerfile` | 多阶段构建，最终镜像基于 distroless/static |

## 快速开始（不需要集群）

```bash
go build ./...
go vet ./...
go test ./... -v
```

单测覆盖了：正常触发滚动更新、幂等（内容没变不发 patch）、内容变化时 hash 更新、引用识别（volume / envFrom / env.valueFrom）、hash 与 key 顺序无关。

## 在本地集群里跑（kind）

需要 Docker Desktop 处于运行状态。

```bash
# 1. 建集群
kind create cluster --name demo

# 2. 构建镜像并塞进集群（kind 不能直接拉本地镜像）
docker build -t k8s-reloader:dev .
kind load docker-image k8s-reloader:dev --name demo

# 3. 部署控制器
kubectl apply -f deploy/rbac.yaml
kubectl apply -f deploy/deployment.yaml

# 4. 部署演示业务
kubectl apply -f deploy/example/app.yaml

# 5. 看日志
kubectl -n k8s-reloader logs -f deploy/k8s-reloader
```

## 在本地集群里跑（k3s 容器，Windows 上更省事）

如果 `kind create cluster` 报
`permission denied while trying to connect to the docker API at npipe:////./pipe/dockerDesktopLinuxEngine`，
（装了安全软件或被沙箱限制的环境很常见），可以换成 k3s 容器方案：

```bash
./scripts/dev-cluster.sh up                 # 起集群 + 导出 kubeconfig + 导入基础镜像
export KUBECONFIG=$(pwd)/.kube/config       # Windows Git Bash 里用 Windows 路径也行
kubectl get nodes
```

脚本做了三件事：起 `rancher/k3s` 容器、把 kubeconfig 导出到 `.kube/config`、
把 pause / coredns / busybox 等镜像从宿主机 `docker save` 后导入容器的 containerd
（容器内 DNS 常被污染，kubelet 自己拉不动 Docker Hub）。

然后**在宿主机直接跑控制器**，不用打包镜像，改代码立刻生效：

```bash
go run . --kubeconfig=$KUBECONFIG -v=2
```

## 验证效果

```bash
# 改配置（内容真的变了）
kubectl patch configmap demo-config --type merge -p '{"data":{"app.properties":"greeting=hi\nlevel=debug\n"}}'

# 观察 Deployment 被滚动更新（注解变了、Pod 重建）
kubectl get deploy demo-app -o jsonpath='{.spec.template.metadata.annotations}'
kubectl rollout status deploy/demo-app
kubectl logs deploy/demo-app | tail -5     # 新 Pod 读到的是新配置
```

再改一次**无关字段**（比如加个 label），可以发现不会触发重启——这就是内容 hash 和 resourceVersion 的区别。

## 实测记录（Windows 11 + Docker Desktop 29.10.1 + k3s v1.31.5）

```
$ kubectl patch configmap demo-config --type merge -p '{"data":{"app.properties":"greeting=hello-from-k3s\nlevel=debug\n"}}'
configmap/demo-config patched

$ kubectl get rs -l app=demo-app
NAME                    DESIRED   CURRENT   READY
demo-app-6bd98b5cc7     0         0         0        # 初始版本
demo-app-856c6f54c5     0         0         0        # 控制器首次接管时打的 hash
demo-app-5f6bf44db5     1         1         1        # 改完配置后新建

$ kubectl get deploy demo-app -o jsonpath='{.spec.template.metadata.annotations}'
{"k8s-reloader.io/hash-demo-config":"6392287b1b4371a8"}

$ kubectl logs -l app=demo-app --tail=3
greeting=hello-from-k3s
level=debug
```

控制器侧对应日志：

```
controller.go:229] rolled out deployment default/demo-app, configmap demo-config hash=6392287b1b4371a8
```

只改 label、内容不变时：没有新 ReplicaSet、没有这行日志 —— 这就是内容 hash 相对时间戳的价值。

## 面试时值得展开的几个点

1. **为什么用工作队列而不是在事件回调里直接处理**
   事件回调发生在 informer 的 goroutine 里，做网络请求会阻塞整个 watch；队列还能天然带去重（同一个 key 多次入队只处理一次）和限速重试（API Server 抖动时不会雪崩）。

2. **为什么用 lister 而不是直接 Get**
   informer 已经把对象缓存在本地，lister 读的是内存，不打 API Server。

3. **幂等与最终一致**
   调谐函数可以被重复执行任意次；patch 之后本地缓存还没更新（informer 是最终一致的），所以 `sync` 里先比较注解值，相同就跳过。

4. **Patch 为什么用 StrategicMergePatch**
   只提交要改的那一个注解，不覆盖别人写的字段，也不用先 Get 再 Update（避免 409 冲突）。

5. **RBAC 为什么能这么小**
   本控制器只读 ConfigMap、只 patch Deployment；不需要写 ConfigMap，也不需要动 Pod。

6. **水平扩展**
   单副本没有 leader election，多副本结果正确但会多打 API；要扩就补 `leaderelection`（client-go 自带）。

## 已知限制 / 下一步练习

按难度从低到高：

- [ ] 支持 Secret（多一套 informer + lister + 引用判断，逻辑几乎对称）
- [ ] 引用查找现在每个事件要 list 整个命名空间的 Deployment，改成用 **indexer** 建倒排索引（`ConfigMap 名 -> Deployment 列表`）
- [ ] 加 leader election，支持多副本
- [ ] 暴露 Prometheus 指标（处理数量、错误数、耗时）
- [ ] 支持 StatefulSet / DaemonSet
- [ ] 用 kubebuilder 重写成 CRD Operator，把"哪些工作负载跟随哪个配置"变成 `ReloadPolicy` 自定义资源

## 许可证

MIT
