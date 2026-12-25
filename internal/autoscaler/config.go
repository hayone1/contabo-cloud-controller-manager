// Package autoscaler is an external gRPC cloud provider for the Kubernetes
// Cluster Autoscaler. The provider turns Contabo servers into Talos worker
// nodes. The provider reuses free servers of a shared pool before the
// provider buys a server. docs/design/cluster-autoscaler.md explains the
// design.
package autoscaler

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// The values of cancelPolicy.
const (
	CancelImmediate     = "immediate"
	CancelBeforeRenewal = "beforeRenewal"
	CancelNever         = "never"
)

// The private networking add-on has a different id for each product family.
// Contabo silently drops an id of the other family.
const (
	addOnPrivateNetworkVPS = 1477
	addOnPrivateNetworkVDS = 1489
)

var vdsProducts = []string{"V8", "V9", "V10", "V11", "V16"}

// Config is the file config.yaml.
type Config struct {
	Cluster          string      `json:"cluster"`
	Region           string      `json:"region"`
	PrivateNetworkID int64       `json:"privateNetworkId"`
	FirewallID       string      `json:"firewallId"`
	DryRun           bool        `json:"dryRun"`
	NodeGroups       []NodeGroup `json:"nodeGroups"`
	Pool             Pool        `json:"pool"`
	Orders           Orders      `json:"orders"`
	CancelPolicy     string      `json:"cancelPolicy"`
	// RenewalMargin is how long before the next billing date the provider
	// cancels a free server with the policy beforeRenewal.
	RenewalMargin metav1.Duration `json:"renewalMargin"`
	Install       Install         `json:"install"`
}

// NodeGroup is a set of nodes with the same product, labels and taints.
type NodeGroup struct {
	Name      string `json:"name"`
	ProductID string `json:"productId"`
	MinSize   int32  `json:"minSize"`
	MaxSize   int32  `json:"maxSize"`
	// Capacity is the size of a node. The Cluster Autoscaler needs the size
	// to scale up from 0 nodes.
	Capacity corev1.ResourceList `json:"capacity"`
	// Reserved is what the system uses on a node.
	Reserved corev1.ResourceList `json:"reserved"`
	Labels   map[string]string   `json:"labels"`
	Taints   []corev1.Taint      `json:"taints"`
}

// Pool holds the limits of the shared pool.
type Pool struct {
	MaxServers int `json:"maxServers"`
	// MinRemainingTime keeps the provider away from a cancelled server that
	// is too close to its cancel date.
	MinRemainingTime metav1.Duration `json:"minRemainingTime"`
	ClaimSettleTime  metav1.Duration `json:"claimSettleTime"`
}

// Orders holds the limits of the owner for new servers.
type Orders struct {
	Enabled   bool `json:"enabled"`
	MaxPerDay int  `json:"maxPerDay"`
	Period    int  `json:"period"`
}

// Install says how a server becomes a Talos node.
type Install struct {
	ImageID          string   `json:"imageId"`
	Disk             string   `json:"disk"`
	TalosVersion     string   `json:"talosVersion"`
	FactoryURL       string   `json:"factoryUrl"`
	InstallerImage   string   `json:"installerImage"`
	Extensions       []string `json:"extensions"`
	KernelArgs       []string `json:"kernelArgs"`
	Nameservers      []string `json:"nameservers"`
	PrivateInterface string   `json:"privateInterface"`
}

var (
	clusterPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	groupPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,28}[a-z0-9])?$`)
	versionPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+`)
)

// LoadConfig reads and checks the configuration file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the path comes from a flag
	if err != nil {
		return nil, err
	}
	return ParseConfig(raw)
}

// ParseConfig reads and checks the configuration.
func ParseConfig(raw []byte) (*Config, error) {
	cfg := &Config{
		Region:        "EU",
		CancelPolicy:  CancelImmediate,
		RenewalMargin: metav1.Duration{Duration: 72 * time.Hour},
		Pool: Pool{
			MinRemainingTime: metav1.Duration{Duration: 48 * time.Hour},
			ClaimSettleTime:  metav1.Duration{Duration: 15 * time.Second},
		},
		Orders: Orders{MaxPerDay: 1, Period: 1},
		Install: Install{
			ImageID:          "d64d5c6c-9dda-4e38-8174-0ee282474d8a", // Ubuntu 24.04
			Disk:             "/dev/sda",
			FactoryURL:       "https://factory.talos.dev",
			InstallerImage:   "factory.talos.dev/metal-installer",
			Nameservers:      []string{"1.1.1.1", "8.8.8.8"},
			PrivateInterface: "eth1",
		},
	}
	if err := yaml.UnmarshalStrict(bytes.TrimSpace(raw), cfg); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf("config: "+format, args...)) }
	if !clusterPattern.MatchString(c.Cluster) {
		fail("cluster %q must have 1 to 40 lowercase letters, digits and hyphens", c.Cluster)
	}
	if c.PrivateNetworkID <= 0 {
		fail("privateNetworkId is required")
	}
	if c.FirewallID == "" {
		fail("firewallId is required, because Talos accepts a configuration from anyone during the installation")
	}
	if !slices.Contains([]string{CancelImmediate, CancelBeforeRenewal, CancelNever}, c.CancelPolicy) {
		fail("cancelPolicy %q must be immediate, beforeRenewal or never", c.CancelPolicy)
	}
	if !versionPattern.MatchString(c.Install.TalosVersion) {
		fail("install.talosVersion %q must look like v1.14.5", c.Install.TalosVersion)
	}
	if len(c.Install.Nameservers) == 0 {
		fail("install.nameservers needs at least 1 IPv4 address")
	}
	for _, ns := range c.Install.Nameservers {
		if addr, err := netip.ParseAddr(ns); err != nil || !addr.Is4() {
			fail("install.nameservers: %q is not an IPv4 address", ns)
		}
	}
	if c.Orders.Enabled && (c.Orders.MaxPerDay < 1 || c.Pool.MaxServers < 1) {
		fail("orders need orders.maxPerDay and pool.maxServers of at least 1")
	}
	if !slices.Contains([]int{1, 12, 24}, c.Orders.Period) {
		fail("orders.period must be 1, 12 or 24 months")
	}
	if len(c.NodeGroups) == 0 {
		fail("nodeGroups needs at least 1 node group")
	}
	seen := map[string]bool{}
	for _, g := range c.NodeGroups {
		if !groupPattern.MatchString(g.Name) || seen[g.Name] {
			fail("node group name %q must be unique and have 1 to 30 lowercase letters, digits and hyphens", g.Name)
		}
		seen[g.Name] = true
		if g.ProductID == "" {
			fail("node group %s needs productId", g.Name)
		}
		if g.MinSize < 0 || g.MaxSize < g.MinSize {
			fail("node group %s needs 0 <= minSize <= maxSize", g.Name)
		}
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q := g.Capacity[name]; q.Cmp(resource.Quantity{}) <= 0 {
				fail("node group %s needs capacity.%s", g.Name, name)
			}
		}
	}
	return errors.Join(errs...)
}

// Group returns the node group with a name, or nil.
func (c *Config) Group(name string) *NodeGroup {
	for i := range c.NodeGroups {
		if c.NodeGroups[i].Name == name {
			return &c.NodeGroups[i]
		}
	}
	return nil
}

func privateNetworkAddOn(productID string) int64 {
	if slices.Contains(vdsProducts, productID) {
		return addOnPrivateNetworkVDS
	}
	return addOnPrivateNetworkVPS
}

// TemplateNode is a node of the group as if the node had just started.
func (c *Config) TemplateNode(g *NodeGroup) *corev1.Node {
	capacity := g.Capacity.DeepCopy()
	if _, ok := capacity[corev1.ResourcePods]; !ok {
		capacity[corev1.ResourcePods] = resource.MustParse("110")
	}
	allocatable := capacity.DeepCopy()
	for name, reserved := range g.Reserved {
		if q, ok := allocatable[name]; ok {
			q.Sub(reserved)
			allocatable[name] = q
		}
	}
	name := "template-" + g.Name
	labels := map[string]string{
		corev1.LabelHostname:           name,
		corev1.LabelArchStable:         "amd64",
		corev1.LabelOSStable:           "linux",
		corev1.LabelInstanceTypeStable: g.ProductID,
	}
	for k, v := range g.nodeLabels() {
		labels[k] = v
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Taints: g.Taints},
		Status: corev1.NodeStatus{
			Capacity:    capacity,
			Allocatable: allocatable,
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// LabelNodeGroup is on every node that the provider made.
const LabelNodeGroup = "autoscaler.contabo.com/node-group"

func (g *NodeGroup) nodeLabels() map[string]string {
	labels := map[string]string{LabelNodeGroup: g.Name}
	for k, v := range g.Labels {
		labels[k] = v
	}
	return labels
}
