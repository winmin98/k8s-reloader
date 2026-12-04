// Package controller implements a small Kubernetes controller that restarts
// Deployments whose referenced ConfigMap has changed.
//
// 背景问题：ConfigMap 是以 Volume / env 方式挂进 Pod 的，改了 ConfigMap 之后，
// 已经运行的 Pod 并不会自动重启，业务读到的还是旧配置。Kubernetes 官方没有这个能力
// （直到 1.28 也只是支持了 sidecar 重启），所以社区有 Reloader 这类工具。
//
// 本控制器做三件事：
//  1. 用 SharedInformer 监听带 k8s-reloader.io/enabled=true 标签的 ConfigMap；
//  2. 配置变化时，找出同命名空间里引用这个 ConfigMap 的 Deployment；
//  3. 在 Pod 模板上打一个 hash 注解，触发 Deployment 滚动更新（等价于 kubectl rollout restart）。
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	applisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const (
	// EnabledLabel 打在 ConfigMap 上，值为 "true" 时才被本控制器接管。
	EnabledLabel = "k8s-reloader.io/enabled"
	// IgnoreAnnotation 打在 Deployment 上，值为 "true" 时跳过重启。
	IgnoreAnnotation = "k8s-reloader.io/ignore"
	// HashAnnotationPrefix 是写到 Pod 模板上的注解前缀，后面拼 ConfigMap 名字。
	// 值变化 → Pod 模板变化 → Deployment 滚动更新。
	HashAnnotationPrefix = "k8s-reloader.io/hash-"

	deletedHash = "deleted"
)

// Request 是一个待处理的 ConfigMap 变更。
// 用结构体而不是字符串 key，是因为删除事件拿不到对象了，需要额外标记。
type Request struct {
	Namespace string
	Name      string
	Deleted   bool
}

// Controller 持有 informer、lister 和限速工作队列。
type Controller struct {
	client kubernetes.Interface

	cmInformer     cache.SharedIndexInformer
	deployInformer cache.SharedIndexInformer

	cmLister     corelisters.ConfigMapLister
	deployLister applisters.DeploymentLister

	queue workqueue.TypedRateLimitingInterface[Request]
}

// New 组装一个 Controller。调用方负责 Start informer 并等待缓存同步。
func New(client kubernetes.Interface, factory informers.SharedInformerFactory) *Controller {
	cmInformer := factory.Core().V1().ConfigMaps()
	deployInformer := factory.Apps().V1().Deployments()

	c := &Controller{
		client:         client,
		cmInformer:     cmInformer.Informer(),
		deployInformer: deployInformer.Informer(),
		cmLister:       cmInformer.Lister(),
		deployLister:   deployInformer.Lister(),
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.DefaultTypedControllerRateLimiter[Request](),
		),
	}

	// 只有「被接管」的 ConfigMap 才进队列，避免整个集群的 ConfigMap 抖动都打到我们身上。
	_, _ = c.cmInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onConfigMapAdd,
		UpdateFunc: c.onConfigMapUpdate,
		DeleteFunc: c.onConfigMapDelete,
	})

	return c
}

// Run 启动 workers 并阻塞到 ctx 被取消。
func (c *Controller) Run(ctx context.Context, workers int) error {
	defer c.queue.ShutDown()

	klog.Infof("starting %d workers", workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c.processNext(ctx) {
			}
		}()
	}

	<-ctx.Done()
	klog.Info("context cancelled, shutting down")
	c.queue.ShutDown()
	wg.Wait()
	return nil
}

// ---------------------------------------------------------------------------
// 事件回调：把「哪个 ConfigMap 变了」丢进队列，真正的逻辑在 sync 里。
// ---------------------------------------------------------------------------

func (c *Controller) onConfigMapAdd(obj any) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || !enabled(cm) {
		return
	}
	c.queue.Add(Request{Namespace: cm.Namespace, Name: cm.Name})
}

func (c *Controller) onConfigMapUpdate(oldObj, newObj any) {
	oldCM, ok1 := oldObj.(*corev1.ConfigMap)
	newCM, ok2 := newObj.(*corev1.ConfigMap)
	if !ok1 || !ok2 || !enabled(newCM) {
		return
	}
	// informer 的 resync 也会触发 Update，内容没变就别重启业务。
	if configMapHash(oldCM) == configMapHash(newCM) {
		klog.V(4).Infof("configmap %s/%s resynced without data change", newCM.Namespace, newCM.Name)
		return
	}
	c.queue.Add(Request{Namespace: newCM.Namespace, Name: newCM.Name})
}

func (c *Controller) onConfigMapDelete(obj any) {
	// informer 在丢失 watch 时可能给出 tombstone，需要拆一层。
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || !enabled(cm) {
		return
	}
	c.queue.Add(Request{Namespace: cm.Namespace, Name: cm.Name, Deleted: true})
}

func enabled(cm *corev1.ConfigMap) bool {
	return cm.Labels[EnabledLabel] == "true"
}

// ---------------------------------------------------------------------------
// 工作循环
// ---------------------------------------------------------------------------

func (c *Controller) processNext(ctx context.Context) bool {
	req, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(req)

	if ctx.Err() != nil {
		return false
	}

	if err := c.sync(ctx, req); err != nil {
		klog.Errorf("sync %s/%s failed: %v", req.Namespace, req.Name, err)
		// 指数退避重试（5ms 起步，最大 1000s），避免把 API Server 打挂。
		c.queue.AddRateLimited(req)
		return true
	}

	c.queue.Forget(req)
	return true
}

// sync 是调谐函数：理论上可以重复执行任意次，结果一致。
func (c *Controller) sync(ctx context.Context, req Request) error {
	deployments, err := c.deployLister.Deployments(req.Namespace).List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list deployments: %w", err)
	}

	hash := deletedHash
	if !req.Deleted {
		cm, err := c.cmLister.ConfigMaps(req.Namespace).Get(req.Name)
		if apierrors.IsNotFound(err) {
			// 已经被删掉了，删除事件会单独处理。
			klog.V(2).Infof("configmap %s/%s not found, skip", req.Namespace, req.Name)
			return nil
		}
		if err != nil {
			return fmt.Errorf("get configmap: %w", err)
		}
		if !enabled(cm) {
			return nil
		}
		hash = configMapHash(cm)
	}

	for _, dep := range deployments {
		if !referencesConfigMap(dep, req.Name) {
			continue
		}
		if dep.Annotations[IgnoreAnnotation] == "true" {
			klog.V(2).Infof("deployment %s/%s opted out", dep.Namespace, dep.Name)
			continue
		}

		key := HashAnnotationPrefix + req.Name
		if dep.Spec.Template.Annotations[key] == hash {
			// 已经是这个版本了，幂等：不要重复触发滚动更新。
			continue
		}

		if err := c.patchPodTemplate(ctx, dep, key, hash); err != nil {
			return fmt.Errorf("patch deployment %s/%s: %w", dep.Namespace, dep.Name, err)
		}
		klog.Infof("rolled out deployment %s/%s, configmap %s hash=%s", dep.Namespace, dep.Name, req.Name, hash)
	}

	return nil
}

// patchPodTemplate 只改一个注解，用 StrategicMergePatch 合并，不会覆盖别人写的字段。
func (c *Controller) patchPodTemplate(ctx context.Context, dep *appsv1.Deployment, key, value string) error {
	patch := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{key: value},
				},
			},
		},
	}
	body, err := json.Marshal(patch)
	if err != nil {
		return err
	}

	_, err = c.client.AppsV1().Deployments(dep.Namespace).Patch(
		ctx, dep.Name, types.StrategicMergePatchType, body, metav1.PatchOptions{},
	)
	return err
}

// ---------------------------------------------------------------------------
// 纯函数：好写单测，也是面试时最容易被追问的部分
// ---------------------------------------------------------------------------

// referencesConfigMap 判断 Deployment 的 Pod 模板是否引用了这个 ConfigMap。
// 覆盖四种常见引用方式：volume、projected volume、envFrom、env.valueFrom。
func referencesConfigMap(dep *appsv1.Deployment, name string) bool {
	spec := dep.Spec.Template.Spec
	containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)

	for _, volume := range spec.Volumes {
		if volume.ConfigMap != nil && volume.ConfigMap.Name == name {
			return true
		}
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.ConfigMap != nil && source.ConfigMap.Name == name {
					return true
				}
			}
		}
	}

	for _, container := range containers {
		for _, envFrom := range container.EnvFrom {
			if envFrom.ConfigMapRef != nil && envFrom.ConfigMapRef.Name == name {
				return true
			}
		}
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.ConfigMapKeyRef != nil &&
				env.ValueFrom.ConfigMapKeyRef.Name == name {
				return true
			}
		}
	}

	return false
}

// configMapHash 对内容做摘要，而不是用 resourceVersion。
// 用 resourceVersion 的话，改个无关的 label 也会触发全量重启。
func configMapHash(cm *corev1.ConfigMap) string {
	h := sha256.New()

	keys := make([]string, 0, len(cm.Data))
	for k := range cm.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\n", k, cm.Data[k])
	}

	binKeys := make([]string, 0, len(cm.BinaryData))
	for k := range cm.BinaryData {
		binKeys = append(binKeys, k)
	}
	sort.Strings(binKeys)
	for _, k := range binKeys {
		fmt.Fprintf(h, "%s=%x\n", k, cm.BinaryData[k])
	}

	return hex.EncodeToString(h.Sum(nil))[:16]
}
