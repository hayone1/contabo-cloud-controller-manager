package provider

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	v1 "k8s.io/api/core/v1"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"
)

// providerIDPrefix starts the provider ID of every node that this
// controller initializes: contabo://<instance id>.
const providerIDPrefix = ProviderName + "://"

// Instances implements cloudprovider.InstancesV2 with a short cache of the
// instances and the private networks of the account.
type Instances struct {
	api API
	ttl time.Duration
	now func() time.Time

	mu        sync.Mutex
	fetched   time.Time
	instances []contabo.Instance
	// privateIPs maps an instance id to its private IPv4 addresses.
	privateIPs map[int64][]string
}

var _ cloudprovider.InstancesV2 = (*Instances)(nil)

func newInstances(api API, ttl time.Duration) *Instances {
	if ttl <= 0 {
		ttl = time.Minute
	}
	return &Instances{api: api, ttl: ttl, now: time.Now}
}

// snapshot returns the cached instances and refreshes them when they are
// older than the TTL or when refresh is true.
func (i *Instances) snapshot(ctx context.Context, refresh bool) ([]contabo.Instance, map[int64][]string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !refresh && i.instances != nil && i.now().Sub(i.fetched) < i.ttl {
		return i.instances, i.privateIPs, nil
	}
	instances, err := i.api.ListInstances(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list instances: %w", err)
	}
	private := map[int64][]string{}
	networks, err := i.api.ListPrivateNetworks(ctx)
	if err != nil {
		// Private networks are an add-on. A failure must not stop the
		// node controller: the nodes then get public addresses only.
		klog.Warningf("Could not list the private networks: %v", err)
	}
	for _, network := range networks {
		for _, member := range network.Instances {
			for _, addr := range member.PrivateIPConfig.V4 {
				if addr.IP != "" && !slices.Contains(private[int64(member.InstanceID)], addr.IP) {
					private[int64(member.InstanceID)] = append(private[int64(member.InstanceID)], addr.IP)
				}
			}
		}
	}
	i.instances, i.privateIPs, i.fetched = instances, private, i.now()
	return instances, private, nil
}

// errNoInstance means that no instance matches a node.
var errNoInstance = errors.New("no Contabo instance matches the node")

// parseProviderID returns the instance id of a contabo:// provider ID. ok is
// false for an empty provider ID or a provider ID of another scheme.
func parseProviderID(providerID string) (int64, bool, error) {
	if !strings.HasPrefix(providerID, providerIDPrefix) {
		return 0, false, nil
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(providerID, providerIDPrefix), 10, 64)
	if err != nil || id <= 0 {
		return 0, false, fmt.Errorf("provider ID %q has no valid instance id", providerID)
	}
	return id, true, nil
}

// findInstance matches a node to an instance: first by the provider ID,
// then by an address of the node, then by the name of the node.
func (i *Instances) findInstance(ctx context.Context, node *v1.Node, refresh bool) (contabo.Instance, map[int64][]string, error) {
	instances, private, err := i.snapshot(ctx, refresh)
	if err != nil {
		return contabo.Instance{}, nil, err
	}
	id, ok, err := parseProviderID(node.Spec.ProviderID)
	if err != nil {
		return contabo.Instance{}, nil, err
	}
	if ok {
		for _, instance := range instances {
			if int64(instance.InstanceID) == id {
				return instance, private, nil
			}
		}
		return contabo.Instance{}, private, errNoInstance
	}
	nodeIPs := map[string]bool{}
	for _, addr := range node.Status.Addresses {
		if addr.Type == v1.NodeInternalIP || addr.Type == v1.NodeExternalIP {
			nodeIPs[normalizeIP(addr.Address)] = true
		}
	}
	if len(nodeIPs) > 0 {
		var match []contabo.Instance
		for _, instance := range instances {
			if nodeIPs[normalizeIP(instance.IPConfig.V4.IP)] || nodeIPs[normalizeIP(instance.IPConfig.V6.IP)] {
				match = append(match, instance)
				continue
			}
			for _, ip := range private[int64(instance.InstanceID)] {
				if nodeIPs[ip] {
					match = append(match, instance)
					break
				}
			}
		}
		if len(match) == 1 {
			return match[0], private, nil
		}
		if len(match) > 1 {
			return contabo.Instance{}, private, fmt.Errorf("%d instances match the addresses of node %s", len(match), node.Name)
		}
	}
	var match []contabo.Instance
	for _, instance := range instances {
		if instance.Name == node.Name || (instance.DisplayName != "" && instance.DisplayName == node.Name) {
			match = append(match, instance)
		}
	}
	switch len(match) {
	case 1:
		return match[0], private, nil
	case 0:
		return contabo.Instance{}, private, errNoInstance
	default:
		return contabo.Instance{}, private, fmt.Errorf("%d instances have the name %s", len(match), node.Name)
	}
}

func normalizeIP(s string) string {
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	return addr.Unmap().String()
}

// InstanceExists returns false only when the node has a contabo:// provider
// ID and the account has no instance with that id. For any other node, it
// returns true, so that the node lifecycle controller never deletes a node
// that this controller does not know.
func (i *Instances) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	_, ok, err := parseProviderID(node.Spec.ProviderID)
	if err != nil || !ok {
		return true, nil //nolint:nilerr // unknown nodes are kept
	}
	_, _, err = i.findInstance(ctx, node, true)
	if errors.Is(err, errNoInstance) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// InstanceShutdown returns true when the instance of the node is stopped.
func (i *Instances) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	instance, _, err := i.findInstance(ctx, node, true)
	if errors.Is(err, errNoInstance) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(instance.Status, "stopped"), nil
}

// InstanceMetadata returns the provider ID, the addresses, the product and
// the location of the instance of a node.
func (i *Instances) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	instance, private, err := i.findInstance(ctx, node, false)
	if errors.Is(err, errNoInstance) {
		// A new instance can be missing from a cached list.
		instance, private, err = i.findInstance(ctx, node, true)
	}
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", node.Name, err)
	}
	return &cloudprovider.InstanceMetadata{
		ProviderID:    providerIDPrefix + strconv.FormatInt(int64(instance.InstanceID), 10),
		InstanceType:  instance.ProductID,
		NodeAddresses: nodeAddresses(node.Name, instance, private[int64(instance.InstanceID)]),
		Region:        instance.Region,
		Zone:          zoneName(instance.DataCenter),
	}, nil
}

// nodeAddresses returns the host name, the private addresses as internal
// addresses and the public addresses as external addresses. Without a
// private network, the public IPv4 address is also the internal address.
func nodeAddresses(nodeName string, instance contabo.Instance, privateIPs []string) []v1.NodeAddress {
	addresses := []v1.NodeAddress{{Type: v1.NodeHostName, Address: nodeName}}
	for _, ip := range privateIPs {
		addresses = append(addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: ip})
	}
	if v4 := normalizeIP(instance.IPConfig.V4.IP); v4 != "" {
		if len(privateIPs) == 0 {
			addresses = append(addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: v4})
		}
		addresses = append(addresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: v4})
	}
	// Contabo writes IPv6 addresses in the long form, for example
	// 2a02:c207:2373:4097:0000:0000:0000:0001. Kubernetes uses the short form.
	if v6 := normalizeIP(instance.IPConfig.V6.IP); v6 != "" {
		addresses = append(addresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: v6})
	}
	return addresses
}

var notZoneChars = regexp.MustCompile(`[^a-z0-9]+`)

// zoneName turns a data center name such as "European Union 2" into a
// label value such as "european-union-2".
func zoneName(dataCenter string) string {
	zone := strings.Trim(notZoneChars.ReplaceAllString(strings.ToLower(dataCenter), "-"), "-")
	if len(zone) > 63 {
		zone = strings.Trim(zone[:63], "-")
	}
	return zone
}

// mainIPv4 returns the main public IPv4 address of the instance of a node.
// The load balancer accepts only these addresses as servers.
func (i *Instances) mainIPv4(ctx context.Context, node *v1.Node) (string, error) {
	instance, _, err := i.findInstance(ctx, node, false)
	if errors.Is(err, errNoInstance) {
		instance, _, err = i.findInstance(ctx, node, true)
	}
	if err != nil {
		return "", err
	}
	if instance.IPConfig.V4.IP == "" {
		return "", fmt.Errorf("instance %d has no IPv4 address", int64(instance.InstanceID))
	}
	return instance.IPConfig.V4.IP, nil
}

func sortStrings(s []string) []string {
	slices.Sort(s)
	return s
}
