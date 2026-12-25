package autoscaler

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/autoscaler/protos"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestReuseAndRelease(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(100)                                                            // a Terraform server without tags
	e.api.addServer(101, tagPool, tagClusterPrefix+"other")                         // a member of another cluster
	e.api.addServer(102, tagPool, tagFree, tagQuarantine)                           // broken
	e.api.addServer(103, tagPool, tagFree).ProductID = "V155"                       // wrong product
	e.api.addServer(104, tagPool, tagFree).Status = "stopped"                       // the right one
	e.api.networks[59209], e.api.firewalls["fw-other"] = []int64{104}, []int64{104} // left over

	m := e.until(e.machine().Name, v1alpha1.PhaseReady)
	if m.Status.InstanceID != 104 || m.Status.NodeName != "cas-codejourney-104" {
		t.Fatalf("status = %+v", m.Status)
	}
	if e.api.hasTag(104, tagFree) || !e.api.hasTag(104, "cas-cluster-codejourney") {
		t.Error("a member needs the cluster tag and must not have cas-free")
	}
	if len(e.api.networks[59209]) != 0 || !slices.Equal(e.api.networks[testNetwork], []int64{104}) || !slices.Equal(e.api.firewalls[testFirewall], []int64{104}) {
		t.Errorf("networks %v, firewalls %v", e.api.networks, e.api.firewalls)
	}
	firewall, install := slices.Index(e.api.calls, "firewall 104 +"+testFirewall), slices.Index(e.api.calls, "reinstall 104 talos=true")
	if firewall < 0 || install < firewall {
		t.Errorf("the firewall must come before Talos: %v", e.api.calls)
	}

	e.delete(m.Name)
	e.until(m.Name, "gone")
	if !e.api.hasTag(104, tagFree) || e.api.hasTag(104, "cas-cluster-codejourney") || !e.api.hasTag(104, tagCancelled) || !e.api.instances[104].Cancelled() {
		t.Errorf("a released server must be free and cancelled: %v", e.api.tags)
	}
	if cancel, free := slices.Index(e.api.calls, "cancel 104"), slices.Index(e.api.calls, "tag 104 +"+tagFree); cancel < 0 || free < cancel {
		t.Errorf("the cancellation must come before cas-free: %v", e.api.calls)
	}
	if e.api.called("reset") != 1 || e.api.called("reinstall") != 1 {
		t.Errorf("want 1 reset and only the first reinstall: %v", e.api.calls)
	}
	nodes := &corev1.NodeList{}
	if err := e.kube.List(t.Context(), nodes); err != nil || len(nodes.Items) != 0 {
		t.Errorf("nodes left: %v %v", nodes.Items, err)
	}

	// The next scale up takes the cancelled server back.
	again := e.until(e.machine().Name, v1alpha1.PhaseReady)
	if again.Status.InstanceID != 104 || e.api.instances[104].Cancelled() || e.api.hasTag(104, tagCancelled) || e.api.called("revoke INT 104") != 1 {
		t.Errorf("want the server 104 without a cancel date: %+v", again.Status)
	}
	for _, call := range e.api.calls {
		if f := strings.Fields(call); len(f) > 1 && f[0] != "revoke" && f[0] != "reset" && f[1] != "104" {
			t.Errorf("the provider changed another server: %s", call)
		}
	}
}

func TestChoosePrefersUncancelled(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	soon, later := "2026-12-26", cancelDay
	e.api.addServer(1, tagPool, tagFree).CancelDate = &soon
	e.api.addServer(2, tagPool, tagFree).CancelDate = &later
	if m := e.until(e.machine().Name, v1alpha1.PhaseReady); m.Status.InstanceID != 2 {
		t.Errorf("want the server 2 with enough time left, got %d", m.Status.InstanceID)
	}
	e.api.addServer(3, tagPool, tagFree).CancelDate = &later
	e.api.addServer(4, tagPool, tagFree)
	if m := e.until(e.machine().Name, v1alpha1.PhaseReady); m.Status.InstanceID != 4 {
		t.Errorf("want the server 4 without a cancel date, got %d", m.Status.InstanceID)
	}
}

func TestClaimRace(t *testing.T) {
	for range 20 {
		a := newEnv(t, "alpha", nil, nil)
		b := newEnv(t, "beta", a.clock, a.api)
		a.api.addServer(1, tagPool, tagFree)
		ma, mb := a.machine().Name, b.machine().Name
		// Both clusters choose the server before either writes its token.
		sa, _ := a.r.pool().servers(t.Context())
		if len(sa) != 1 || !sa[0].free() {
			t.Fatal("the server must be free")
		}
		if _, err := a.once(ma); err != nil {
			t.Fatal(err)
		}
		a.api.instances[1].DisplayName, a.api.tags["cas-cluster-alpha"] = "", map[int64]bool{} // b read before a wrote
		if _, err := b.once(mb); err != nil {
			t.Fatal(err)
		}
		a.api.tags["cas-cluster-alpha"][1] = true // a's tag lands late, b's name was the last write
		winners := 0
		for range 40 {
			pa, _ := a.once(ma)
			pb, _ := b.once(mb)
			winners = 0
			for _, p := range []*v1alpha1.ContaboMachine{pa, pb} {
				if p.Status.InstanceID == 1 && p.Status.Phase != v1alpha1.PhaseClaiming {
					winners++
				}
			}
			if winners > 1 {
				t.Fatal("two clusters own the server")
			}
		}
		if winners != 1 || !a.api.hasTag(1, "cas-cluster-beta") || a.api.hasTag(1, "cas-cluster-alpha") {
			t.Fatalf("want 1 winner, got %d: %v", winners, a.api.tags)
		}
	}
}

func TestTakenServerIsLeftAlone(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	name := e.machine().Name
	e.until(name, v1alpha1.PhasePreparing)
	e.api.instances[1].DisplayName = newToken("other", e.clock.now())
	before := len(e.api.calls)
	m, err := e.once(name)
	if err != nil || m.Status.InstanceID != 0 {
		t.Fatalf("want a fresh start, got %+v %v", m.Status, err)
	}
	if got := e.api.calls[before:]; !slices.Equal(got, []string{"tag 1 -cas-cluster-codejourney"}) {
		t.Errorf("only the own tag may go: %v", got)
	}
}

func TestRenamedMemberKeepsItsServer(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	m := e.until(e.machine().Name, v1alpha1.PhaseReady)
	e.api.instances[1].DisplayName = "my nice server"
	day := cancelDay
	e.api.instances[1].CancelDate = &day // a person also cancelled the server
	if got, err := e.once(m.Name); err != nil || got == nil || got.Status.Phase != v1alpha1.PhaseReady {
		t.Fatalf("%+v %v", got, err)
	}
	if e.api.instances[1].DisplayName != m.Status.ClaimToken || e.api.instances[1].Cancelled() {
		t.Error("the provider must restore the token and revoke the cancellation")
	}
}

func TestOrder(t *testing.T) {
	order := func(t *testing.T) *env {
		e := newEnv(t, "codejourney", nil, nil)
		e.r.Config.Orders.Enabled = true
		return e
	}
	t.Run("off by default", func(t *testing.T) {
		e := newEnv(t, "codejourney", nil, nil)
		m := e.until(e.machine().Name, v1alpha1.PhaseFailed)
		if m.Status.ErrorCode != codeNoServer || e.api.called("create") != 0 {
			t.Errorf("%+v %v", m.Status, e.api.calls)
		}
	})
	t.Run("buys and joins", func(t *testing.T) {
		e := order(t)
		m := e.until(e.machine().Name, v1alpha1.PhaseReady)
		if e.api.called("create") != 1 || !e.api.hasTag(m.Status.InstanceID, tagPool) || !e.api.hasTag(m.Status.InstanceID, "cas-cluster-codejourney") {
			t.Errorf("%v", e.api.calls)
		}
		// The limit of 1 order in 24 hours stops the second order.
		if m := e.until(e.machine().Name, v1alpha1.PhaseFailed); !strings.Contains(m.Status.Message, "maxPerDay") || e.api.called("create") != 1 {
			t.Errorf("%+v", m.Status)
		}
	})
	t.Run("the private networking add-on fits the product family", func(t *testing.T) {
		// Contabo drops an add-on id of the other family without an error.
		for product, addOn := range map[string]int64{"V154": 1477, "V91": 1477, "V8": 1489, "V9": 1489, "V10": 1489, "V11": 1489, "V16": 1489} {
			e := order(t)
			e.r.Config.NodeGroups[0].ProductID = product
			e.until(e.machine().Name, v1alpha1.PhaseReady)
			if len(e.api.orders) != 1 || len(e.api.orders[0].AddOns.AddOnsIDs) != 1 || e.api.orders[0].AddOns.AddOnsIDs[0].ID != addOn {
				t.Errorf("%s needs the add-on %d: %+v", product, addOn, e.api.orders)
			}
		}
	})
	t.Run("pool limit", func(t *testing.T) {
		e := order(t)
		for id := range int64(3) {
			e.api.addServer(id+1, tagPool, "cas-cluster-other")
		}
		if m := e.until(e.machine().Name, v1alpha1.PhaseFailed); !strings.Contains(m.Status.Message, "maxServers") || e.api.called("create") != 0 {
			t.Errorf("%+v", m.Status)
		}
	})
	t.Run("a lost answer never buys twice", func(t *testing.T) {
		e := order(t)
		e.api.createErr, e.api.createLost = errors.New("timeout"), true
		e.until(e.machine().Name, v1alpha1.PhaseReady)
		if e.api.called("create") != 1 {
			t.Errorf("want 1 order: %v", e.api.calls)
		}
	})
	t.Run("a lost answer without a server orders again after the search", func(t *testing.T) {
		e := order(t)
		e.api.createErr = errors.New("timeout")
		start := e.clock.now()
		e.until(e.machine().Name, v1alpha1.PhaseReady)
		if e.api.called("create") != 2 || e.clock.now().Sub(start) < orderSearch {
			t.Errorf("want 2 orders with %s between them: %v", orderSearch, e.api.calls)
		}
	})
	t.Run("refused", func(t *testing.T) {
		e := order(t)
		e.api.createErr = &contabo.APIError{StatusCode: http.StatusPaymentRequired, Message: "no money"}
		name := e.machine().Name
		if m := e.until(name, v1alpha1.PhaseFailed); m.Status.ErrorCode != codeOrderRefused {
			t.Errorf("%+v", m.Status)
		}
		nodes, err := e.s.NodeGroupNodes(t.Context(), &protos.NodeGroupNodesRequest{Id: "v154-eu"})
		if err != nil || nodes.Instances[0].Status.ErrorInfo.InstanceErrorClass != classOutOfResources {
			t.Errorf("%v %v", nodes, err)
		}
	})
	t.Run("release during the search takes the server into the pool", func(t *testing.T) {
		e := order(t)
		e.api.createErr, e.api.createLost = errors.New("timeout"), true
		name := e.machine().Name
		if _, err := e.once(name); err != nil {
			t.Fatal(err)
		}
		e.delete(name)
		e.until(name, "gone")
		if id := e.api.nextID; !e.api.hasTag(id, tagPool) || !e.api.hasTag(id, tagFree) || !e.api.instances[id].Cancelled() || e.api.called(fmt.Sprintf("reinstall %d talos=false", id)) != 1 {
			t.Errorf("the bought server is lost: %v", e.api.calls)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		e := order(t)
		e.r.Config.DryRun = true
		if m := e.until(e.machine().Name, v1alpha1.PhaseFailed); m.Status.ErrorCode != codeDryRun {
			t.Errorf("%+v", m.Status)
		}
		e.api.addServer(1, tagPool, tagFree)
		e.until(e.machine().Name, v1alpha1.PhaseFailed)
		if len(e.api.calls) != 0 {
			t.Errorf("a dry run changed something: %v", e.api.calls)
		}
	})
}

func TestQuarantine(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	e.talos.broken = true
	m := e.until(e.machine().Name, v1alpha1.PhaseFailed)
	if m.Status.ErrorCode != codeInstallFailed || e.api.called("reinstall 1") != maxInstalls || !e.api.hasTag(1, tagQuarantine) {
		t.Fatalf("%+v %v", m.Status, e.api.calls)
	}
	e.delete(m.Name)
	e.until(m.Name, "gone")
	// Talos in maintenance mode must not stay on a server without a firewall.
	wiped := slices.Index(e.api.calls, "reinstall 1 talos=false")
	open := slices.IndexFunc(e.api.calls[max(wiped, 0):], func(c string) bool { return strings.HasPrefix(c, "firewall 1 -") })
	if wiped < 0 || open < 0 {
		t.Errorf("the provider must remove Talos before the server leaves the firewall: %v", e.api.calls)
	}
	if e.api.hasTag(1, tagFree) || len(e.api.tags["cas-cluster-codejourney"]) != 0 || !e.api.hasTag(1, tagQuarantine) {
		t.Errorf("a server in quarantine must not become free: %v", e.api.tags)
	}
}

func TestRevokeFails(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	day := cancelDay
	e.api.addServer(1, tagPool, tagFree).CancelDate = &day
	e.api.revokeErr = apiErr(http.StatusBadRequest)
	m := e.until(e.machine().Name, v1alpha1.PhaseFailed)
	if m.Status.ErrorCode != codeNoServer || !e.api.hasTag(1, tagFree) || e.api.hasTag(1, "cas-cluster-codejourney") || e.api.called("reinstall") != 0 {
		t.Errorf("%+v %v", m.Status, e.api.calls)
	}
}

// In a live test, Contabo still showed the cancel date right after the revoke.
func TestRevokeIsVisibleLater(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	day := cancelDay
	e.api.addServer(1, tagPool, tagFree).CancelDate = &day
	e.api.revokeLag = 2
	m := e.until(e.machine().Name, v1alpha1.PhaseReady)
	if m.Status.InstanceID != 1 || e.api.instances[1].Cancelled() || e.api.called("reinstall") != 1 {
		t.Errorf("%+v %v", m.Status, e.api.calls)
	}
}

func TestResetFailsThenReinstall(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	e.talos.resetErr = errors.New("connection refused")
	m := e.until(e.machine().Name, v1alpha1.PhaseReady)
	e.delete(m.Name)
	e.until(m.Name, "gone")
	if e.api.called("reinstall 1 talos=false") != 1 || !e.api.hasTag(1, tagFree) {
		t.Errorf("%v", e.api.calls)
	}
}

func TestMaintenance(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	day := cancelDay
	e.api.tags[tagCancelled] = map[int64]bool{}
	e.api.addServer(1, tagPool, tagFree).CancelDate = &day // the tag is missing
	e.api.addServer(2, tagPool, tagFree, tagCancelled)     // the tag is wrong
	e.api.addServer(3, tagPool)                            // no state
	e.api.addServer(4)                                     // not in the pool
	run := func() {
		if err := e.r.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if !e.api.hasTag(1, tagCancelled) || e.api.hasTag(2, tagCancelled) || e.api.called("reinstall") != 0 {
		t.Errorf("%v", e.api.calls)
	}
	e.clock.add(orphanAge)
	run()
	e.until("orphan-3", "gone")
	if e.api.called("reset") != 1 || !e.api.hasTag(3, tagFree) || !e.api.instances[3].Cancelled() || e.api.called("cancel") != 1 {
		t.Errorf("%v", e.api.calls)
	}
	e.api.instances[3].CancelDate, e.api.calls = nil, nil

	e.r.Config.CancelPolicy = CancelBeforeRenewal
	run()
	if e.api.called("cancel") != 0 {
		t.Errorf("too early: %v", e.api.calls)
	}
	e.api.addServer(5, tagPool, "cas-cluster-other")
	e.clock.t = time.Date(2027, 1, 22, 0, 0, 0, 0, time.UTC)
	run()
	if e.api.called("cancel 2") != 1 || e.api.called("cancel 3") != 1 || e.api.called("cancel") != 2 {
		t.Errorf("only free servers without a cancel date: %v", e.api.calls)
	}
}

func TestGRPC(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	ctx, id := t.Context(), "v154-eu"
	target := func() int32 {
		out, err := e.s.NodeGroupTargetSize(ctx, &protos.NodeGroupTargetSizeRequest{Id: id})
		if err != nil {
			t.Fatal(err)
		}
		return out.TargetSize
	}
	if _, err := e.s.NodeGroupIncreaseSize(ctx, &protos.NodeGroupIncreaseSizeRequest{Id: id, Delta: 4}); err == nil || target() != 0 {
		t.Error("an increase over maxSize must fail")
	}
	if _, err := e.s.NodeGroupIncreaseSize(ctx, &protos.NodeGroupIncreaseSizeRequest{Id: id, Delta: 3}); err != nil || target() != 3 {
		t.Fatalf("%v, target %d", err, target())
	}
	e.api.addServer(1, tagPool, tagFree)
	list := &v1alpha1.ContaboMachineList{}
	if err := e.kube.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	e.until(list.Items[0].Name, v1alpha1.PhaseReady)
	node := &protos.ExternalGrpcNode{Name: "cas-codejourney-1", ProviderID: "contabo://1"}
	group, err := e.s.NodeGroupForNode(ctx, &protos.NodeGroupForNodeRequest{Node: node})
	if err != nil || group.NodeGroup.Id != id {
		t.Errorf("%v %v", group, err)
	}
	group, err = e.s.NodeGroupForNode(ctx, &protos.NodeGroupForNodeRequest{Node: &protos.ExternalGrpcNode{Name: "codejourney-w-a", ProviderID: "talos://metal/10.0.4.2"}})
	if err != nil || group.NodeGroup.Id != "" {
		t.Errorf("a Terraform node must have no group: %v %v", group, err)
	}
	if _, err := e.s.NodeGroupDecreaseTargetSize(ctx, &protos.NodeGroupDecreaseTargetSizeRequest{Id: id, Delta: -3}); err == nil || target() != 3 {
		t.Error("a decrease must never delete a node that exists")
	}
	if _, err := e.s.NodeGroupDecreaseTargetSize(ctx, &protos.NodeGroupDecreaseTargetSizeRequest{Id: id, Delta: -2}); err != nil || target() != 1 {
		t.Errorf("%v, target %d", err, target())
	}
	if _, err := e.s.NodeGroupDeleteNodes(ctx, &protos.NodeGroupDeleteNodesRequest{Id: id, Nodes: []*protos.ExternalGrpcNode{{Name: "codejourney-w-a"}}}); err == nil {
		t.Error("a delete of a foreign node must fail")
	}
	if _, err := e.s.NodeGroupDeleteNodes(ctx, &protos.NodeGroupDeleteNodesRequest{Id: id, Nodes: []*protos.ExternalGrpcNode{node}}); err != nil || target() != 0 {
		t.Errorf("%v, target %d", err, target())
	}
	raw, err := e.s.NodeGroupTemplateNodeInfo(ctx, &protos.NodeGroupTemplateNodeInfoRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	template := &corev1.Node{}
	if err := template.Unmarshal(raw.NodeBytes); err != nil {
		t.Fatal(err)
	}
	if cpu := template.Status.Allocatable[corev1.ResourceCPU]; cpu.Cmp(quantity("5950m")) != 0 || template.Labels["example.com/tier"] != "burst" || len(template.Spec.Taints) != 1 {
		t.Errorf("template %+v", template)
	}
	// The other controller can choose another provider ID for the node.
	n := &corev1.Node{}
	if err := e.kube.Get(ctx, client.ObjectKey{Name: node.Name}, n); err != nil {
		t.Fatal(err)
	}
	n.Spec.ProviderID = "talos://metal/10.0.4.1"
	if err := e.kube.Update(ctx, n); err != nil {
		t.Fatal(err)
	}
	nodes, err := e.s.NodeGroupNodes(ctx, &protos.NodeGroupNodesRequest{Id: id})
	if err != nil || !slices.ContainsFunc(nodes.Instances, func(i *protos.Instance) bool { return i.Id == "talos://metal/10.0.4.1" }) {
		t.Errorf("%v %v", nodes, err)
	}
}

func TestMachineConfig(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	e.until(e.machine().Name, v1alpha1.PhaseReady)
	got := string(e.talos.applied["203.0.113.1"])
	for _, want := range []string{
		"hostname: cas-codejourney-1", "providerID: contabo://1", "address: 10.0.4.1/22", "example.com/tier: burst", "nodepool: cas",
		"serverTLSBootstrap: true", "image: factory.talos.dev/metal-installer/schematic1:v1.14.5", `disk.dev_path == "/dev/sda"`, "effect: NoSchedule",
		"- 203.0.113.1", "token: aaaaaa.bbbbbbbbbbbbbbbb",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the configuration has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "auto: stable") {
		t.Error("the automatic host name must go")
	}
	schematic, err := e.r.Config.schematic(*e.api.instances[1])
	if err != nil || !strings.Contains(string(schematic), "ip=203.0.113.1::203.0.113.254:255.255.128.0::eth0:off:1.1.1.1:8.8.8.8") {
		t.Errorf("%s %v", schematic, err)
	}
	if data := e.r.Config.userData("s1"); !strings.Contains(data, `"https://factory.talos.dev/image/s1/v1.14.5"`) || strings.Contains(data, "@BASE@") {
		t.Error(data)
	}
}

func TestToken(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	token := newToken("my-cluster-1", now)
	if age, ok := tokenAge(token, now.Add(time.Minute)); !ok || age != time.Minute {
		t.Errorf("%s: %s %t", token, age, ok)
	}
	if strings.Trim(token, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		t.Errorf("Contabo refuses the name %q", token)
	}
	for _, name := range []string{"", "codejourney-w-a", "cas-free-203873840", "cas-order-0f0c4d5e-1111-2222-3333-444455556666"} {
		if _, ok := tokenAge(name, now); ok {
			t.Errorf("%q is not a claim token", name)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	_, err := ParseConfig([]byte("cluster: Bad_Name\ncancelPolicy: maybe\nnodeGroups: [{name: a, minSize: 2, maxSize: 1}]"))
	for _, want := range []string{"cluster", "privateNetworkId", "firewallId", "cancelPolicy", "talosVersion", "productId", "minSize", "capacity.cpu"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no error about %s: %v", want, err)
		}
	}
	if _, err := ParseConfig([]byte("clutser: a")); err == nil {
		t.Error("a typo must fail")
	}
}

// orphans runs the maintenance until the provider releases unused servers.
func (e *env) orphans() {
	e.t.Helper()
	for range 2 {
		if err := e.r.maintain(e.t.Context()); err != nil {
			e.t.Fatal(err)
		}
		e.clock.add(orphanAge)
	}
}

func TestServerWithoutMachine(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.r.Config.Orders.Enabled = true
	e.api.addServer(1, tagPool, "cas-cluster-codejourney")                     // the machine is gone
	e.api.addServer(2, tagPool, "cas-cluster-codejourney")                     // the node still runs
	e.api.addServer(3).DisplayName = orderPrefix + "uid-of-a-deleted-machine"  // the order was slow
	e.api.addServer(4, tagPool, "cas-cluster-other").DisplayName = "cas-other" // another cluster
	e.api.addServer(5).DisplayName = "a server that does not belong to a pool"
	if err := e.kube.Create(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cas-codejourney-2"}}); err != nil {
		t.Fatal(err)
	}
	e.orphans()
	e.until("orphan-1", "gone")
	e.until("orphan-3", "gone")
	for _, id := range []int64{1, 3} {
		if !e.api.hasTag(id, tagPool) || !e.api.hasTag(id, tagFree) || !e.api.instances[id].Cancelled() || e.api.hasTag(id, "cas-cluster-codejourney") {
			t.Errorf("the server %d must be free and cancelled: %v", id, e.api.calls)
		}
	}
	for _, call := range e.api.calls {
		if f := strings.Fields(call); f[0] != "reset" && f[1] != "1" && f[1] != "3" {
			t.Errorf("the provider changed another server: %s", call)
		}
	}
}

func TestLostTalosAnswerKeepsTheNode(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	e.talos.applyErr = errors.New("timeout")
	e.until(e.machine().Name, v1alpha1.PhaseReady)
	if e.api.called("reinstall") != 1 {
		t.Errorf("a second installation erases a working node: %v", e.api.calls)
	}
}

func TestWrongNotFound(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	name := e.until(e.machine().Name, v1alpha1.PhaseReady).Name
	e.api.missing = map[int64]bool{1: true}
	if m, err := e.once(name); err == nil || m == nil || !m.DeletionTimestamp.IsZero() {
		t.Fatalf("the list still shows the server, so the server is not gone: %+v %v", m, err)
	}
	e.api.hidden = map[int64]bool{1: true}
	e.until(name, "gone")
}

func TestOrderedServerDisappears(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.r.Config.Orders.Enabled = true
	e.api.missing, e.api.hidden = map[int64]bool{901: true}, map[int64]bool{901: true}
	start := e.clock.now()
	name := e.until(e.machine().Name, v1alpha1.PhaseFailed).Name
	if e.clock.now().Sub(start) < orderSearch || e.api.called("create") != 1 {
		t.Fatalf("the provider must wait and must not order again: %v", e.api.calls)
	}
	e.delete(name)
	if m, err := e.once(name); err != nil || m == nil {
		t.Fatalf("the machine must remember the order: %v %v", m, err)
	}
	if m := e.until(e.machine().Name, v1alpha1.PhaseFailed); !strings.Contains(m.Status.Message, "maxPerDay") || e.api.called("create") != 1 {
		t.Errorf("%+v %v", m.Status, e.api.calls)
	}
	e.until(name, "gone")
	if e.clock.now().Sub(start) < 24*time.Hour {
		t.Error("the machine forgot the order too early")
	}
}

func TestClaimWithoutTag(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.r.Config.Orders.Enabled = true
	e.api.addServer(1, tagPool, tagFree)
	e.api.tagErr = apiErr(http.StatusBadGateway)
	if m := e.until(e.machine().Name, v1alpha1.PhaseReady); m.Status.InstanceID != 1 || e.api.called("create") != 0 {
		t.Errorf("the free server must win over an order: %v", e.api.calls)
	}
}

func TestReleaseCancelsBeforeTheWipe(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	name := e.until(e.machine().Name, v1alpha1.PhaseReady).Name
	e.talos.resetErr = errors.New("connection refused")
	e.api.reinstalled = func(i *contabo.Instance) { // the first wipe does not end
		if e.api.called("reinstall 1 talos=false") == 1 {
			i.Status = "error"
		}
	}
	e.delete(name)
	if _, err := e.once(name); err != nil || !e.api.instances[1].Cancelled() || e.api.hasTag(1, tagFree) {
		t.Fatalf("%v %v", err, e.api.calls)
	}
	e.until(name, "gone")
	if e.api.called("reinstall 1 talos=false") != 2 || !e.api.hasTag(1, tagFree) || e.api.called("cancel") != 1 {
		t.Errorf("%v", e.api.calls)
	}
}

func TestRemovedNodeGroup(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	ready := e.until(e.machine().Name, v1alpha1.PhaseReady).Name
	open := e.machine().Name
	e.r.Config.NodeGroups = nil
	if m, err := e.once(ready); err != nil || m == nil || m.Status.Phase != v1alpha1.PhaseReady || !m.DeletionTimestamp.IsZero() {
		t.Errorf("a running node must stay: %+v %v", m, err)
	}
	e.until(open, "gone")
}

func TestDryRunKeepsMachines(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	name := e.until(e.machine().Name, v1alpha1.PhaseReady).Name
	e.r.Config.DryRun = true
	e.delete(name)
	before := len(e.api.calls)
	if m, err := e.once(name); err != nil || m == nil || len(e.api.calls) != before {
		t.Errorf("%v %v", err, e.api.calls[before:])
	}
}

func TestStuckMachineFails(t *testing.T) {
	e := newEnv(t, "codejourney", nil, nil)
	e.api.addServer(1, tagPool, tagFree)
	e.r.Config.FirewallID = "fw-that-does-not-exist"
	name := e.machine().Name
	for range 5000 {
		if m, _ := e.once(name); m.Status.Phase == v1alpha1.PhaseFailed {
			if m.Status.ErrorCode != codeInstallFailed || !strings.Contains(m.Status.Message, "firewall") {
				t.Errorf("%+v", m.Status)
			}
			return
		}
	}
	t.Error("the machine never fails")
}
