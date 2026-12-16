package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"
)

// LoadBalancers implements cloudprovider.LoadBalancer on the load balancer
// of Contabo Labs.
type LoadBalancers struct {
	api       API
	instances *Instances
	region    string
	accept    bool

	endpointSlices discoverylisters.EndpointSliceLister
	endpointsReady atomic.Bool

	// mu makes the changes of load balancers sequential. Every update
	// needs the latest revision, and an account has few load balancers.
	mu sync.Mutex
}

var _ cloudprovider.LoadBalancer = (*LoadBalancers)(nil)

func newLoadBalancers(api API, cfg Config, instances *Instances) *LoadBalancers {
	region := cfg.Region
	if region == "" {
		region = "EU"
	}
	return &LoadBalancers{api: api, instances: instances, region: region, accept: cfg.AcceptLabsConditions}
}

// errNoEndpointCache means that the EndpointSlice cache is not ready yet.
var errNoEndpointCache = errors.New("the EndpointSlice cache is not ready")

// GetLoadBalancerName returns the name of the load balancer of a Service.
func (l *LoadBalancers) GetLoadBalancerName(_ context.Context, clusterName string, svc *v1.Service) string {
	if name := svc.Annotations[AnnotationName]; name != "" {
		return name
	}
	return defaultLoadBalancerName(clusterName, svc)
}

// lookup finds the load balancer of a Service: by the id annotation, or
// by the name. It returns nil when no load balancer exists.
func (l *LoadBalancers) lookup(ctx context.Context, s serviceSettings) (*contabo.LoadBalancer, error) {
	if s.adoptID != "" {
		lb, err := l.api.GetLoadBalancer(ctx, s.adoptID)
		if contabo.IsNotFound(err) {
			return nil, fmt.Errorf("annotation %s: load balancer %s: %w", AnnotationID, s.adoptID, errAdoptedMissing)
		}
		if err != nil {
			return nil, err
		}
		return &lb, nil
	}
	all, err := l.api.ListLoadBalancers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	var found []contabo.LoadBalancer
	for _, lb := range all {
		if lb.Name == s.name {
			found = append(found, lb)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		// The list does not always carry the subscription.
		lb, err := l.api.GetLoadBalancer(ctx, found[0].ID)
		if err != nil {
			return nil, err
		}
		return &lb, nil
	default:
		return nil, fmt.Errorf("%d load balancers have the name %q; set annotation %s", len(found), s.name, AnnotationID)
	}
}

// GetLoadBalancer returns the status of the load balancer of a Service.
func (l *LoadBalancers) GetLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	s, err := parseServiceSettings(clusterName, svc)
	if err != nil {
		// The settings can be wrong, but the service controller also asks
		// before a delete. Look up by name only.
		s = serviceSettings{adoptID: svc.Annotations[AnnotationID], name: l.GetLoadBalancerName(ctx, clusterName, svc)}
	}
	lb, err := l.lookup(ctx, s)
	if err != nil || lb == nil {
		return nil, false, err
	}
	return loadBalancerStatus(lb), true, nil
}

// EnsureLoadBalancer creates or updates the load balancer of a Service.
func (l *LoadBalancers) EnsureLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	return l.ensure(ctx, clusterName, svc, nodes, true)
}

// UpdateLoadBalancer updates the servers of the load balancer of a Service.
func (l *LoadBalancers) UpdateLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node) error {
	_, err := l.ensure(ctx, clusterName, svc, nodes, false)
	return err
}

func (l *LoadBalancers) ensure(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node, create bool) (*v1.LoadBalancerStatus, error) {
	s, err := parseServiceSettings(clusterName, svc)
	if err != nil {
		return nil, err
	}
	servers, err := l.servers(ctx, svc, s, nodes)
	if err != nil {
		return nil, err
	}
	want := desiredConfig(s, servers)

	l.mu.Lock()
	defer l.mu.Unlock()
	lb, err := l.lookup(ctx, s)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		if !create {
			return nil, fmt.Errorf("load balancer %q does not exist", s.name)
		}
		return l.create(ctx, s, want)
	}
	if lb.Canceled() && s.adoptID == "" {
		// A deleted and re-created Service gets its load balancer back.
		if err := l.api.RevokeCancellation(ctx, lb.TenantID, lb.SubscriptionID); err != nil {
			return nil, fmt.Errorf("revoke the cancellation of load balancer %s: %w", lb.ID, err)
		}
		klog.Infof("Revoked the cancellation of load balancer %s (%s)", lb.Name, lb.ID)
	}
	if lb.Status == contabo.StatusSuspended {
		return nil, fmt.Errorf("load balancer %s is suspended; see the Customer Control Panel", lb.ID)
	}
	if !sameConfig(*lb, want) {
		updated, err := l.update(ctx, lb, want)
		if err != nil {
			return nil, err
		}
		lb = updated
	}
	return loadBalancerStatus(lb), nil
}

func (l *LoadBalancers) create(ctx context.Context, s serviceSettings, want contabo.LoadBalancerConfig) (*v1.LoadBalancerStatus, error) {
	if !l.accept {
		return nil, errors.New("the controller does not create a load balancer before you accept the conditions of Contabo Labs: set CONTABO_ACCEPT_LABS_CONDITIONS=true, or adopt an existing load balancer with annotation " + AnnotationID)
	}
	want.Region = l.region
	want.AcceptedConditions = &contabo.AcceptedConditions{NoSLA: true, Terms: true}
	lb, err := l.api.CreateLoadBalancer(ctx, want)
	if contabo.HasCode(err, contabo.CodeLimitReached) {
		return nil, fmt.Errorf("%w; during the Labs phase, an account can have only 1 load balancer in each location, and a canceled load balancer also counts. Adopt the existing load balancer with annotation %s", err, AnnotationID)
	}
	if err != nil {
		return nil, fmt.Errorf("create load balancer %q: %w", s.name, err)
	}
	klog.Infof("Created load balancer %s (%s) with address %s", lb.Name, lb.ID, lb.IPv4)
	return loadBalancerStatus(&lb), nil
}

// update sends a configuration with the revision of lb. When someone else
// changed the load balancer in the meantime, it reads the load balancer
// again and tries 1 more time.
func (l *LoadBalancers) update(ctx context.Context, lb *contabo.LoadBalancer, want contabo.LoadBalancerConfig) (*contabo.LoadBalancer, error) {
	for attempt := 0; ; attempt++ {
		want.Revision = lb.Revision
		updated, err := l.api.UpdateLoadBalancer(ctx, lb.ID, want)
		if err == nil {
			klog.Infof("Updated load balancer %s (%s) to revision %d", updated.Name, updated.ID, updated.Revision)
			return &updated, nil
		}
		if attempt > 0 || !contabo.HasCode(err, contabo.CodeChangedByOthers) {
			return nil, fmt.Errorf("update load balancer %s: %w", lb.ID, err)
		}
		fresh, err := l.api.GetLoadBalancer(ctx, lb.ID)
		if err != nil {
			return nil, err
		}
		if sameConfig(fresh, want) {
			return &fresh, nil
		}
		lb = &fresh
	}
}

// EnsureLoadBalancerDeleted cancels the load balancer of a Service. For an
// adopted load balancer, or with cancel-on-delete set to false, it only
// removes the servers.
func (l *LoadBalancers) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, svc *v1.Service) error {
	s, err := parseServiceSettings(clusterName, svc)
	if err != nil {
		// The Service can be wrong and still need a clean-up.
		s = serviceSettings{adoptID: svc.Annotations[AnnotationID], name: l.GetLoadBalancerName(ctx, clusterName, svc), cancelOnDelete: svc.Annotations[AnnotationID] == ""}
		if v, berr := boolAnnotation(svc, AnnotationCancelOnDelete, true); berr == nil && !v {
			s.cancelOnDelete = false
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lb, err := l.lookup(ctx, s)
	if err != nil {
		if errors.Is(err, errAdoptedMissing) {
			return nil
		}
		return err
	}
	if lb == nil {
		return nil
	}
	if len(lb.Servers) > 0 {
		release := configOf(*lb)
		release.Servers = []contabo.LoadBalancerServer{}
		if _, err := l.update(ctx, lb, release); err != nil {
			return err
		}
		klog.Infof("Removed the servers of load balancer %s (%s)", lb.Name, lb.ID)
	}
	if !s.cancelOnDelete || lb.Canceled() {
		return nil
	}
	if lb.SubscriptionID == "" || lb.TenantID == "" {
		return fmt.Errorf("load balancer %s has no subscription to cancel", lb.ID)
	}
	date, err := l.api.CancelSubscription(ctx, lb.TenantID, lb.SubscriptionID)
	if err != nil {
		return fmt.Errorf("cancel load balancer %s: %w", lb.ID, err)
	}
	klog.Infof("Canceled load balancer %s (%s). Contabo keeps it until %s", lb.Name, lb.ID, date)
	return nil
}

// errAdoptedMissing means that the load balancer of the id annotation does
// not exist. A delete of the Service then has nothing to do.
var errAdoptedMissing = errors.New("the load balancer does not exist")

// servers returns the servers of the load balancer: the main IPv4 address
// of each selected node and the backend port.
func (l *LoadBalancers) servers(ctx context.Context, svc *v1.Service, s serviceSettings, nodes []*v1.Node) ([]contabo.LoadBalancerServer, error) {
	needEndpoints := s.backendMode == backendTargetPort || (s.backendMode == backendNodePort && svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal)
	var withEndpoints map[string]bool
	backendPort := s.backendPort
	if needEndpoints {
		var err error
		var port int
		withEndpoints, port, err = l.endpointNodes(svc, s.servicePort)
		if err != nil {
			return nil, err
		}
		if backendPort == 0 {
			backendPort = port
		}
	}
	if backendPort == 0 {
		return nil, fmt.Errorf("the target port %q of the Service has no ready endpoint yet", s.servicePort.TargetPort.String())
	}
	var selected []*v1.Node
	for _, node := range nodes {
		if s.nodeSelector != nil && !s.nodeSelector.Matches(labels.Set(node.Labels)) {
			continue
		}
		if needEndpoints && !withEndpoints[node.Name] {
			continue
		}
		selected = append(selected, node)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })
	var servers []contabo.LoadBalancerServer
	for _, node := range selected {
		ip, err := l.instances.mainIPv4(ctx, node)
		if err != nil {
			klog.Warningf("Node %s is not a server of the load balancer of %s/%s: %v", node.Name, svc.Namespace, svc.Name, err)
			continue
		}
		server := contabo.LoadBalancerServer{IP: ip, Port: backendPort}
		if !slices.Contains(servers, server) {
			servers = append(servers, server)
		}
	}
	if len(servers) > maxServers {
		klog.Warningf("The load balancer of %s/%s accepts %d servers at most; %d nodes match. Use annotation %s", svc.Namespace, svc.Name, maxServers, len(servers), AnnotationNodeSelector)
		servers = servers[:maxServers]
	}
	sortServers(servers)
	return servers, nil
}

// endpointNodes returns the nodes with a ready endpoint of the Service and
// the port number of the endpoints for the service port.
func (l *LoadBalancers) endpointNodes(svc *v1.Service, port v1.ServicePort) (map[string]bool, int, error) {
	if l.endpointSlices == nil || !l.endpointsReady.Load() {
		return nil, 0, errNoEndpointCache
	}
	selector := labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: svc.Name})
	list, err := l.endpointSlices.EndpointSlices(svc.Namespace).List(selector)
	if err != nil {
		return nil, 0, err
	}
	nodes := map[string]bool{}
	number := 0
	for _, slice := range list {
		portOK := false
		for _, p := range slice.Ports {
			if p.Port != nil && (p.Name == nil && port.Name == "" || p.Name != nil && *p.Name == port.Name) {
				portOK = true
				if number == 0 {
					number = int(*p.Port)
				}
			}
		}
		if !portOK {
			continue
		}
		for _, ep := range slice.Endpoints {
			if ep.NodeName == nil || (ep.Conditions.Ready != nil && !*ep.Conditions.Ready) {
				continue
			}
			nodes[*ep.NodeName] = true
		}
	}
	return nodes, number, nil
}

// desiredConfig is the configuration that the API gets for a Service.
func desiredConfig(s serviceSettings, servers []contabo.LoadBalancerServer) contabo.LoadBalancerConfig {
	cfg := contabo.LoadBalancerConfig{
		Name:      s.name,
		Protocol:  s.protocol,
		Port:      int(s.servicePort.Port),
		Algorithm: s.algorithm,
		Hostnames: s.hostnames,
		Servers:   servers,
	}
	if cfg.Servers == nil {
		cfg.Servers = []contabo.LoadBalancerServer{}
	}
	if s.protocol == ProtocolHTTPS {
		redirect := s.redirect
		cfg.RedirectHTTPToHTTPS = &redirect
	}
	return cfg
}

// configOf returns the current configuration of a load balancer.
func configOf(lb contabo.LoadBalancer) contabo.LoadBalancerConfig {
	cfg := contabo.LoadBalancerConfig{
		Name:      lb.Name,
		Protocol:  lb.Protocol,
		Port:      lb.Port,
		Algorithm: lb.Algorithm,
		Hostnames: slices.Clone(lb.Hostnames),
		Servers:   slices.Clone(lb.Servers),
	}
	if lb.Protocol == ProtocolHTTPS {
		redirect := lb.RedirectHTTPToHTTPS != nil && *lb.RedirectHTTPToHTTPS
		cfg.RedirectHTTPToHTTPS = &redirect
	}
	if cfg.Servers == nil {
		cfg.Servers = []contabo.LoadBalancerServer{}
	}
	return cfg
}

// sameConfig reports whether the load balancer already has the
// configuration. Every update changes the revision and makes the load
// balancer pending for some seconds, so the controller sends no update
// without a difference.
func sameConfig(lb contabo.LoadBalancer, want contabo.LoadBalancerConfig) bool {
	have := configOf(lb)
	if have.Name != want.Name || have.Protocol != want.Protocol || have.Port != want.Port || have.Algorithm != want.Algorithm {
		return false
	}
	if boolValue(have.RedirectHTTPToHTTPS) != boolValue(want.RedirectHTTPToHTTPS) {
		return false
	}
	a, b := slices.Clone(have.Hostnames), slices.Clone(want.Hostnames)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		return false
	}
	sa, sb := slices.Clone(have.Servers), slices.Clone(want.Servers)
	sortServers(sa)
	sortServers(sb)
	return slices.Equal(sa, sb)
}

func boolValue(b *bool) bool { return b != nil && *b }

func sortServers(servers []contabo.LoadBalancerServer) {
	slices.SortFunc(servers, func(a, b contabo.LoadBalancerServer) int {
		if a.IP != b.IP {
			if normalizeIP(a.IP) < normalizeIP(b.IP) {
				return -1
			}
			return 1
		}
		return a.Port - b.Port
	})
}

// loadBalancerStatus returns the address of the load balancer. The mode is
// Proxy: the load balancer ends the connection and opens a new one, so the
// traffic inside the cluster must also go through the load balancer.
func loadBalancerStatus(lb *contabo.LoadBalancer) *v1.LoadBalancerStatus {
	if lb.IPv4 == "" {
		return &v1.LoadBalancerStatus{}
	}
	mode := v1.LoadBalancerIPModeProxy
	return &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: lb.IPv4, IPMode: &mode}}}
}
