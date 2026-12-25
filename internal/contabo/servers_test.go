package contabo

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"t","token_type":"Bearer","expires_in":300}`)
	})
	mux.HandleFunc("/v1/", handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	c, err := New(Options{APIURL: server.URL, AuthURL: server.URL + "/token", MaxRetries: 3, BaseBackoff: time.Millisecond, RateLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// An order costs money. A retry after a server error could buy 2 servers.
func TestCreateInstanceIsNeverSentTwice(t *testing.T) {
	var orders, reads atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			orders.Add(1)
		} else {
			reads.Add(1)
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := c.CreateInstance(t.Context(), InstanceOrder{}); err == nil || orders.Load() != 1 {
		t.Errorf("error %v, %d orders", err, orders.Load())
	}
	if _, err := c.GetInstance(t.Context(), 1); err == nil || reads.Load() != 4 {
		t.Errorf("a read must still retry: %d requests", reads.Load())
	}
}

func TestServerCalls(t *testing.T) {
	var got []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
		switch {
		case strings.Contains(r.URL.Path, "/tags/") && r.Method == http.MethodPost, strings.Contains(r.URL.Path, "/firewalls/"):
			w.WriteHeader(http.StatusConflict)
		case strings.Contains(r.URL.Path, "/tags/"), strings.Contains(r.URL.Path, "/private-networks/"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/cancel") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusUnprocessableEntity)
		case strings.HasPrefix(r.URL.Path, "/v1/subscriptions/type/") && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"data":[{"subscriptionId":"vserver-5","chargedThroughDate":"2027-01-24T11:00:00.000Z"}]}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := t.Context()
	for name, err := range map[string]error{
		"tag again":       c.AssignTag(ctx, 7, 5),
		"untag again":     c.UnassignTag(ctx, 7, 5),
		"firewall again":  c.AssignFirewall(ctx, "fw", 5),
		"leave again":     c.UnassignPrivateNetwork(ctx, 9, 5),
		"cancel again":    c.CancelInstance(ctx, 5),
		"revoke":          c.RevokeServerCancellation(ctx, "INT", 5),
		"set the name":    c.SetDisplayName(ctx, 5, "cas-a"),
		"reinstall plain": c.ReinstallInstance(ctx, 5, "img", ""),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, want := range []string{
		`DELETE /v1/subscriptions/type/vserver/INT/5/cancel {"revokeAddons":true}`,
		`POST /v1/compute/instances/5/cancel {}`,
		`PATCH /v1/compute/instances/5 {"displayName":"cas-a"}`,
		`PUT /v1/compute/instances/5 {"defaultUser":"root","imageId":"img"}`,
	} {
		found := false
		for _, g := range got {
			found = found || g == want
		}
		if !found {
			t.Errorf("no request %s in %v", want, got)
		}
	}
	sub, err := c.GetServerSubscription(ctx, "INT", 5)
	if err != nil {
		t.Fatal(err)
	}
	if until, err := sub.PaidUntil(); err != nil || until.Format(time.DateOnly) != "2027-01-24" {
		t.Errorf("%v %v", until, err)
	}
}
