package controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
)

// newTestController 用 fake clientset 起一套 informer + lister，
// 不需要真集群，go test 就能验证调谐逻辑。
func newTestController(t *testing.T, objects ...runtime.Object) (*fake.Clientset, *Controller) {
	t.Helper()

	client := fake.NewSimpleClientset(objects...)
	factory := informers.NewSharedInformerFactory(client, 0)
	ctrl := New(client, factory)

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })

	factory.Start(stop)
	for informerType, ok := range factory.WaitForCacheSync(stop) {
		if !ok {
			t.Fatalf("informer %v 缓存同步失败", informerType)
		}
	}
	return client, ctrl
}

func newDeployment(name, namespace, configMap string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "nginx:1.27"}},
					Volumes: []corev1.Volume{{
						Name: "config",
						VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: configMap},
							},
						},
					}},
				},
			},
		},
	}
}

func newConfigMap(name, namespace string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{EnabledLabel: "true"},
		},
		Data: data,
	}
}

// 核心场景：ConfigMap 内容变了，引用它的 Deployment 应该被打上新注解。
func TestSyncRollsOutReferencingDeployment(t *testing.T) {
	ctx := context.Background()
	cm := newConfigMap("web-config", "default", map[string]string{"timeout": "3s"})
	dep := newDeployment("web", "default", "web-config")
	unrelated := newDeployment("worker", "default", "other-config")

	client, ctrl := newTestController(t, cm, dep, unrelated)
	client.ClearActions()

	if err := ctrl.sync(ctx, Request{Namespace: "default", Name: "web-config"}); err != nil {
		t.Fatalf("sync 返回错误: %v", err)
	}

	got, err := client.AppsV1().Deployments("default").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 Deployment 失败: %v", err)
	}
	key := HashAnnotationPrefix + "web-config"
	if got.Spec.Template.Annotations[key] != configMapHash(cm) {
		t.Fatalf("期望注解 %s=%s，实际 %q", key, configMapHash(cm), got.Spec.Template.Annotations[key])
	}

	// 不引用这个 ConfigMap 的 Deployment 不能被动到。
	other, err := client.AppsV1().Deployments("default").Get(ctx, "worker", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 Deployment 失败: %v", err)
	}
	if _, ok := other.Spec.Template.Annotations[key]; ok {
		t.Fatal("无关的 Deployment 被误改了")
	}
}

// 幂等：内容没变时重复调谐不应该再发 Patch，否则每次 resync 都会重启业务。
func TestSyncIsIdempotent(t *testing.T) {
	ctx := context.Background()
	cm := newConfigMap("web-config", "default", map[string]string{"timeout": "3s"})
	dep := newDeployment("web", "default", "web-config")

	client, ctrl := newTestController(t, cm, dep)

	if err := ctrl.sync(ctx, Request{Namespace: "default", Name: "web-config"}); err != nil {
		t.Fatalf("第一次 sync 失败: %v", err)
	}

	// 真集群里 patch 之后，watch 事件会把新对象推回本地缓存；测试里要手动补这一步，
	// 否则读到的是旧缓存（informer 缓存是最终一致的，这点面试常问）。
	patched, err := client.AppsV1().Deployments("default").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 Deployment 失败: %v", err)
	}
	if err := ctrl.deployInformer.GetStore().Update(patched); err != nil {
		t.Fatalf("同步本地缓存失败: %v", err)
	}
	client.ClearActions()

	if err := ctrl.sync(ctx, Request{Namespace: "default", Name: "web-config"}); err != nil {
		t.Fatalf("第二次 sync 失败: %v", err)
	}

	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatalf("内容没变却又发了 patch: %+v", action)
		}
	}
}

// 内容真的变了，注解要跟着变，才能触发新的一轮滚动更新。
func TestSyncUpdatesHashWhenDataChanges(t *testing.T) {
	ctx := context.Background()
	oldData := map[string]string{"timeout": "3s"}
	cm := newConfigMap("web-config", "default", oldData)
	dep := newDeployment("web", "default", "web-config")

	client, ctrl := newTestController(t, cm, dep)

	if err := ctrl.sync(ctx, Request{Namespace: "default", Name: "web-config"}); err != nil {
		t.Fatalf("sync 失败: %v", err)
	}

	updated := newConfigMap("web-config", "default", map[string]string{"timeout": "10s"})
	if _, err := client.CoreV1().ConfigMaps("default").Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("更新 ConfigMap 失败: %v", err)
	}
	// 让 informer 感知到这次更新（伪集群里没有 watch 回放那么快）。
	if err := ctrl.cmInformer.GetStore().Update(updated); err != nil {
		t.Fatalf("同步本地缓存失败: %v", err)
	}

	if err := ctrl.sync(ctx, Request{Namespace: "default", Name: "web-config"}); err != nil {
		t.Fatalf("第二次 sync 失败: %v", err)
	}

	got, err := client.AppsV1().Deployments("default").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 Deployment 失败: %v", err)
	}
	want := configMapHash(updated)
	if got.Spec.Template.Annotations[HashAnnotationPrefix+"web-config"] != want {
		t.Fatalf("注解没有随内容更新，期望 %s", want)
	}
}

func TestReferencesConfigMap(t *testing.T) {
	dep := newDeployment("web", "default", "web-config")

	if !referencesConfigMap(dep, "web-config") {
		t.Fatal("volume 引用应该被识别")
	}
	if referencesConfigMap(dep, "another-config") {
		t.Fatal("没引用的名字不应该被识别")
	}

	// envFrom 引用
	envDep := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:    "app",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "env-config"}}}},
		}},
	}}}}
	if !referencesConfigMap(envDep, "env-config") {
		t.Fatal("envFrom 引用应该被识别")
	}

	// env.valueFrom 引用
	valueDep := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "app",
			Env: []corev1.EnvVar{{
				Name:      "TIMEOUT",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "key-config"}}},
			}},
		}},
	}}}}
	if !referencesConfigMap(valueDep, "key-config") {
		t.Fatal("env.valueFrom 引用应该被识别")
	}
}

func TestConfigMapHashIsOrderIndependent(t *testing.T) {
	a := newConfigMap("a", "default", map[string]string{"x": "1", "y": "2"})
	b := newConfigMap("b", "default", map[string]string{"y": "2", "x": "1"})
	if configMapHash(a) != configMapHash(b) {
		t.Fatal("同样内容、不同 key 顺序，hash 应该一致")
	}

	c := newConfigMap("c", "default", map[string]string{"x": "1", "y": "3"})
	if configMapHash(a) == configMapHash(c) {
		t.Fatal("内容不同，hash 不应该一致")
	}
}
