//go:build live

package provider

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// TestLiveInstanceMetadata reads the nodes of a real cluster and prints the
// metadata that the cloud-node controller would set. The test changes
// nothing. Run it with:
//
//	KUBECONFIG=... CONTABO_CLIENT_ID=... go test -tags live -run TestLive -v ./internal/provider/
func TestLiveInstanceMetadata(t *testing.T) {
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Skip(err)
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Skip(err)
	}
	client, err := contabo.New(contabo.Options{APIURL: cfg.APIURL, AuthURL: cfg.AuthURL, Credentials: cfg.Credentials, MaxRetries: 3})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	nodes, err := kubernetes.NewForConfigOrDie(restConfig).CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cloud := New(cfg, client)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		exists, err := cloud.instances.InstanceExists(ctx, node)
		if err != nil || !exists {
			t.Errorf("node %s: exists = %v, %v", node.Name, exists, err)
		}
		md, err := cloud.instances.InstanceMetadata(ctx, node)
		if err != nil {
			t.Errorf("node %s: %v", node.Name, err)
			continue
		}
		t.Logf("node %s (provider ID %q): %s type=%s region=%s zone=%s addresses=%v",
			node.Name, node.Spec.ProviderID, md.ProviderID, md.InstanceType, md.Region, md.Zone, md.NodeAddresses)
		ip, err := cloud.instances.mainIPv4(ctx, node)
		t.Logf("node %s: main IPv4 %s %v", node.Name, ip, err)
	}
}
