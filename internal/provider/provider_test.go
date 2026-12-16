package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

const cluster = "prod"

func newTestCloud(api *fakeAPI, accept bool) *Cloud {
	return New(Config{AcceptLabsConditions: accept, Region: "EU", CacheTTL: time.Minute}, api)
}

func TestDefaultLoadBalancerName(t *testing.T) {
	svc := testService(nil)
	if got := defaultLoadBalancerName(cluster, svc); got != "k8s-prod-web-gateway" {
		t.Fatalf("name = %q", got)
	}
	svc.Name = strings.Repeat("a", 80)
	got := defaultLoadBalancerName(cluster, svc)
	if len(got) > 64 || !validName.MatchString(got) {
		t.Fatalf("long name %q is not valid", got)
	}
	if got == defaultLoadBalancerName("other", svc) {
		t.Fatal("2 clusters got the same long name")
	}
}

func TestParseServiceSettings(t *testing.T) {
	cases := map[string]struct {
		annotations map[string]string
		mutate      func(*v1.Service)
		err         string
	}{
		"defaults":           {},
		"bad protocol":       {annotations: map[string]string{AnnotationProtocol: "udp"}, err: "is not HTTP"},
		"https no hostnames": {annotations: map[string]string{AnnotationProtocol: "HTTPS"}, err: "needs at least 1 host name"},
		"tcp hostnames":      {annotations: map[string]string{AnnotationHostnames: "a.example.com"}, err: "only the protocols HTTPS and TLS"},
		"wildcard":           {annotations: map[string]string{AnnotationProtocol: "TLS", AnnotationHostnames: "*.example.com"}, err: "not a valid host name"},
		"redirect tls":       {annotations: map[string]string{AnnotationProtocol: "TLS", AnnotationRedirectHTTPToHTTPS: "true"}, err: "only the protocol HTTPS"},
		"bad algorithm":      {annotations: map[string]string{AnnotationAlgorithm: "sticky"}, err: "round_robin or least_conn"},
		"bad name":           {annotations: map[string]string{AnnotationName: "a.b"}, err: "letters, digits"},
		"two ports": {mutate: func(s *v1.Service) {
			s.Spec.Ports = append(s.Spec.Ports, v1.ServicePort{Name: "http", Port: 80, NodePort: 30080})
		}, err: "only 1 port"},
		"two ports selected": {annotations: map[string]string{AnnotationServicePort: "http"}, mutate: func(s *v1.Service) {
			s.Spec.Ports = append(s.Spec.Ports, v1.ServicePort{Name: "http", Port: 80, NodePort: 30080})
		}},
		"udp":           {mutate: func(s *v1.Service) { s.Spec.Ports[0].Protocol = v1.ProtocolUDP }, err: "only TCP"},
		"reserved port": {mutate: func(s *v1.Service) { s.Spec.Ports[0].Port = 19001 }, err: "19000 to 19003"},
		"no node port":  {mutate: func(s *v1.Service) { s.Spec.Ports[0].NodePort = 0 }, err: "has no node port"},
		"bad backend":   {annotations: map[string]string{AnnotationBackendPort: "x"}, err: "node-port, target-port"},
		"bad selector":  {annotations: map[string]string{AnnotationNodeSelector: "a in ("}, err: AnnotationNodeSelector},
		"https ok": {annotations: map[string]string{
			AnnotationProtocol: "https", AnnotationHostnames: "B.example.com, a.example.com,a.example.com", AnnotationRedirectHTTPToHTTPS: "true",
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc := testService(tc.annotations)
			if tc.mutate != nil {
				tc.mutate(svc)
			}
			s, err := parseServiceSettings(cluster, svc)
			if tc.err == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error = %v, want %q", err, tc.err)
			}
			if name == "https ok" && strings.Join(s.hostnames, ",") != "a.example.com,b.example.com" {
				t.Fatalf("hostnames = %v", s.hostnames)
			}
			if name == "two ports selected" && s.backendPort != 30080 {
				t.Fatalf("backend port = %d", s.backendPort)
			}
		})
	}
}

func TestInstanceMetadata(t *testing.T) {
	api := newFakeAPI()
	inst := newTestCloud(api, false).instances
	ctx := context.Background()

	byAddress := testNode("cp-1", "10.0.0.2", nil)
	byAddress.Status.Addresses[0].Type = v1.NodeInternalIP
	md, err := inst.InstanceMetadata(ctx, byAddress)
	if err != nil {
		t.Fatal(err)
	}
	if md.ProviderID != "contabo://100" || md.Zone != "european-union-2" || md.Region != "EU" || md.InstanceType != "V92" {
		t.Fatalf("metadata = %+v", md)
	}
	want := []v1.NodeAddress{
		{Type: v1.NodeHostName, Address: "cp-1"},
		{Type: v1.NodeInternalIP, Address: "10.0.0.2"},
		{Type: v1.NodeExternalIP, Address: "203.0.113.10"},
		{Type: v1.NodeExternalIP, Address: "2001:db8::1"},
	}
	if len(md.NodeAddresses) != len(want) {
		t.Fatalf("addresses = %v", md.NodeAddresses)
	}
	for i := range want {
		if md.NodeAddresses[i] != want[i] {
			t.Fatalf("addresses = %v", md.NodeAddresses)
		}
	}

	byName := testNode("node-1", "192.0.2.1", nil)
	if md, err = inst.InstanceMetadata(ctx, byName); err != nil || md.ProviderID != "contabo://101" {
		t.Fatalf("by name: %+v %v", md, err)
	}
	// Without a private network, the public address is also internal.
	if md.NodeAddresses[1] != (v1.NodeAddress{Type: v1.NodeInternalIP, Address: "203.0.113.11"}) {
		t.Fatalf("addresses = %v", md.NodeAddresses)
	}

	byID := testNode("x", "192.0.2.1", nil)
	byID.Spec.ProviderID = "contabo://102"
	if md, err = inst.InstanceMetadata(ctx, byID); err != nil || md.ProviderID != "contabo://102" {
		t.Fatalf("by provider ID: %+v %v", md, err)
	}

	if _, err := inst.InstanceMetadata(ctx, testNode("unknown", "192.0.2.9", nil)); err == nil {
		t.Fatal("an unknown node got metadata")
	}
}

func TestInstanceExists(t *testing.T) {
	api := newFakeAPI()
	inst := newTestCloud(api, false).instances
	ctx := context.Background()
	for providerID, want := range map[string]bool{
		"contabo://100": true,
		"contabo://999": false,
		"talos://x":     true, // another provider: never delete the node
		"":              true,
	} {
		node := testNode("n", "192.0.2.1", nil)
		node.Spec.ProviderID = providerID
		got, err := inst.InstanceExists(ctx, node)
		if err != nil || got != want {
			t.Errorf("%q: exists = %v, %v; want %v", providerID, got, err, want)
		}
	}
	api.instances[0].Status = "stopped"
	node := testNode("n", "192.0.2.1", nil)
	node.Spec.ProviderID = "contabo://100"
	if down, err := inst.InstanceShutdown(ctx, node); err != nil || !down {
		t.Fatalf("shutdown = %v, %v", down, err)
	}
}

func nodes() []*v1.Node {
	return []*v1.Node{
		testNode("w-b", "203.0.113.12", map[string]string{"role": "ingress"}),
		testNode("w-a", "203.0.113.11", map[string]string{"role": "ingress"}),
		testNode("cp-1", "203.0.113.10", nil),
	}
}

func TestEnsureLifecycle(t *testing.T) {
	ctx := context.Background()
	api := newFakeAPI()
	svc := testService(map[string]string{AnnotationProtocol: "TLS", AnnotationNodeSelector: "role=ingress"})

	if _, err := newTestCloud(api, false).loadBalancers.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err == nil || !strings.Contains(err.Error(), "CONTABO_ACCEPT_LABS_CONDITIONS") {
		t.Fatalf("create without acceptance: %v", err)
	}

	lbs := newTestCloud(api, true).loadBalancers
	status, err := lbs.EnsureLoadBalancer(ctx, cluster, svc, nodes())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "198.51.100.1" || *status.Ingress[0].IPMode != v1.LoadBalancerIPModeProxy {
		t.Fatalf("status = %+v", status)
	}
	if api.lastCreate.Region != "EU" || api.lastCreate.Name != "k8s-prod-web-gateway" || api.lastCreate.Port != 443 || api.lastCreate.Protocol != "TLS" {
		t.Fatalf("create = %+v", api.lastCreate)
	}
	lb := api.get("lb-1")
	if len(lb.Servers) != 2 || lb.Servers[0] != (contabo.LoadBalancerServer{IP: "203.0.113.11", Port: 30443}) {
		t.Fatalf("servers = %+v", lb.Servers)
	}

	// The same input sends no update.
	if _, err := lbs.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err != nil || api.updates != 0 {
		t.Fatalf("second ensure: updates = %d, %v", api.updates, err)
	}

	// A node goes away: 1 update with the revision.
	if err := lbs.UpdateLoadBalancer(ctx, cluster, svc, nodes()[:1]); err != nil || api.updates != 1 {
		t.Fatalf("update: updates = %d, %v", api.updates, err)
	}
	if lb := api.get("lb-1"); len(lb.Servers) != 1 || lb.Revision != 1 {
		t.Fatalf("after update: %+v", lb)
	}

	// Someone else changed the load balancer: read again and retry.
	api.conflictOnce = true
	if err := lbs.UpdateLoadBalancer(ctx, cluster, svc, nodes()); err != nil || api.updates != 2 {
		t.Fatalf("conflict retry: updates = %d, %v", api.updates, err)
	}

	// The limit of 1 load balancer gives a hint.
	other := testService(map[string]string{AnnotationName: "other"})
	if _, err := lbs.EnsureLoadBalancer(ctx, cluster, other, nodes()); err == nil || !strings.Contains(err.Error(), AnnotationID) {
		t.Fatalf("limit: %v", err)
	}

	// Delete: the servers go, then the subscription is canceled.
	if err := lbs.EnsureLoadBalancerDeleted(ctx, cluster, svc); err != nil {
		t.Fatal(err)
	}
	if lb := api.get("lb-1"); len(lb.Servers) != 0 || !lb.Canceled() || api.cancels != 1 {
		t.Fatalf("after delete: %+v, cancels = %d", lb, api.cancels)
	}
	// A second delete does nothing more.
	if err := lbs.EnsureLoadBalancerDeleted(ctx, cluster, svc); err != nil || api.cancels != 1 {
		t.Fatalf("second delete: cancels = %d, %v", api.cancels, err)
	}

	// The Service comes back: the cancellation is revoked.
	if _, err := lbs.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err != nil {
		t.Fatal(err)
	}
	if lb := api.get("lb-1"); lb.Canceled() || api.revokes != 1 || len(lb.Servers) != 2 || api.creates != 1 {
		t.Fatalf("after re-create: %+v, revokes = %d, creates = %d", lb, api.revokes, api.creates)
	}
}

func TestAdoptedLoadBalancer(t *testing.T) {
	ctx := context.Background()
	api := newFakeAPI()
	api.add(contabo.LoadBalancer{
		TenantID: "INT", ID: "existing", Name: "codejourney", Region: "EU", IPv4: "161.97.184.240",
		Protocol: "TLS", Port: 443, Algorithm: AlgorithmRoundRobin, Status: contabo.StatusActive,
		SubscriptionID: "addon-1", Revision: 7,
	})
	lbs := newTestCloud(api, false).loadBalancers
	svc := testService(map[string]string{
		AnnotationID: "existing", AnnotationName: "codejourney", AnnotationProtocol: "TLS",
		AnnotationBackendPort: "443", AnnotationCancelOnDelete: "true",
	})
	status, err := lbs.EnsureLoadBalancer(ctx, cluster, svc, nodes())
	if err != nil {
		t.Fatal(err)
	}
	if status.Ingress[0].IP != "161.97.184.240" || api.creates != 0 {
		t.Fatalf("status = %+v, creates = %d", status, api.creates)
	}
	if lb := api.get("existing"); len(lb.Servers) != 3 || lb.Servers[0].Port != 443 || lb.Revision != 8 {
		t.Fatalf("adopted: %+v", lb)
	}
	if err := lbs.EnsureLoadBalancerDeleted(ctx, cluster, svc); err != nil {
		t.Fatal(err)
	}
	if lb := api.get("existing"); len(lb.Servers) != 0 || lb.Canceled() || api.cancels != 0 {
		t.Fatalf("an adopted load balancer was canceled: %+v", lb)
	}

	missing := testService(map[string]string{AnnotationID: "gone"})
	if err := lbs.EnsureLoadBalancerDeleted(ctx, cluster, missing); err != nil {
		t.Fatalf("delete of a missing adopted load balancer: %v", err)
	}
	if _, err := lbs.EnsureLoadBalancer(ctx, cluster, missing, nodes()); err == nil {
		t.Fatal("ensure of a missing adopted load balancer worked")
	}
}

func endpointSlice(svc *v1.Service, port int32, nodes ...string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svc.Namespace, Name: svc.Name + "-abc",
			Labels: map[string]string{discoveryv1.LabelServiceName: svc.Name},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To(svc.Spec.Ports[0].Name), Port: ptr.To(port)}},
	}
	for i, n := range nodes {
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
			Addresses:  []string{"10.244.0." + string(rune('1'+i))},
			NodeName:   ptr.To(n),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		})
	}
	slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
		Addresses: []string{"10.244.0.9"}, NodeName: ptr.To("cp-1"),
		Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)},
	})
	return slice
}

func TestTargetPortUsesEndpointNodes(t *testing.T) {
	ctx := context.Background()
	api := newFakeAPI()
	cloud := newTestCloud(api, true)
	svc := testService(map[string]string{AnnotationBackendPort: "target-port"})
	svc.Spec.Ports[0].TargetPort = intstr.FromString("https")

	client := fake.NewClientset(endpointSlice(svc, 8443, "w-b"))
	factory := informers.NewSharedInformerFactory(client, 0)
	cloud.loadBalancers.endpointSlices = factory.Discovery().V1().EndpointSlices().Lister()

	if _, err := cloud.loadBalancers.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err == nil {
		t.Fatal("ensure worked before the cache was ready")
	}
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	cloud.loadBalancers.endpointsReady.Store(true)

	if _, err := cloud.loadBalancers.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err != nil {
		t.Fatal(err)
	}
	lb := api.get("lb-1")
	if len(lb.Servers) != 1 || lb.Servers[0] != (contabo.LoadBalancerServer{IP: "203.0.113.12", Port: 8443}) {
		t.Fatalf("servers = %+v", lb.Servers)
	}
}

func TestLocalTrafficPolicyUsesEndpointNodes(t *testing.T) {
	ctx := context.Background()
	api := newFakeAPI()
	cloud := newTestCloud(api, true)
	svc := testService(nil)
	svc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyLocal
	client := fake.NewClientset(endpointSlice(svc, 8443, "w-a"))
	factory := informers.NewSharedInformerFactory(client, 0)
	cloud.loadBalancers.endpointSlices = factory.Discovery().V1().EndpointSlices().Lister()
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	cloud.loadBalancers.endpointsReady.Store(true)

	if _, err := cloud.loadBalancers.EnsureLoadBalancer(ctx, cluster, svc, nodes()); err != nil {
		t.Fatal(err)
	}
	lb := api.get("lb-1")
	if len(lb.Servers) != 1 || lb.Servers[0] != (contabo.LoadBalancerServer{IP: "203.0.113.11", Port: 30443}) {
		t.Fatalf("servers = %+v", lb.Servers)
	}
}
