package provider

import (
	"context"
	"slices"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestClassController(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	api := newFakeAPI()
	cloud := newTestCloud(api, true)
	svc := testService(map[string]string{AnnotationProtocol: "TLS"})
	svc.Spec.LoadBalancerClass = ptr.To(LoadBalancerClass)
	other := testService(nil)
	other.Name = "classless"

	notReady := testNode("w-c", "203.0.113.13", nil)
	notReady.Status.Conditions[0].Status = v1.ConditionFalse
	excluded := testNode("w-d", "203.0.113.14", map[string]string{excludeLabel: ""})
	client := fake.NewClientset(svc, other, nodes()[0], nodes()[1], nodes()[2], notReady, excluded)

	factory := informers.NewSharedInformerFactory(client, 0)
	ctrl, err := NewClassController(client, factory, cloud.loadBalancers, cluster)
	if err != nil {
		t.Fatal(err)
	}
	factory.Start(ctx.Done())
	go ctrl.Run(ctx, 1)

	services := client.CoreV1().Services("web")
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 20*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) { return ok(), nil }); err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
	}
	waitFor("status", func() bool {
		got, err := services.Get(ctx, "gateway", metav1.GetOptions{})
		return err == nil && len(got.Status.LoadBalancer.Ingress) == 1 && got.Status.LoadBalancer.Ingress[0].IP == "198.51.100.1" &&
			slices.Contains(got.Finalizers, classFinalizer)
	})
	if lb := api.get("lb-1"); len(lb.Servers) != 3 {
		t.Fatalf("servers = %+v (not ready and excluded nodes must be left out)", lb.Servers)
	}
	if got, _ := services.Get(ctx, "classless", metav1.GetOptions{}); len(got.Finalizers) != 0 || len(got.Status.LoadBalancer.Ingress) != 0 {
		t.Fatalf("the controller touched a Service without the class: %+v", got)
	}

	// A new ready node becomes a server.
	if _, err := client.CoreV1().Nodes().Create(ctx, testNode("w-e", "203.0.113.10", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// The Service changes to ClusterIP: the load balancer is released.
	got, err := services.Get(ctx, "gateway", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got.Spec.Type = v1.ServiceTypeClusterIP
	if _, err := services.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor("release", func() bool {
		got, err := services.Get(ctx, "gateway", metav1.GetOptions{})
		return err == nil && len(got.Finalizers) == 0 && len(got.Status.LoadBalancer.Ingress) == 0
	})
	if lb := api.get("lb-1"); !lb.Canceled() || len(lb.Servers) != 0 {
		t.Fatalf("after release: %+v", lb)
	}
}
