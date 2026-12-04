# 跟着做：6 个阶段把这个项目吃透

每个阶段都有「看什么 / 自己敲什么 / 怎么验证 / 该能回答什么」，全部做完大概 2–3 个晚上。
不要一上来就看完整份代码——按顺序走，每阶段跑通再进下一阶段。

---

## 阶段 0：把项目跑起来（30 分钟）

```bash
cd k8s-reloader
go build ./...
go test ./... -v
```

**该能回答**：`go test` 没连集群，为什么也能测控制器？
→ 因为我们用的是 `k8s.io/client-go/kubernetes/fake`，它实现了同一个 `kubernetes.Interface`，内存里模拟 API Server；informer 读的是 fake 里的对象。

**动手**：在 VSCode 里打断点（`.vscode/launch.json` 已配好），用 F5 调试 `TestSyncRollsOutReferencingDeployment`，单步看 `sync()` 里 hash 怎么算、patch body 长什么样。

---

## 阶段 1：读懂 Informer 这条链路（1 小时）

看 `internal/controller/controller.go` 的 `New()` 和三个 `onConfigMap*` 回调。

要理解的三件事：

1. **SharedInformerFactory 是共享的**：一个 factory 里的 ConfigMap informer 和 Deployment informer 各自只有一条 watch 连接，所有 handler 共享同一份本地缓存。
2. **Add/Update/Delete 回调在 informer 自己的 goroutine 里**，所以只做「入队」这种极轻的事，绝不做网络请求。
3. **resync 也会触发 Update**：所以 `onConfigMapUpdate` 里要先比较内容 hash，否则每 30 分钟全量重启一次业务（这是新手最容易踩的坑）。

**验证**：把 `--resync` 调成 10s，跑起来看日志里有没有 "resynced without data change"。

**该能回答**：informer 的本地缓存和 etcd 一致吗？
→ 最终一致。watch 断线重连后会补一次 List 再重新 Watch（reflector 的逻辑）。

---

## 阶段 2：自己写一个「引用判断」（1 小时）

`referencesConfigMap()` 现在覆盖四种写法：`volume.configMap`、`projected.sources[].configMap`、`envFrom.configMapRef`、`env.valueFrom.configMapKeyRef`。

**动手练习**：补一个 `initContainers` 场景的单测——代码里其实已经处理了 initContainer（`containers` 那个 append），但测试没覆盖，自己写一条。

**该能回答**：为什么不能只判断 `volumes`？
→ 大量服务是用 `envFrom` 注入配置的，只判断 volume 会漏一半场景。

---

## 阶段 3：理解「为什么要队列」（1 小时）

看 `processNext()`：

```go
if err := c.sync(ctx, req); err != nil {
    c.queue.AddRateLimited(req)   // 失败：指数退避重试
    return true
}
c.queue.Forget(req)               // 成功：清掉重试计数
```

**动手**：把 `patchPodTemplate` 改成一个必定失败的实现（比如把命名空间写错），观察日志里的重试间隔：5ms → 10ms → 20ms → … 一直到 1000s 封顶。

**该能回答**：如果 API Server 挂了 1 分钟，控制器会怎样？
→ 队列里同一个 key 只会有一个（去重），重试是退避的，不会把 API Server 打死；恢复后自动继续。

---

## 阶段 4：真集群跑通（1–2 小时，需要 Docker Desktop）

按 README 的 kind 流程走。重点观察三件事：

1. `kubectl get deploy demo-app -o yaml` 里多出来的 `k8s-reloader.io/hash-demo-config` 注解
2. `kubectl get rs` 出现了新的 ReplicaSet（说明真的滚动了）
3. 只改 label、不改 data 时，**没有**新的 ReplicaSet

**该能回答**：注解打在 Pod 模板上为什么能触发滚动更新？
→ Deployment 的 selector 不变，但 `spec.template` 变了 → Deployment controller 算出新的 ReplicaSet hash → 新建 RS 并逐步替换旧 Pod。

---

## 阶段 5：补一个功能，把它变成你自己的（1–2 小时）

三选一，难度递增：

- **支持 Secret**：复制一套 `secretInformer + secretLister`，`referencesSecret()` 判断 `volumes[].secret`、`envFrom.secretRef`、`env.valueFrom.secretKeyRef`，hash 用 `BinaryData`
- **加 indexer**：`cmInformer.AddIndexers()` 建 `configmap -> []deployment` 的倒排索引，替换现在每个事件 list 整个 namespace 的做法
- **加 leader election**：用 `k8s.io/client-go/tools/leaderelection`，让多副本只有一个在干活

**该能回答**：你改了什么、为什么这么改、带来什么代价？
（面试官问项目时，这句话比"我照着教程做的"值钱一百倍。）

---

## 阶段 6：写进简历

参考写法（把数字换成你实测的）：

> **k8s-reloader**（个人项目｜Go / client-go / Kubernetes）
> 基于 SharedInformer + 限速工作队列实现的配置热更新控制器：监听带标记的 ConfigMap，按内容 SHA-256 生成 Pod 模板注解，自动触发引用它的 Deployment 滚动更新；支持 volume/envFrom/env 三种引用方式，调谐幂等，单测覆盖 fake clientset 全链路；RBAC 按最小权限收敛为 ConfigMap 只读 + Deployment patch。

面试时准备好回答：为什么不用 resourceVersion、为什么用队列、幂等怎么保证、缓存不一致怎么办、怎么扩到多副本。
