// Command contabo-autoscaler-provider is the external gRPC cloud provider of
// the Kubernetes Cluster Autoscaler for Contabo.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/autoscaler"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/autoscaler/protos"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/provider"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// version and commit are set at build time with -ldflags "-X main.version=...".
var (
	version = "dev"
	commit  = "none"
)

func main() {
	klog.InitFlags(nil)
	configPath := flag.String("config", "/etc/contabo-autoscaler/config.yaml", "The configuration file.")
	workerConfig := flag.String("worker-config", "/etc/contabo-autoscaler-secret/worker.yaml", "The Talos worker configuration of the cluster.")
	talosconfig := flag.String("talosconfig", "/etc/contabo-autoscaler-secret/talosconfig", "A talosconfig with the role os:admin. Without the file, the provider wipes a server with a reinstall.")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "The namespace of the ContaboMachine objects.")
	grpcAddress := flag.String("grpc-address", "127.0.0.1:8086", "The address for the Cluster Autoscaler. The connection has no encryption, so keep a loopback address.")
	healthAddress := flag.String("health-address", ":8081", "The address of /healthz and /readyz.")
	metricsAddress := flag.String("metrics-address", ":8080", "The address of /metrics.")
	leaderElect := flag.Bool("leader-elect", true, "Run the work only on 1 replica.")
	flag.Parse()
	ctrl.SetLogger(klog.NewKlogr())
	klog.Infof("contabo-autoscaler-provider %s (commit %s)", version, commit)

	if err := run(ctrl.SetupSignalHandler(), options{
		config: *configPath, workerConfig: *workerConfig, talosconfig: *talosconfig, namespace: *namespace,
		grpcAddress: *grpcAddress, healthAddress: *healthAddress, metricsAddress: *metricsAddress, leaderElect: *leaderElect,
	}); err != nil {
		klog.ErrorS(err, "The provider stops")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}

type options struct {
	config, workerConfig, talosconfig, namespace string
	grpcAddress, healthAddress, metricsAddress   string
	leaderElect                                  bool
}

func run(ctx context.Context, o options) error {
	if o.namespace == "" {
		return errors.New("set --namespace or POD_NAMESPACE")
	}
	cfg, err := autoscaler.LoadConfig(o.config)
	if err != nil {
		return err
	}
	worker, err := os.ReadFile(o.workerConfig)
	if err != nil {
		return fmt.Errorf("worker configuration: %w", err)
	}
	admin, err := os.ReadFile(o.talosconfig)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("talosconfig: %w", err)
	}
	talos, err := autoscaler.NewTalosAPI(cfg.Install.FactoryURL, admin)
	if err != nil {
		return err
	}
	env, err := provider.ConfigFromEnv()
	if err != nil {
		return err
	}
	api, err := contabo.New(contabo.Options{
		APIURL: env.APIURL, AuthURL: env.AuthURL, Credentials: env.Credentials,
		MaxRetries: 3, UserAgent: "contabo-autoscaler-provider/" + version,
	})
	if err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                        scheme,
		LeaderElection:                o.leaderElect,
		LeaderElectionID:              "contabo-autoscaler-provider",
		LeaderElectionNamespace:       o.namespace,
		LeaderElectionReleaseOnCancel: true,
		HealthProbeBindAddress:        o.healthAddress,
		Metrics:                       metricsserver.Options{BindAddress: o.metricsAddress},
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&v1alpha1.ContaboMachine{}: {Namespaces: map[string]cache.Config{o.namespace: {}}},
		}},
	})
	if err != nil {
		return err
	}
	r := &autoscaler.Reconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), API: api, Talos: talos, Config: cfg,
		BaseConfig: worker, Namespace: o.namespace, Events: mgr.GetEventRecorder("contabo-autoscaler-provider"), Now: time.Now,
	}
	server := &autoscaler.Server{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Config: cfg, Namespace: o.namespace}
	if err := errors.Join(
		r.SetupWithManager(mgr),
		mgr.Add(r),
		mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return serve(ctx, o.grpcAddress, server) })),
		mgr.AddHealthzCheck("ping", healthz.Ping),
		mgr.AddReadyzCheck("ping", healthz.Ping),
	); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func serve(ctx context.Context, address string, s protos.CloudProviderServer) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	g := grpc.NewServer()
	protos.RegisterCloudProviderServer(g, s)
	go func() {
		<-ctx.Done()
		g.Stop()
	}()
	klog.Infof("The Cluster Autoscaler can connect to %s", address)
	return g.Serve(listener)
}
