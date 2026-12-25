package contabo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// This file holds the calls that the autoscaler provider needs. The calls
// and their behavior were checked against the live API in December 2026.

const (
	instancesPath       = "/v1/compute/instances"
	tagsPath            = "/v1/tags"
	privateNetworksPath = "/v1/private-networks"
	firewallsPath       = "/v1/firewalls"
)

func instancePath(id int64) string { return instancesPath + "/" + strconv.FormatInt(id, 10) }

// Tag is a Contabo tag. A tag only has a name and a color.
type Tag struct {
	TagID Number `json:"tagId"`
	Name  string `json:"name"`
}

// Firewall is a Contabo firewall and the instances that use the firewall.
type Firewall struct {
	FirewallID     string `json:"firewallId"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	InstanceStatus []struct {
		InstanceID   Number  `json:"instanceId"`
		Status       string  `json:"status"`
		ErrorMessage *string `json:"errorMessage"`
	} `json:"instanceStatus"`
}

// ServerSubscription is the contract of an instance.
type ServerSubscription struct {
	SubscriptionID string `json:"subscriptionId"`
	// ChargedThroughDate is the end of the period that is already paid.
	ChargedThroughDate string `json:"chargedThroughDate"`
}

// PaidUntil returns the end of the period that is already paid.
func (s ServerSubscription) PaidUntil() (time.Time, error) {
	return time.Parse(time.RFC3339, s.ChargedThroughDate)
}

// AddOnQuantity orders an add-on together with an instance.
type AddOnQuantity struct {
	ID       int64 `json:"id"`
	Quantity int64 `json:"quantity"`
}

// InstanceOrder is the body of an order.
type InstanceOrder struct {
	ImageID     string `json:"imageId"`
	ProductID   string `json:"productId"`
	Region      string `json:"region"`
	Period      int    `json:"period"`
	DisplayName string `json:"displayName"`
	DefaultUser string `json:"defaultUser,omitempty"`
	AddOns      struct {
		AddOnsIDs []AddOnQuantity `json:"addonsIds"`
	} `json:"addOns"`
}

// ListTags returns every tag of the account.
func (c *Client) ListTags(ctx context.Context) ([]Tag, error) {
	return list[Tag](ctx, c, "listTags", tagsPath, nil)
}

// CreateTag creates a tag. The API answers 409 when the name exists.
func (c *Client) CreateTag(ctx context.Context, name, color string) (Tag, error) {
	body, err := c.do(ctx, "createTag", http.MethodPost, tagsPath, nil, map[string]string{"name": name, "color": color})
	if err != nil {
		return Tag{}, err
	}
	tag, err := one[Tag]("createTag", body)
	tag.Name = name
	return tag, err
}

// ListTagInstances returns the ids of the instances with a tag.
func (c *Client) ListTagInstances(ctx context.Context, tagID int64) ([]int64, error) {
	assignments, err := list[struct {
		ResourceType string `json:"resourceType"`
		ResourceID   string `json:"resourceId"`
	}](ctx, c, "listTagAssignments", tagsPath+"/"+strconv.FormatInt(tagID, 10)+"/assignments", nil)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, a := range assignments {
		if a.ResourceType != "instance" {
			continue
		}
		id, err := strconv.ParseInt(a.ResourceID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("contabo listTagAssignments: instance id %q: %w", a.ResourceID, err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// AssignTag adds a tag to an instance. An instance that already has the tag
// is not an error.
func (c *Client) AssignTag(ctx context.Context, tagID, instanceID int64) error {
	_, err := c.do(ctx, "assignTag", http.MethodPost, tagAssignmentPath(tagID, instanceID), nil, nil)
	return ignore(err, IsConflict)
}

// UnassignTag removes a tag from an instance. An instance without the tag is
// not an error.
func (c *Client) UnassignTag(ctx context.Context, tagID, instanceID int64) error {
	_, err := c.do(ctx, "unassignTag", http.MethodDelete, tagAssignmentPath(tagID, instanceID), nil, nil)
	return ignore(err, IsNotFound)
}

func tagAssignmentPath(tagID, instanceID int64) string {
	return fmt.Sprintf("%s/%d/assignments/instance/%d", tagsPath, tagID, instanceID)
}

// SetDisplayName changes the display name of an instance. The API only
// accepts letters, digits, spaces and hyphens.
func (c *Client) SetDisplayName(ctx context.Context, id int64, name string) error {
	_, err := c.do(ctx, "setDisplayName", http.MethodPatch, instancePath(id), nil, map[string]string{"displayName": name})
	return err
}

// CreateInstance orders an instance. The order costs money, so the client
// never sends the request twice. After an error that is not an APIError with
// a 4xx status, the caller must check whether the instance exists.
func (c *Client) CreateInstance(ctx context.Context, order InstanceOrder) (int64, error) {
	body, err := c.doRetry(ctx, "createInstance", http.MethodPost, instancesPath, nil, order, 0)
	if err != nil {
		return 0, err
	}
	instance, err := one[Instance]("createInstance", body)
	return int64(instance.InstanceID), err
}

// ReinstallInstance erases an instance and installs an image. userData is a
// cloud-init document and can be empty. Contabo stores userData, so userData
// must not hold a secret.
func (c *Client) ReinstallInstance(ctx context.Context, id int64, imageID, userData string) error {
	in := map[string]string{"imageId": imageID, "defaultUser": "root"}
	if userData != "" {
		in["userData"] = userData
	}
	_, err := c.do(ctx, "reinstallInstance", http.MethodPut, instancePath(id), nil, in)
	return err
}

// StopInstance turns an instance off.
func (c *Client) StopInstance(ctx context.Context, id int64) error {
	_, err := c.do(ctx, "stopInstance", http.MethodPost, instancePath(id)+"/actions/stop", nil, nil)
	return err
}

// CancelInstance cancels an instance at the end of the paid period. An
// instance that is already cancelled is not an error.
func (c *Client) CancelInstance(ctx context.Context, id int64) error {
	_, err := c.do(ctx, "cancelInstance", http.MethodPost, instancePath(id)+"/cancel", nil, struct{}{})
	return ignore(err, func(err error) bool { return hasStatus(err, http.StatusUnprocessableEntity) })
}

func serverSubscriptionPath(tenantID string, id int64) string {
	return "/v1/subscriptions/type/vserver/" + url.PathEscape(tenantID) + "/" + strconv.FormatInt(id, 10)
}

// GetServerSubscription returns the contract of an instance. Contabo does
// not document this call. The Customer Control Panel uses the call.
func (c *Client) GetServerSubscription(ctx context.Context, tenantID string, id int64) (ServerSubscription, error) {
	body, err := c.do(ctx, "getServerSubscription", http.MethodGet, serverSubscriptionPath(tenantID, id), nil, nil)
	if err != nil {
		return ServerSubscription{}, err
	}
	return one[ServerSubscription]("getServerSubscription", body)
}

// RevokeServerCancellation takes back the cancellation of an instance and of
// its add-ons. An instance that is not cancelled is not an error. Contabo
// does not document this call. The Customer Control Panel uses the call.
func (c *Client) RevokeServerCancellation(ctx context.Context, tenantID string, id int64) error {
	_, err := c.do(ctx, "revokeServerCancellation", http.MethodDelete, serverSubscriptionPath(tenantID, id)+"/cancel", nil,
		map[string]bool{"revokeAddons": true})
	return err
}

// AssignPrivateNetwork adds an instance to a private network. The instance
// needs the private networking add-on.
func (c *Client) AssignPrivateNetwork(ctx context.Context, networkID, instanceID int64) error {
	_, err := c.do(ctx, "assignPrivateNetwork", http.MethodPost, networkMemberPath(networkID, instanceID), nil, nil)
	return ignore(err, IsConflict)
}

// UnassignPrivateNetwork removes an instance from a private network.
func (c *Client) UnassignPrivateNetwork(ctx context.Context, networkID, instanceID int64) error {
	_, err := c.do(ctx, "unassignPrivateNetwork", http.MethodDelete, networkMemberPath(networkID, instanceID), nil, nil)
	return ignore(err, IsNotFound)
}

func networkMemberPath(networkID, instanceID int64) string {
	return fmt.Sprintf("%s/%d/instances/%d", privateNetworksPath, networkID, instanceID)
}

// ListFirewalls returns every firewall with its instances.
func (c *Client) ListFirewalls(ctx context.Context) ([]Firewall, error) {
	return list[Firewall](ctx, c, "listFirewalls", firewallsPath, nil)
}

// AssignFirewall protects an instance with a firewall.
func (c *Client) AssignFirewall(ctx context.Context, firewallID string, instanceID int64) error {
	_, err := c.do(ctx, "assignFirewall", http.MethodPost, firewallMemberPath(firewallID, instanceID), nil, nil)
	return ignore(err, IsConflict)
}

// UnassignFirewall removes the firewall from an instance.
func (c *Client) UnassignFirewall(ctx context.Context, firewallID string, instanceID int64) error {
	_, err := c.do(ctx, "unassignFirewall", http.MethodDelete, firewallMemberPath(firewallID, instanceID), nil, nil)
	return ignore(err, IsNotFound)
}

func firewallMemberPath(firewallID string, instanceID int64) string {
	return firewallsPath + "/" + url.PathEscape(firewallID) + "/instances/" + strconv.FormatInt(instanceID, 10)
}

// ignore returns nil when err matches.
func ignore(err error, matches func(error) bool) error {
	if err != nil && matches(err) {
		return nil
	}
	return err
}
