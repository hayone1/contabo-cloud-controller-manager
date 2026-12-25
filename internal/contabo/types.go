package contabo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Number is a JSON number that the API may send as an integer, a float or
// null. It is always stored as a whole number; null becomes 0.
type Number int64

// UnmarshalJSON implements json.Unmarshaler.
func (n *Number) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*n = 0
		return nil
	}
	// Some APIs quote numbers. Accept that too.
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		b = []byte(s)
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil {
		return fmt.Errorf("contabo: invalid number %q: %w", b, err)
	}
	if f > math.MaxInt64 || f < math.MinInt64 {
		return fmt.Errorf("contabo: number %q out of range", b)
	}
	*n = Number(f)
	return nil
}

type pagination struct {
	Size          Number `json:"size"`
	TotalElements Number `json:"totalElements"`
	TotalPages    Number `json:"totalPages"`
	Page          Number `json:"page"`
}

// Instance is a VPS or a VDS of the account.
type Instance struct {
	TenantID    string   `json:"tenantId"`
	InstanceID  Number   `json:"instanceId"`
	Name        string   `json:"name"`
	DisplayName string   `json:"displayName"`
	Region      string   `json:"region"`
	DataCenter  string   `json:"dataCenter"`
	ProductID   string   `json:"productId"`
	Status      string   `json:"status"`
	IPConfig    IPConfig `json:"ipConfig"`
	// CreatedDate is an RFC 3339 time.
	CreatedDate string `json:"createdDate"`
	// CancelDate is the day on which Contabo deletes the instance, for
	// example 2027-01-24. The date is empty when the instance is not cancelled.
	CancelDate *string `json:"cancelDate"`
}

// Cancelled reports whether the instance has a cancel date.
func (i Instance) Cancelled() bool { return i.CancelDate != nil && *i.CancelDate != "" }

// IPConfig holds the main public addresses of an instance.
type IPConfig struct {
	V4 struct {
		IP          string `json:"ip"`
		Gateway     string `json:"gateway"`
		NetmaskCIDR Number `json:"netmaskCidr"`
	} `json:"v4"`
	V6 struct {
		IP string `json:"ip"`
	} `json:"v6"`
}

// PrivateNetwork is a private network and its member instances.
type PrivateNetwork struct {
	PrivateNetworkID Number                 `json:"privateNetworkId"`
	Name             string                 `json:"name"`
	CIDR             string                 `json:"cidr"`
	Instances        []PrivateNetworkMember `json:"instances"`
}

// PrivateNetworkMember is an instance in a private network.
type PrivateNetworkMember struct {
	InstanceID Number `json:"instanceId"`
	// Status is "ok", or "reinstall" when the instance needs a new
	// installation before the private interface works.
	Status          string `json:"status"`
	PrivateIPConfig struct {
		V4 []struct {
			IP string `json:"ip"`
		} `json:"v4"`
	} `json:"privateIpConfig"`
}

// LoadBalancer is a load balancer of Contabo Labs. Contabo does not
// document this API yet; the fields come from the live API (December 2026).
type LoadBalancer struct {
	TenantID            string               `json:"tenantId"`
	CustomerID          string               `json:"customerId"`
	ID                  string               `json:"id"`
	Name                string               `json:"name"`
	Region              string               `json:"region"`
	IPv4                string               `json:"ipv4"`
	Protocol            string               `json:"protocol"`
	Port                int                  `json:"port"`
	Algorithm           string               `json:"algorithm"`
	Hostnames           []string             `json:"hostnames,omitempty"`
	RedirectHTTPToHTTPS *bool                `json:"redirectHttpToHttps,omitempty"`
	Servers             []LoadBalancerServer `json:"servers"`
	Status              string               `json:"status"`
	Revision            int                  `json:"revision"`
	CreatedAt           string               `json:"createdAt"`
	SubscriptionID      string               `json:"subscriptionId"`
	CancelDate          *string              `json:"cancelDate"`
}

// Canceled reports whether the load balancer has a cancel date.
func (lb LoadBalancer) Canceled() bool { return lb.CancelDate != nil && *lb.CancelDate != "" }

// LoadBalancerServer is a backend of a load balancer: the main IPv4 address
// of a server of the account and a port.
type LoadBalancerServer struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// LoadBalancerConfig is the body of a create or an update. The API replaces
// the whole configuration with every update.
type LoadBalancerConfig struct {
	Name                string               `json:"name,omitempty"`
	Region              string               `json:"region,omitempty"`
	Protocol            string               `json:"protocol"`
	Port                int                  `json:"port,omitempty"`
	Algorithm           string               `json:"algorithm,omitempty"`
	Hostnames           []string             `json:"hostnames,omitempty"`
	RedirectHTTPToHTTPS *bool                `json:"redirectHttpToHttps,omitempty"`
	Servers             []LoadBalancerServer `json:"servers"`
	AcceptedConditions  *AcceptedConditions  `json:"acceptedConditions,omitempty"`
	// Revision is required on update: the revision that the change is
	// based on. The API refuses an update of an older revision.
	Revision int `json:"revision,omitempty"`
}

// AcceptedConditions accepts the no-SLA notice of Contabo Labs and the
// general terms. The API does not create a load balancer without it.
type AcceptedConditions struct {
	NoSLA bool `json:"noSla"`
	Terms bool `json:"terms"`
}

// Load balancer statuses.
const (
	StatusPending       = "pending"
	StatusWaitingForDNS = "waiting_for_dns"
	StatusActive        = "active"
	StatusSuspended     = "suspended"
)
