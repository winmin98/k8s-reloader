// Command k8s-reloader 启动 ConfigMap 变更控制器。
//
// 本地调试：go run . --kubeconfig ~/.kube/config -v=4
// 集群内运行：见 deploy/ 目录，靠 ServiceAccount 拿权限。
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"k8s-reloader/internal/controller"
)

func main() {
	var (
		kubeconfig = flag.String("kubeconfig", "", "kubeconfig 路径；留空则依次尝试 in-cluster 与 ~/.kube/config")
		workers    = flag.Int("workers", 2, "并发处理 ConfigMap 变更的 worker 数量")
		resync     = flag.Duration("resync", 30*time.Minute, "informer 全量重新同步间隔，0 表示关闭")
	)
	klog.InitFlags(nil) // 把 -v / -logtostderr 等 klog 参数注册到 flag 里
	flag.Parse()

	cfg, err := buildConfig(*kubeconfig)
	if err != nil {
		klog.Exitf("构建 kubeconfig 失败: %v", err)
	}

	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Exitf("创建 clientset 失败: %v", err)
	}

	// 一个 factory 里创建的所有 informer 共用一条 watch 连接池，比每个资源各建一个省。
	factory := informers.NewSharedInformerFactory(client, *resync)
	ctrl := controller.New(client, factory)

	// 收到 Ctrl+C / SIGTERM 时先把 ctx 关掉，让 worker 优雅退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	klog.Info("informer cache synced, controller ready")

	if err := ctrl.Run(ctx, *workers); err != nil {
		klog.Exitf("控制器退出: %v", err)
	}
	klog.Info("controller stopped")
}

// buildConfig 优先用显式传入的 kubeconfig，其次 in-cluster，
// 最后回退到开发机的 ~/.kube/config，方便本地 go run 调试。
func buildConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}

	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	} else {
		klog.V(2).Infof("不在集群内运行 (%v)，回退到 ~/.kube/config", err)
	}

	return clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
}
