// Package provider implements the Kubernetes cloud provider interface for
// Contabo: node metadata from the Contabo API (InstancesV2) and Services of
// type LoadBalancer on the load balancer of Contabo Labs.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	"k8s.io/client-go/informers"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"
)

// ProviderName is the name that --cloud-provider selects.
const ProviderName = "contabo"

// Version is set by the build (main.version).
var Version = "dev"

// Config is read from environment variables.
type Config struct {
	APIURL      string
	AuthURL     string
	Credentials contabo.Credentials
	// Region is the location of new load balancers. During the Labs phase,
	// the only location is EU.
	Region string
	// AcceptLabsConditions accepts the no-SLA notice of Contabo Labs and
	// the general terms when the controller creates a load balancer. The
	// API does not create a load balancer without it.
	AcceptLabsConditions bool
	// CacheTTL is how long the list of instances stays cached.
	CacheTTL time.Duration
}

// ConfigFromEnv reads the configuration from the environment.
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		APIURL:  envOr("CONTABO_API_URL", "https://api.contabo.com"),
		AuthURL: envOr("CONTABO_AUTH_URL", "https://auth.contabo.com/auth/realms/contabo/protocol/openid-connect/token"),
		Credentials: contabo.Credentials{
			ClientID:     os.Getenv("CONTABO_CLIENT_ID"),
			ClientSecret: os.Getenv("CONTABO_CLIENT_SECRET"),
			APIUser:      os.Getenv("CONTABO_API_USER"),
			APIPassword:  os.Getenv("CONTABO_API_PASSWORD"),
		},
		Region:   envOr("CONTABO_LOAD_BALANCER_REGION", "EU"),
		CacheTTL: time.Minute,
	}
	var missing []string
	for name, value := range map[string]string{
		"CONTABO_CLIENT_ID":     cfg.Credentials.ClientID,
		"CONTABO_CLIENT_SECRET": cfg.Credentials.ClientSecret,
		"CONTABO_API_USER":      cfg.Credentials.APIUser,
		"CONTABO_API_PASSWORD":  cfg.Credentials.APIPassword,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return cfg, fmt.Errorf("missing environment variables: %s", strings.Join(sortStrings(missing), ", "))
	}
	if raw := os.Getenv("CONTABO_ACCEPT_LABS_CONDITIONS"); raw != "" {
		accept, err := strconv.ParseBool(raw)
		if err != nil {
			return cfg, fmt.Errorf("CONTABO_ACCEPT_LABS_CONDITIONS: %w", err)
		}
		cfg.AcceptLabsConditions = accept
	}
	return cfg, nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// API is the part of the Contabo client that the provider uses. Tests use a
// fake.
type API interface {
	ListInstances(ctx context.Context) ([]contabo.Instance, error)
	GetInstance(ctx context.Context, id int64) (contabo.Instance, error)
	ListPrivateNetworks(ctx context.Context) ([]contabo.PrivateNetwork, error)
	ListLoadBalancers(ctx context.Context) ([]contabo.LoadBalancer, error)
	GetLoadBalancer(ctx context.Context, id string) (contabo.LoadBalancer, error)
	CreateLoadBalancer(ctx context.Context, cfg contabo.LoadBalancerConfig) (contabo.LoadBalancer, error)
	UpdateLoadBalancer(ctx context.Context, id string, cfg contabo.LoadBalancerConfig) (contabo.LoadBalancer, error)
	CancelSubscription(ctx context.Context, tenantID, subscriptionID string) (string, error)
	RevokeCancellation(ctx context.Context, tenantID, subscriptionID string) error
}

// Cloud implements cloudprovider.Interface.
type Cloud struct {
	api           API
	instances     *Instances
	loadBalancers *LoadBalancers
}

var _ cloudprovider.Interface = (*Cloud)(nil)

// New builds the provider from a configuration and an API client.
func New(cfg Config, api API) *Cloud {
	instances := newInstances(api, cfg.CacheTTL)
	return &Cloud{
		api:           api,
		instances:     instances,
		loadBalancers: newLoadBalancers(api, cfg, instances),
	}
}

// Register registers the provider under ProviderName.
func Register() {
	cloudprovider.RegisterCloudProvider(ProviderName, func(_ io.Reader) (cloudprovider.Interface, error) {
		cfg, err := ConfigFromEnv()
		if err != nil {
			return nil, err
		}
		client, err := contabo.New(contabo.Options{
			APIURL:      cfg.APIURL,
			AuthURL:     cfg.AuthURL,
			Credentials: cfg.Credentials,
			MaxRetries:  3,
			UserAgent:   "contabo-cloud-controller-manager/" + Version,
		})
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.CheckCredentials(ctx); err != nil {
			if errors.Is(err, contabo.ErrInvalidCredentials) {
				return nil, err
			}
			// The API can be down for a moment. The controllers retry.
			klog.Warningf("Could not check the Contabo credentials: %v", err)
		}
		return New(cfg, client), nil
	})
}

// Initialize starts the informer that the load balancer code uses to find
// the nodes with endpoints of a Service.
func (c *Cloud) Initialize(clientBuilder cloudprovider.ControllerClientBuilder, stop <-chan struct{}) {
	client := clientBuilder.ClientOrDie("contabo-cloud-provider")
	factory := informers.NewSharedInformerFactory(client, 10*time.Minute)
	slices := factory.Discovery().V1().EndpointSlices()
	c.loadBalancers.endpointSlices = slices.Lister()
	slicesSynced := slices.Informer().HasSynced
	factory.Start(stop)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for !slicesSynced() {
			select {
			case <-ctx.Done():
				klog.Warning("The EndpointSlice cache did not sync in 2 minutes")
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		c.loadBalancers.endpointsReady.Store(true)
	}()
}

// LoadBalancer returns the load balancer implementation.
func (c *Cloud) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return c.loadBalancers, true }

// LoadBalancers returns the load balancer implementation with its concrete
// type, for the controller of the load balancer class.
func (c *Cloud) LoadBalancers() *LoadBalancers { return c.loadBalancers }

// Instances is not implemented: InstancesV2 replaces it.
func (c *Cloud) Instances() (cloudprovider.Instances, bool) { return nil, false }

// InstancesV2 returns the node metadata implementation.
func (c *Cloud) InstancesV2() (cloudprovider.InstancesV2, bool) { return c.instances, true }

// Zones is not implemented: InstancesV2 returns the zone.
func (c *Cloud) Zones() (cloudprovider.Zones, bool) { return nil, false }

// Clusters is not implemented.
func (c *Cloud) Clusters() (cloudprovider.Clusters, bool) { return nil, false }

// Routes is not implemented: the network plugin routes the pod traffic.
func (c *Cloud) Routes() (cloudprovider.Routes, bool) { return nil, false }

// ProviderName returns "contabo".
func (c *Cloud) ProviderName() string { return ProviderName }

// HasClusterID returns true: the cluster name names the load balancers.
func (c *Cloud) HasClusterID() bool { return true }
