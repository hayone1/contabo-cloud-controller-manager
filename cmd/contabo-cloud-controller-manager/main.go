// Command contabo-cloud-controller-manager is the cloud controller manager
// for Contabo. It sets the provider ID, the addresses and the location of
// the nodes, and it manages Services of type LoadBalancer on the load
// balancer of Contabo Labs.
package main

import (
	"context"
	"os"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/provider"
	"k8s.io/apimachinery/pkg/util/wait"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/app"
	"k8s.io/cloud-provider/app/config"
	"k8s.io/cloud-provider/names"
	"k8s.io/cloud-provider/options"
	"k8s.io/component-base/cli"
	cliflag "k8s.io/component-base/cli/flag"
	_ "k8s.io/component-base/logs/json/register"          // register the JSON log format
	_ "k8s.io/component-base/metrics/prometheus/clientgo" // client-go metrics
	_ "k8s.io/component-base/metrics/prometheus/version"  // version metric
	genericcontrollermanager "k8s.io/controller-manager/app"
	"k8s.io/controller-manager/controller"
	"k8s.io/klog/v2"
)

// version and commit are set at build time with -ldflags "-X main.version=...".
var (
	version = "dev"
	commit  = "none"
)

func main() {
	provider.Version = version
	klog.Infof("contabo-cloud-controller-manager %s (commit %s)", version, commit)
	provider.Register()

	opts, err := options.NewCloudControllerManagerOptions()
	if err != nil {
		klog.Fatalf("Could not initialize the options: %v", err)
	}
	opts.KubeCloudShared.CloudProvider.Name = provider.ProviderName

	command := app.NewCloudControllerManagerCommand(opts, cloudInitializer, controllerInitializers(), names.CCMControllerAliases(), cliflag.NamedFlagSets{}, wait.NeverStop)
	os.Exit(cli.Run(command))
}

func cloudInitializer(cfg *config.CompletedConfig) cloudprovider.Interface {
	cloudConfig := cfg.ComponentConfig.KubeCloudShared.CloudProvider
	cloud, err := cloudprovider.InitCloudProvider(cloudConfig.Name, cloudConfig.CloudConfigFile)
	if err != nil {
		klog.Fatalf("Could not initialize the cloud provider: %v", err)
	}
	if cloud == nil {
		klog.Fatalf("The cloud provider %q is not known", cloudConfig.Name)
	}
	return cloud
}

// controllerInitializers adds the controller for the load balancer class to
// the default controllers: cloud-node, cloud-node-lifecycle, service and
// route. The route controller does nothing, because Routes() is not
// implemented.
func controllerInitializers() map[string]app.ControllerInitFuncConstructor {
	initializers := map[string]app.ControllerInitFuncConstructor{}
	for name, constructor := range app.DefaultInitFuncConstructors {
		initializers[name] = constructor
	}
	initializers[provider.ClassControllerName] = app.ControllerInitFuncConstructor{
		InitContext: app.ControllerInitContext{ClientName: "contabo-load-balancer-controller"},
		Constructor: startClassController,
	}
	return initializers
}

func startClassController(initContext app.ControllerInitContext, completed *config.CompletedConfig, cloud cloudprovider.Interface) app.InitFunc {
	return func(ctx context.Context, controllerContext genericcontrollermanager.ControllerContext) (controller.Interface, bool, error) {
		contaboCloud, ok := cloud.(*provider.Cloud)
		if !ok {
			klog.Warningf("The %s controller needs the contabo cloud provider", provider.ClassControllerName)
			return nil, false, nil
		}
		client := completed.ClientBuilder.ClientOrDie(initContext.ClientName)
		ctrl, err := provider.NewClassController(client, controllerContext.InformerFactory, contaboCloud.LoadBalancers(), completed.ComponentConfig.KubeCloudShared.ClusterName)
		if err != nil {
			return nil, false, err
		}
		controllerContext.InformerFactory.Start(ctx.Done())
		go ctrl.Run(ctx, 2)
		return ctrl, true, nil
	}
}
