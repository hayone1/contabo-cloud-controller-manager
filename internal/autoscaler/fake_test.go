package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testFirewall = "fw-codejourney"
	testNetwork  = 62739
	cancelDay    = "2027-01-24"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeAPI has the behavior of the live Contabo API that the probes of
// 2026-12-25 showed.
type fakeAPI struct {
	mu        sync.Mutex
	clock     *clock
	instances map[int64]*contabo.Instance
	tags      map[string]map[int64]bool
	networks  map[int64][]int64
	firewalls map[string][]int64
	nextID    int64
	calls     []string // every call that changes something
	orders    []contabo.InstanceOrder

	createErr   error // the next order returns this error
	createLost  bool  // with createErr: Contabo still made the server
	revokeErr   error
	revokeLag   int   // the first calls have no effect yet
	tagErr      error // the next new tag returns this error
	reinstalled func(*contabo.Instance)
	missing     map[int64]bool // GetInstance does not find these
	hidden      map[int64]bool // ListInstances does not show these
	paidThrough string
}

func newFakeAPI(c *clock) *fakeAPI {
	return &fakeAPI{
		clock: c, instances: map[int64]*contabo.Instance{}, tags: map[string]map[int64]bool{}, nextID: 900,
		networks: map[int64][]int64{testNetwork: nil, 59209: nil}, firewalls: map[string][]int64{testFirewall: nil, "fw-other": nil},
		paidThrough: "2027-01-24T11:00:00.000Z",
	}
}

func (f *fakeAPI) addServer(id int64, tags ...string) *contabo.Instance {
	i := &contabo.Instance{TenantID: "INT", InstanceID: contabo.Number(id), Region: "EU", ProductID: "V154", Status: "running", CreatedDate: "2026-11-01T00:00:00.000Z"}
	i.IPConfig.V4.IP, i.IPConfig.V4.Gateway, i.IPConfig.V4.NetmaskCIDR = fmt.Sprintf("203.0.113.%d", id%250), "203.0.113.254", 17
	f.instances[id] = i
	for _, t := range tags {
		if f.tags[t] == nil {
			f.tags[t] = map[int64]bool{}
		}
		f.tags[t][id] = true
	}
	return i
}

func apiErr(code int) error { return &contabo.APIError{Operation: "fake", StatusCode: code} }

func (f *fakeAPI) change(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeAPI) hasTag(id int64, tag string) bool { return f.tags[tag][id] }

func (f *fakeAPI) called(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeAPI) ListInstances(context.Context) ([]contabo.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []contabo.Instance
	for id, i := range f.instances {
		if !f.hidden[id] {
			out = append(out, *i)
		}
	}
	return out, nil
}

func (f *fakeAPI) get(id int64) (*contabo.Instance, error) {
	if i, ok := f.instances[id]; ok {
		return i, nil
	}
	return nil, apiErr(http.StatusNotFound)
}

func (f *fakeAPI) GetInstance(_ context.Context, id int64) (contabo.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.get(id)
	if f.missing[id] {
		err = apiErr(http.StatusNotFound)
	}
	if err != nil {
		return contabo.Instance{}, err
	}
	return *i, nil
}

func (f *fakeAPI) CreateInstance(_ context.Context, o contabo.InstanceOrder) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("create %s", o.ProductID)
	f.orders = append(f.orders, o)
	if err := f.createErr; err != nil {
		f.createErr = nil
		if !f.createLost {
			return 0, err
		}
		f.nextID++
		f.addServer(f.nextID).DisplayName = o.DisplayName
		return 0, err
	}
	f.nextID++
	i := f.addServer(f.nextID)
	i.DisplayName, i.ProductID, i.CreatedDate = o.DisplayName, o.ProductID, f.clock.now().Format(time.RFC3339)
	return f.nextID, nil
}

func (f *fakeAPI) SetDisplayName(_ context.Context, id int64, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("name %d %s", id, name)
	i, err := f.get(id)
	if err == nil {
		i.DisplayName = name
	}
	return err
}

func (f *fakeAPI) ReinstallInstance(_ context.Context, id int64, _, userData string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("reinstall %d talos=%t", id, userData != "")
	i, err := f.get(id)
	if err == nil {
		i.Status = "running"
		if f.reinstalled != nil {
			f.reinstalled(i)
		}
	}
	return err
}

func (f *fakeAPI) CancelInstance(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("cancel %d", id)
	day := cancelDay
	f.instances[id].CancelDate = &day
	return nil
}

func (f *fakeAPI) RevokeServerCancellation(_ context.Context, tenant string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("revoke %s %d", tenant, id)
	if f.revokeErr != nil {
		return f.revokeErr
	}
	if f.revokeLag > 0 {
		f.revokeLag--
		return nil
	}
	f.instances[id].CancelDate = nil
	return nil
}

func (f *fakeAPI) GetServerSubscription(context.Context, string, int64) (contabo.ServerSubscription, error) {
	return contabo.ServerSubscription{ChargedThroughDate: f.paidThrough}, nil
}

func (f *fakeAPI) tagNames() []string {
	var names []string
	for n := range f.tags {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func (f *fakeAPI) ListTags(context.Context) ([]contabo.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []contabo.Tag
	for _, n := range f.tagNames() {
		out = append(out, contabo.Tag{TagID: tagNumber(n), Name: n})
	}
	return out, nil
}

// tagNumber gives a name a stable id.
func tagNumber(name string) contabo.Number {
	n := contabo.Number(7)
	for _, c := range name {
		n = (n*31 + contabo.Number(c)) % 1000003
	}
	return n
}

func (f *fakeAPI) tagName(id int64) string {
	for n := range f.tags {
		if int64(tagNumber(n)) == id {
			return n
		}
	}
	return ""
}

func (f *fakeAPI) CreateTag(_ context.Context, name, _ string) (contabo.Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tags[name] != nil {
		return contabo.Tag{}, apiErr(http.StatusConflict)
	}
	f.tags[name] = map[int64]bool{}
	return contabo.Tag{TagID: tagNumber(name), Name: name}, nil
}

func (f *fakeAPI) ListTagInstances(_ context.Context, tag int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for id := range f.tags[f.tagName(tag)] {
		out = append(out, id)
	}
	return out, nil
}

func (f *fakeAPI) AssignTag(_ context.Context, tag, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.tagErr; err != nil {
		f.tagErr = nil
		return err
	}
	f.change("tag %d +%s", id, f.tagName(tag))
	f.tags[f.tagName(tag)][id] = true
	return nil
}

func (f *fakeAPI) UnassignTag(_ context.Context, tag, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("tag %d -%s", id, f.tagName(tag))
	delete(f.tags[f.tagName(tag)], id)
	return nil
}

func (f *fakeAPI) ListPrivateNetworks(context.Context) ([]contabo.PrivateNetwork, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []contabo.PrivateNetwork
	for id, members := range f.networks {
		n := contabo.PrivateNetwork{PrivateNetworkID: contabo.Number(id), CIDR: "10.0.4.0/22"}
		for _, m := range members {
			member := contabo.PrivateNetworkMember{InstanceID: contabo.Number(m)}
			member.PrivateIPConfig.V4 = append(member.PrivateIPConfig.V4, struct {
				IP string `json:"ip"`
			}{IP: fmt.Sprintf("10.0.4.%d", m%250)})
			n.Instances = append(n.Instances, member)
		}
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeAPI) AssignPrivateNetwork(_ context.Context, network, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("network %d +%d", id, network)
	f.networks[network] = append(f.networks[network], id)
	return nil
}

func (f *fakeAPI) UnassignPrivateNetwork(_ context.Context, network, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("network %d -%d", id, network)
	// In a live test, Contabo started a stopped server here.
	if i, ok := f.instances[id]; ok && slices.Contains(f.networks[network], id) {
		i.Status = "running"
	}
	f.networks[network] = slices.DeleteFunc(f.networks[network], func(m int64) bool { return m == id })
	return nil
}

func (f *fakeAPI) ListFirewalls(context.Context) ([]contabo.Firewall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []contabo.Firewall
	for id, members := range f.firewalls {
		fw := contabo.Firewall{FirewallID: id, Status: "active"}
		for _, m := range members {
			fw.InstanceStatus = append(fw.InstanceStatus, struct {
				InstanceID   contabo.Number `json:"instanceId"`
				Status       string         `json:"status"`
				ErrorMessage *string        `json:"errorMessage"`
			}{InstanceID: contabo.Number(m), Status: "ok"})
		}
		out = append(out, fw)
	}
	return out, nil
}

func (f *fakeAPI) AssignFirewall(_ context.Context, firewall string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("firewall %d +%s", id, firewall)
	f.firewalls[firewall] = append(f.firewalls[firewall], id)
	return nil
}

func (f *fakeAPI) UnassignFirewall(_ context.Context, firewall string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change("firewall %d -%s", id, firewall)
	f.firewalls[firewall] = slices.DeleteFunc(f.firewalls[firewall], func(m int64) bool { return m == id })
	return nil
}

// fakeTalos starts at once and can join the node.
type fakeTalos struct {
	api      *fakeAPI
	kube     client.Client
	broken   bool // never reaches maintenance mode
	resetErr error
	applyErr error // the configuration arrives, but the answer is lost
	applied  map[string][]byte
}

func (t *fakeTalos) Schematic(context.Context, []byte) (string, error) { return "schematic1", nil }
func (t *fakeTalos) InMaintenance(context.Context, string) bool        { return !t.broken }
func (t *fakeTalos) CanReset() bool                                    { return true }

func (t *fakeTalos) Apply(ctx context.Context, address string, config []byte) error {
	t.applied[address] = config
	name, id := "", ""
	for _, line := range strings.Split(string(config), "\n") {
		if v, ok := strings.CutPrefix(line, "hostname: "); ok {
			name = v
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "providerID: "); ok {
			id = v
		}
	}
	if t.applyErr != nil {
		t.broken = true // Talos left the maintenance mode
	}
	return errors.Join(t.applyErr, t.kube.Create(ctx, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Time{Time: t.api.clock.now().Add(time.Minute)}, Labels: map[string]string{LabelNodeGroup: "v154-eu"}},
		Spec:       corev1.NodeSpec{ProviderID: id},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}))
}

func (t *fakeTalos) Reset(_ context.Context, address string) error {
	t.api.mu.Lock()
	defer t.api.mu.Unlock()
	t.api.change("reset %s", address)
	if t.resetErr != nil {
		return t.resetErr
	}
	for _, i := range t.api.instances {
		if i.IPConfig.V4.IP == address {
			i.Status = "stopped"
		}
	}
	return nil
}

type env struct {
	t     *testing.T
	clock *clock
	api   *fakeAPI
	kube  client.Client
	talos *fakeTalos
	r     *Reconciler
	s     *Server
	uid   int
}

func testConfig(cluster string) *Config {
	cfg, err := ParseConfig([]byte(`
cluster: ` + cluster + `
privateNetworkId: 62739
firewallId: ` + testFirewall + `
nodeGroups:
  - name: v154-eu
    productId: V154
    maxSize: 3
    capacity: { cpu: "6", memory: 12Gi, ephemeral-storage: 200Gi }
    reserved: { cpu: 50m, memory: 512Mi }
    labels: { example.com/tier: burst }
    taints: [{ key: burst, value: "true", effect: NoSchedule }]
pool: { maxServers: 3 }
install: { talosVersion: v1.14.5 }
`))
	if err != nil {
		panic(err)
	}
	return cfg
}

func newEnv(t *testing.T, cluster string, c *clock, api *fakeAPI) *env {
	t.Helper()
	if c == nil {
		c = &clock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
		api = newFakeAPI(c)
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.ContaboMachine{}).Build()
	talos := &fakeTalos{api: api, kube: kube, applied: map[string][]byte{}}
	cfg := testConfig(cluster)
	return &env{
		t: t, clock: c, api: api, kube: kube, talos: talos,
		r: &Reconciler{
			Client: kube, Reader: kube, API: api, Talos: talos, Config: cfg, BaseConfig: []byte(workerYAML),
			Namespace: "kube-system", Events: events.NewFakeRecorder(1000), Now: c.now,
		},
		s: &Server{Client: kube, Reader: kube, Config: cfg, Namespace: "kube-system"},
	}
}

func (e *env) machine() *v1alpha1.ContaboMachine {
	e.t.Helper()
	e.uid++
	m := &v1alpha1.ContaboMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("m%d", e.uid), Namespace: "kube-system", UID: types.UID(fmt.Sprintf("uid-%d", e.uid)), Finalizers: []string{finalizer},
		},
		Spec: v1alpha1.ContaboMachineSpec{NodeGroup: "v154-eu"},
	}
	if err := e.kube.Create(e.t.Context(), m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// once runs one reconcile and returns the machine, or nil when the machine is gone.
func (e *env) once(name string) (*v1alpha1.ContaboMachine, error) {
	e.t.Helper()
	key := types.NamespacedName{Namespace: "kube-system", Name: name}
	result, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: key})
	e.clock.add(max(result.RequeueAfter, time.Second))
	m := &v1alpha1.ContaboMachine{}
	if getErr := e.kube.Get(e.t.Context(), key, m); getErr != nil {
		return nil, err
	}
	return m, err
}

// until reconciles until the machine reaches the phase, or is gone for "gone".
func (e *env) until(name string, phase v1alpha1.Phase) *v1alpha1.ContaboMachine {
	e.t.Helper()
	var m *v1alpha1.ContaboMachine
	var err error
	for range 800 {
		m, err = e.once(name)
		if m == nil {
			if phase == "gone" {
				return nil
			}
			e.t.Fatalf("machine %s is gone, want phase %s", name, phase)
		}
		if m.Status.Phase == phase && err == nil {
			return m
		}
	}
	e.t.Fatalf("machine %s has phase %q, want %q (error %v, message %q)\ncalls: %s", name, m.Status.Phase, phase, err, m.Status.Message, strings.Join(e.api.calls, "; "))
	return nil
}

func (e *env) delete(name string) {
	e.t.Helper()
	m := &v1alpha1.ContaboMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"}}
	if err := e.kube.Delete(e.t.Context(), m); err != nil {
		e.t.Fatal(err)
	}
}

func quantity(s string) resource.Quantity { return resource.MustParse(s) }

// workerYAML is a worker configuration with the documents that the
// Terraform module writes. The certificate and the tokens are not real.
const workerYAML = `version: v1alpha1
debug: false
persist: true
machine:
  type: worker
  token: aaaaaa.bbbbbbbbbbbbbbbb
  ca:
    crt: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCmZha2UKLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
    key: ""
  certSANs: []
cluster:
  id: fake
  secret: fake
  controlPlane:
    endpoint: https://10.0.4.3:6443
  clusterName: codejourney
  token: cccccc.dddddddddddddddd
---
apiVersion: v1alpha1
kind: HostnameConfig
auto: stable
---
apiVersion: v1alpha1
kind: KubeNodeConfig
nodeIP:
  validSubnets:
    - 10.0.4.0/22
labels:
  nodepool: cas
---
apiVersion: v1alpha1
kind: KubeletConfig
image: ghcr.io/siderolabs/kubelet:v1.36.6
config:
  serverTLSBootstrap: true
`
