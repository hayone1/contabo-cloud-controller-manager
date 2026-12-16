package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeAPI is an in-memory Contabo API with the behavior of the live load
// balancer API: 1 load balancer for each region, a revision check on
// update, and only main IPv4 addresses of instances as servers.
type fakeAPI struct {
	mu        sync.Mutex
	instances []contabo.Instance
	networks  []contabo.PrivateNetwork
	lbs       map[string]*contabo.LoadBalancer
	nextID    int

	creates, updates, cancels, revokes int
	lastCreate                         contabo.LoadBalancerConfig
	// conflictOnce makes the next update fail with LB_CHANGED_BY_OTHERS.
	conflictOnce bool
}

func newFakeAPI() *fakeAPI {
	f := &fakeAPI{lbs: map[string]*contabo.LoadBalancer{}}
	for i, ip := range []string{"203.0.113.10", "203.0.113.11", "203.0.113.12"} {
		instance := contabo.Instance{
			InstanceID: contabo.Number(100 + i), Name: fmt.Sprintf("vmi%d", 100+i), DisplayName: fmt.Sprintf("node-%d", i),
			Region: "EU", DataCenter: "European Union 2", ProductID: "V92", Status: "running",
		}
		instance.IPConfig.V4.IP = ip
		instance.IPConfig.V6.IP = fmt.Sprintf("2001:0db8:0000:0000:0000:0000:0000:000%d", i+1)
		f.instances = append(f.instances, instance)
	}
	member := contabo.PrivateNetworkMember{InstanceID: 100}
	member.PrivateIPConfig.V4 = append(member.PrivateIPConfig.V4, struct {
		IP string `json:"ip"`
	}{IP: "10.0.0.2"})
	f.networks = []contabo.PrivateNetwork{{PrivateNetworkID: 1, Instances: []contabo.PrivateNetworkMember{member}}}
	return f
}

func apiErr(status int, code string) error {
	return &contabo.APIError{Operation: "fake", StatusCode: status, Code: code, Message: code}
}

func (f *fakeAPI) ListInstances(context.Context) ([]contabo.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.instances), nil
}

func (f *fakeAPI) GetInstance(_ context.Context, id int64) (contabo.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.instances {
		if int64(i.InstanceID) == id {
			return i, nil
		}
	}
	return contabo.Instance{}, apiErr(http.StatusNotFound, "")
}

func (f *fakeAPI) ListPrivateNetworks(context.Context) ([]contabo.PrivateNetwork, error) {
	return f.networks, nil
}

func (f *fakeAPI) ListLoadBalancers(context.Context) ([]contabo.LoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []contabo.LoadBalancer
	for _, lb := range f.lbs {
		copy := *lb
		copy.SubscriptionID = "" // the list does not always carry it
		out = append(out, copy)
	}
	slices.SortFunc(out, func(a, b contabo.LoadBalancer) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out, nil
}

func (f *fakeAPI) GetLoadBalancer(_ context.Context, id string) (contabo.LoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lb, ok := f.lbs[id]
	if !ok {
		return contabo.LoadBalancer{}, apiErr(http.StatusNotFound, contabo.CodeNotFound)
	}
	return *lb, nil
}

func (f *fakeAPI) checkServers(servers []contabo.LoadBalancerServer) error {
	for _, s := range servers {
		owned := false
		for _, i := range f.instances {
			owned = owned || i.IPConfig.V4.IP == s.IP
		}
		if !owned {
			return apiErr(http.StatusUnprocessableEntity, contabo.CodeServerNotOwned)
		}
	}
	return nil
}

func (f *fakeAPI) CreateLoadBalancer(_ context.Context, cfg contabo.LoadBalancerConfig) (contabo.LoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cfg.AcceptedConditions == nil || !cfg.AcceptedConditions.NoSLA || !cfg.AcceptedConditions.Terms {
		return contabo.LoadBalancer{}, apiErr(http.StatusUnprocessableEntity, contabo.CodeConditionsNotAccept)
	}
	if err := f.checkServers(cfg.Servers); err != nil {
		return contabo.LoadBalancer{}, err
	}
	for _, lb := range f.lbs {
		if lb.Region == cfg.Region {
			return contabo.LoadBalancer{}, apiErr(http.StatusConflict, contabo.CodeLimitReached)
		}
	}
	f.nextID++
	f.creates++
	f.lastCreate = cfg
	lb := &contabo.LoadBalancer{
		TenantID: "INT", ID: fmt.Sprintf("lb-%d", f.nextID), Region: cfg.Region,
		IPv4: fmt.Sprintf("198.51.100.%d", f.nextID), Status: contabo.StatusPending,
		SubscriptionID: fmt.Sprintf("addon-%d", f.nextID),
	}
	apply(lb, cfg)
	f.lbs[lb.ID] = lb
	return *lb, nil
}

func apply(lb *contabo.LoadBalancer, cfg contabo.LoadBalancerConfig) {
	lb.Name, lb.Protocol, lb.Port, lb.Algorithm = cfg.Name, cfg.Protocol, cfg.Port, cfg.Algorithm
	lb.Hostnames = slices.Clone(cfg.Hostnames)
	lb.RedirectHTTPToHTTPS = cfg.RedirectHTTPToHTTPS
	lb.Servers = slices.Clone(cfg.Servers)
	sortServers(lb.Servers)
}

func (f *fakeAPI) UpdateLoadBalancer(_ context.Context, id string, cfg contabo.LoadBalancerConfig) (contabo.LoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lb, ok := f.lbs[id]
	if !ok {
		return contabo.LoadBalancer{}, apiErr(http.StatusNotFound, contabo.CodeNotFound)
	}
	if f.conflictOnce {
		f.conflictOnce = false
		lb.Revision++
	}
	if cfg.Revision != lb.Revision {
		return contabo.LoadBalancer{}, apiErr(http.StatusConflict, contabo.CodeChangedByOthers)
	}
	if cfg.Region != "" || cfg.AcceptedConditions != nil {
		return contabo.LoadBalancer{}, apiErr(http.StatusBadRequest, "LB_BAD_REQUEST")
	}
	if err := f.checkServers(cfg.Servers); err != nil {
		return contabo.LoadBalancer{}, err
	}
	f.updates++
	apply(lb, cfg)
	lb.Revision++
	return *lb, nil
}

func (f *fakeAPI) CancelSubscription(_ context.Context, tenantID, subscriptionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, lb := range f.lbs {
		if lb.TenantID == tenantID && lb.SubscriptionID == subscriptionID {
			date := "2027-01-15"
			lb.CancelDate = &date
			f.cancels++
			return date, nil
		}
	}
	return "", apiErr(http.StatusNotFound, "")
}

func (f *fakeAPI) RevokeCancellation(_ context.Context, tenantID, subscriptionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, lb := range f.lbs {
		if lb.TenantID == tenantID && lb.SubscriptionID == subscriptionID {
			lb.CancelDate = nil
			f.revokes++
			return nil
		}
	}
	return apiErr(http.StatusNotFound, "")
}

func (f *fakeAPI) add(lb contabo.LoadBalancer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copy := lb
	f.lbs[lb.ID] = &copy
}

func (f *fakeAPI) get(id string) contabo.LoadBalancer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.lbs[id]
}

// testNode returns a ready node with a public address.
func testNode(name, ip string, labels map[string]string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: v1.NodeStatus{
			Addresses:  []v1.NodeAddress{{Type: v1.NodeExternalIP, Address: ip}},
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
		},
	}
}

// testService returns a Service of type LoadBalancer with 1 port.
func testService(annotations map[string]string) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "gateway", Annotations: annotations},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Name: "https", Port: 443, NodePort: 30443, Protocol: v1.ProtocolTCP}},
		},
	}
}
