package autoscaler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
)

// The tags of the pool. The autoscaler never changes a server without tagPool.
const (
	tagPool          = "cas-pool"
	tagFree          = "cas-free"
	tagCancelled     = "cas-cancelled"
	tagQuarantine    = "cas-quarantine"
	tagClusterPrefix = "cas-cluster-"

	tokenPrefix = "cas-"
	orderPrefix = "cas-order-"
	// freshClaim is how long a claim token of another cluster keeps the
	// provider away from a server that still looks free.
	freshClaim = 10 * time.Minute
)

func clusterTag(cluster string) string { return tagClusterPrefix + cluster }

// API is the part of the Contabo client that the autoscaler uses.
type API interface {
	ListInstances(ctx context.Context) ([]contabo.Instance, error)
	GetInstance(ctx context.Context, id int64) (contabo.Instance, error)
	CreateInstance(ctx context.Context, order contabo.InstanceOrder) (int64, error)
	SetDisplayName(ctx context.Context, id int64, name string) error
	ReinstallInstance(ctx context.Context, id int64, imageID, userData string) error
	StopInstance(ctx context.Context, id int64) error
	CancelInstance(ctx context.Context, id int64) error
	RevokeServerCancellation(ctx context.Context, tenantID string, id int64) error
	GetServerSubscription(ctx context.Context, tenantID string, id int64) (contabo.ServerSubscription, error)
	ListTags(ctx context.Context) ([]contabo.Tag, error)
	CreateTag(ctx context.Context, name, color string) (contabo.Tag, error)
	ListTagInstances(ctx context.Context, tagID int64) ([]int64, error)
	AssignTag(ctx context.Context, tagID, instanceID int64) error
	UnassignTag(ctx context.Context, tagID, instanceID int64) error
	ListPrivateNetworks(ctx context.Context) ([]contabo.PrivateNetwork, error)
	AssignPrivateNetwork(ctx context.Context, networkID, instanceID int64) error
	UnassignPrivateNetwork(ctx context.Context, networkID, instanceID int64) error
	ListFirewalls(ctx context.Context) ([]contabo.Firewall, error)
	AssignFirewall(ctx context.Context, firewallID string, instanceID int64) error
	UnassignFirewall(ctx context.Context, firewallID string, instanceID int64) error
}

// server is a pool server with its tags.
type server struct {
	contabo.Instance
	tags map[string]bool
}

func (s server) id() int64 { return int64(s.InstanceID) }

// clusters returns the clusters that have a tag on the server.
func (s server) clusters() []string {
	var out []string
	for tag := range s.tags {
		if name, ok := strings.CutPrefix(tag, tagClusterPrefix); ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// free reports whether a cluster may claim the server. A cluster tag wins
// over cas-free, because the provider adds the new tag before the provider
// removes the old tag.
func (s server) free() bool {
	return s.tags[tagPool] && s.tags[tagFree] && !s.tags[tagQuarantine] && len(s.clusters()) == 0
}

// remaining is the time until Contabo deletes the server. Without a cancel
// date, cancelled is false.
func remaining(i contabo.Instance, now time.Time) (left time.Duration, cancelled bool) {
	if !i.Cancelled() {
		return 0, false
	}
	date := *i.CancelDate
	for _, layout := range []string{time.DateOnly, time.RFC3339} {
		if t, err := time.Parse(layout, date); err == nil {
			return t.Sub(now), true
		}
	}
	return 0, true // unknown format: treat the server as gone
}

// newToken returns a claim token. The API accepts only letters, digits,
// spaces and hyphens in a display name. The token holds the time of the
// claim, so that another cluster can tell an old claim from a fresh one.
func newToken(cluster string, now time.Time) string {
	random := make([]byte, 4)
	_, _ = rand.Read(random) // never fails (Go 1.24 and later)
	return fmt.Sprintf("%s%s-%s-%s", tokenPrefix, cluster, strconv.FormatInt(now.Unix(), 36), hex.EncodeToString(random))
}

// tokenAge returns the age of a claim token. ok is false when name is not a
// claim token.
func tokenAge(name string, now time.Time) (age time.Duration, ok bool) {
	rest, found := strings.CutPrefix(name, tokenPrefix)
	parts := strings.Split(rest, "-")
	if !found || strings.HasPrefix(name, orderPrefix) || len(parts) < 3 || len(parts[len(parts)-1]) != 8 {
		return 0, false
	}
	unix, err := strconv.ParseInt(parts[len(parts)-2], 36, 64)
	if err != nil {
		return 0, false
	}
	return now.Sub(time.Unix(unix, 0)), true
}

// pool reads and changes the tags of the servers.
type pool struct {
	api API
}

// servers returns every server with the tag cas-pool.
func (p *pool) servers(ctx context.Context) ([]server, error) {
	tags, err := p.api.ListTags(ctx)
	if err != nil {
		return nil, err
	}
	byInstance := map[int64]map[string]bool{}
	for _, tag := range tags {
		if !strings.HasPrefix(tag.Name, tokenPrefix) {
			continue
		}
		ids, err := p.api.ListTagInstances(ctx, int64(tag.TagID))
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if byInstance[id] == nil {
				byInstance[id] = map[string]bool{}
			}
			byInstance[id][tag.Name] = true
		}
	}
	instances, err := p.api.ListInstances(ctx)
	if err != nil {
		return nil, err
	}
	var out []server
	for _, i := range instances {
		if t := byInstance[int64(i.InstanceID)]; t[tagPool] {
			out = append(out, server{Instance: i, tags: t})
		}
	}
	slices.SortFunc(out, func(a, b server) int { return int(a.id() - b.id()) })
	return out, nil
}

// server returns one pool server, or false when the server is not in the pool.
func (p *pool) server(ctx context.Context, id int64) (server, bool, error) {
	servers, err := p.servers(ctx)
	if err != nil {
		return server{}, false, err
	}
	i := slices.IndexFunc(servers, func(s server) bool { return s.id() == id })
	if i < 0 {
		return server{}, false, nil
	}
	return servers[i], true, nil
}

func (p *pool) tagID(ctx context.Context, name string, create bool) (int64, error) {
	tags, err := p.api.ListTags(ctx)
	if err != nil {
		return 0, err
	}
	for _, tag := range tags {
		if tag.Name == name {
			return int64(tag.TagID), nil
		}
	}
	if !create {
		return 0, nil
	}
	tag, err := p.api.CreateTag(ctx, name, "#0A78C3")
	return int64(tag.TagID), err
}

func (p *pool) addTag(ctx context.Context, id int64, name string) error {
	tag, err := p.tagID(ctx, name, true)
	if err != nil {
		return err
	}
	return p.api.AssignTag(ctx, tag, id)
}

func (p *pool) removeTag(ctx context.Context, id int64, name string) error {
	tag, err := p.tagID(ctx, name, false)
	if err != nil || tag == 0 {
		return err
	}
	return p.api.UnassignTag(ctx, tag, id)
}
