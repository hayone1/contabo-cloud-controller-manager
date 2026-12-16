package contabo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

type dataResponse[T any] struct {
	Pagination pagination `json:"_pagination"`
	Data       []T        `json:"data"`
}

func list[T any](ctx context.Context, c *Client, op, path string, query url.Values) ([]T, error) {
	var all []T
	err := c.paginate(ctx, op, path, query, func(body []byte) (pagination, int, error) {
		var r dataResponse[T]
		if err := json.Unmarshal(body, &r); err != nil {
			return pagination{}, 0, err
		}
		all = append(all, r.Data...)
		return r.Pagination, len(r.Data), nil
	})
	return all, err
}

func one[T any](op string, body []byte) (T, error) {
	var r dataResponse[T]
	var zero T
	if err := json.Unmarshal(body, &r); err != nil {
		return zero, fmt.Errorf("contabo %s: decode response: %w", op, err)
	}
	if len(r.Data) != 1 {
		return zero, fmt.Errorf("contabo %s: expected 1 object in the response, got %d", op, len(r.Data))
	}
	return r.Data[0], nil
}

// ListInstances returns every instance of the account.
func (c *Client) ListInstances(ctx context.Context) ([]Instance, error) {
	return list[Instance](ctx, c, "listInstances", "/v1/compute/instances", nil)
}

// GetInstance returns one instance.
func (c *Client) GetInstance(ctx context.Context, id int64) (Instance, error) {
	body, err := c.do(ctx, "getInstance", http.MethodGet, "/v1/compute/instances/"+strconv.FormatInt(id, 10), nil, nil)
	if err != nil {
		return Instance{}, err
	}
	return one[Instance]("getInstance", body)
}

// ListPrivateNetworks returns every private network with its members.
func (c *Client) ListPrivateNetworks(ctx context.Context) ([]PrivateNetwork, error) {
	return list[PrivateNetwork](ctx, c, "listPrivateNetworks", "/v1/private-networks", nil)
}

const loadBalancersPath = "/v1/loadbalancers"

// ListLoadBalancers returns every load balancer of the account. The list
// does not always carry the subscription; GetLoadBalancer does.
func (c *Client) ListLoadBalancers(ctx context.Context) ([]LoadBalancer, error) {
	return list[LoadBalancer](ctx, c, "listLoadBalancers", loadBalancersPath, nil)
}

// GetLoadBalancer returns one load balancer.
func (c *Client) GetLoadBalancer(ctx context.Context, id string) (LoadBalancer, error) {
	body, err := c.do(ctx, "getLoadBalancer", http.MethodGet, loadBalancersPath+"/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return LoadBalancer{}, err
	}
	return one[LoadBalancer]("getLoadBalancer", body)
}

// CreateLoadBalancer creates a load balancer.
func (c *Client) CreateLoadBalancer(ctx context.Context, cfg LoadBalancerConfig) (LoadBalancer, error) {
	cfg.Revision = 0
	body, err := c.do(ctx, "createLoadBalancer", http.MethodPost, loadBalancersPath, nil, cfg)
	if err != nil {
		return LoadBalancer{}, err
	}
	return one[LoadBalancer]("createLoadBalancer", body)
}

// UpdateLoadBalancer replaces the configuration of a load balancer. cfg must
// carry the revision that the change is based on.
func (c *Client) UpdateLoadBalancer(ctx context.Context, id string, cfg LoadBalancerConfig) (LoadBalancer, error) {
	cfg.Region = ""
	cfg.AcceptedConditions = nil
	body, err := c.do(ctx, "updateLoadBalancer", http.MethodPut, loadBalancersPath+"/"+url.PathEscape(id), nil, cfg)
	if err != nil {
		return LoadBalancer{}, err
	}
	return one[LoadBalancer]("updateLoadBalancer", body)
}

// CancelSubscription cancels a subscription, for example the subscription
// of a load balancer. Contabo keeps the product until the cancel date that
// this call returns. There is no API call that deletes a load balancer.
func (c *Client) CancelSubscription(ctx context.Context, tenantID, subscriptionID string) (string, error) {
	path := "/v1/subscriptions/cancel/" + url.PathEscape(tenantID) + "/" + url.PathEscape(subscriptionID)
	body, err := c.do(ctx, "cancelSubscription", http.MethodPost, path, nil, struct{}{})
	if err != nil {
		return "", err
	}
	var r dataResponse[struct {
		CancelDate string `json:"cancelDate"`
	}]
	if err := json.Unmarshal(body, &r); err != nil || len(r.Data) == 0 {
		return "", nil //nolint:nilerr // the cancellation worked; the date is only informative
	}
	return r.Data[0].CancelDate, nil
}

// RevokeCancellation takes back the cancellation of a subscription.
func (c *Client) RevokeCancellation(ctx context.Context, tenantID, subscriptionID string) error {
	path := "/v1/subscriptions/revoke/" + url.PathEscape(tenantID) + "/" + url.PathEscape(subscriptionID)
	_, err := c.do(ctx, "revokeCancellation", http.MethodDelete, path, nil, nil)
	return err
}
