package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	wipeReset     = "reset"
	wipeReinstall = "reinstall"
	wipeDone      = "done"

	wipeGrace = 2 * time.Minute

	maintenanceEvery = 10 * time.Minute
	orphanAge        = time.Hour
)

// release gives the server of a deleted machine back to the pool: wipe,
// delete the node, leave the network, cancel, and mark the server as free.
// The server becomes free last, so no other cluster can claim the server
// while the provider still works on the server.
func (r *Reconciler) release(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	if m.Status.InstanceID == 0 {
		if m.Status.OrderedAt == nil {
			return 0, r.finish(ctx, m)
		}
		id, waiting, err := r.searchOrder(ctx, m)
		switch {
		case err != nil:
			return 0, err
		case id == 0 && waiting:
			return 30 * time.Second, nil
		case id == 0:
			return 0, r.finish(ctx, m)
		}
		m.Status.InstanceID, m.Status.ClaimToken = id, orderName(m)
		if err := r.save(ctx, m); err != nil {
			return 0, err
		}
	}
	id := m.Status.InstanceID
	i, err := r.owned(ctx, m)
	if errors.Is(err, errNotVisible) {
		return 30 * time.Second, nil
	}
	if errors.Is(err, errGone) && ordered(m) && r.since(m.Status.OrderedAt) < 24*time.Hour {
		// The machine remembers the order for the limit orders.maxPerDay.
		return 30 * time.Minute, r.deleteNode(ctx, m.Status.NodeName)
	}
	if errors.Is(err, errGone) || errors.Is(err, errLost) {
		if errors.Is(err, errLost) {
			if err := r.pool().removeTag(ctx, id, clusterTag(r.Config.Cluster)); err != nil {
				return 0, err
			}
		}
		if err := r.deleteNode(ctx, m.Status.NodeName); err != nil {
			return 0, err
		}
		return 0, r.finish(ctx, m)
	}
	if err != nil {
		return 0, err
	}
	// The cancellation comes first, so a wipe that does not end cannot cost
	// another month. The claim token still protects the server.
	cancelled := i.Cancelled()
	if r.Config.CancelPolicy == CancelImmediate && !cancelled {
		if err := r.cancel(ctx, id); err != nil {
			log.FromContext(ctx).Error(err, "Could not cancel the server before the wipe. The provider tries again after the wipe", "instance", id)
		} else {
			cancelled = true
		}
	}
	if m.Status.Wipe != wipeDone {
		if wait, err := r.wipe(ctx, m, i); err != nil || wait > 0 {
			return wait, err
		}
	}
	if err := r.deleteNode(ctx, m.Status.NodeName); err != nil {
		return 0, err
	}
	// The next owner adds its own network and firewall.
	if err := r.API.UnassignPrivateNetwork(ctx, r.Config.PrivateNetworkID, id); err != nil {
		return 0, err
	}
	if err := r.API.UnassignFirewall(ctx, r.Config.FirewallID, id); err != nil {
		return 0, err
	}
	// An ordered server can be released before the provider tagged it.
	if strings.HasPrefix(m.Status.ClaimToken, orderPrefix) {
		if err := r.pool().addTag(ctx, id, tagPool); err != nil {
			return 0, err
		}
	}
	if r.Config.CancelPolicy == CancelImmediate && !cancelled {
		if err := r.cancel(ctx, id); err != nil {
			return 0, err
		}
	}
	if m.Status.Installs > 1 && m.Status.Phase != v1alpha1.PhaseReady {
		r.avoid(id) // the next machine should try another server first
	}
	if m.Status.Quarantine {
		err = r.pool().removeTag(ctx, id, clusterTag(r.Config.Cluster))
	} else {
		err = r.markFree(ctx, id)
	}
	if err != nil {
		return 0, err
	}
	releasedTotal.WithLabelValues(m.Spec.NodeGroup).Inc()
	r.event(m, corev1.EventTypeNormal, "ServerReleased", "Gave the server %d back to the pool", id)
	return 0, r.finish(ctx, m)
}

func (r *Reconciler) finish(ctx context.Context, m *v1alpha1.ContaboMachine) error {
	controllerutil.RemoveFinalizer(m, finalizer)
	return client.IgnoreNotFound(r.Client.Update(ctx, m))
}

// wipe removes the secrets of the cluster from the server. A Talos reset
// removes all file systems from the disk and turns the server off. Without a working Talos
// API, the provider reinstalls Ubuntu. A wait of 0 means that the wipe is done.
func (r *Reconciler) wipe(ctx context.Context, m *v1alpha1.ContaboMachine, i contabo.Instance) (time.Duration, error) {
	id := m.Status.InstanceID
	set := func(state string) error {
		log.FromContext(ctx).Info("Wipe", "instance", id, "state", state)
		m.Status.Wipe = state
		m.Status.WipeAt = &metav1.Time{Time: r.Now()}
		return r.save(ctx, m)
	}
	passed := r.since(m.Status.WipeAt)
	switch m.Status.Wipe {
	case "":
		// A server without a configuration has no secret, but Talos can wait in
		// maintenance mode and accept a configuration from anyone. Turning the
		// server off is not enough: Contabo starts a stopped server when the
		// server leaves the private network. The reinstall removes Talos while
		// the firewall still protects the server.
		if m.Status.Configured && r.Talos.CanReset() && i.Status == "running" {
			err := r.Talos.Reset(ctx, i.IPConfig.V4.IP)
			if err == nil {
				return poll, set(wipeReset)
			}
			log.FromContext(ctx).Info("The Talos reset failed. The provider reinstalls the server instead", "instance", id, "error", err.Error())
		}
		return r.wipeByReinstall(ctx, id, set)
	case wipeReset:
		if i.Status == "stopped" {
			return 0, set(wipeDone)
		}
		if passed > resetTimeout {
			return r.wipeByReinstall(ctx, id, set)
		}
		return poll, nil
	case wipeReinstall:
		// Contabo reports "running" before the installation starts. In the live
		// tests, the old system still answered for up to 50 seconds.
		if passed > wipeGrace && i.Status == "running" {
			return 0, set(wipeDone)
		}
		if passed > provisionTimeout {
			r.event(m, corev1.EventTypeWarning, "WipeSlow", "The server %d has the status %q %s after the reinstall. The provider reinstalls the server again", id, i.Status, provisionTimeout)
			return r.wipeByReinstall(ctx, id, set)
		}
		return poll, nil
	}
	return 0, fmt.Errorf("unknown wipe state %q", m.Status.Wipe)
}

func (r *Reconciler) wipeByReinstall(ctx context.Context, id int64, set func(string) error) (time.Duration, error) {
	if err := r.API.ReinstallInstance(ctx, id, r.Config.Install.ImageID, ""); err != nil {
		return 0, err
	}
	return poll, set(wipeReinstall)
}

func (r *Reconciler) cancel(ctx context.Context, id int64) error {
	if err := r.API.CancelInstance(ctx, id); err != nil {
		return err
	}
	i, err := r.API.GetInstance(ctx, id)
	if err != nil {
		return err
	}
	if !i.Cancelled() {
		return fmt.Errorf("the server %d has no cancel date after the cancellation", id)
	}
	cancelledTotal.Inc()
	return r.pool().addTag(ctx, id, tagCancelled)
}

// Start runs the regular work on the pool. Start implements manager.Runnable.
func (r *Reconciler) Start(ctx context.Context) error {
	for {
		if err := r.maintain(ctx); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "Pool maintenance failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(maintenanceEvery):
		}
	}
}

// maintain corrects the tag cas-cancelled, cancels free servers before their
// renewal, and releases servers that nobody uses.
func (r *Reconciler) maintain(ctx context.Context) error {
	if r.Config.DryRun {
		return nil
	}
	r.choose.Lock()
	defer r.choose.Unlock()
	servers, err := r.pool().servers(ctx)
	if err != nil {
		return err
	}
	machines, err := r.machines(ctx)
	if err != nil {
		return err
	}
	used, orders := map[int64]bool{}, map[string]bool{}
	for i := range machines {
		used[machines[i].Status.InstanceID] = true
		orders[orderName(&machines[i])] = true
	}
	seen, inPool := map[int64]time.Time{}, map[int64]bool{}
	var errs []error
	for _, s := range servers {
		inPool[s.id()] = true
		errs = append(errs, r.maintainServer(ctx, s, used[s.id()], seen))
	}
	// An order can make a server after the provider stopped the search.
	instances, err := r.API.ListInstances(ctx)
	errs = append(errs, err)
	for _, i := range instances {
		if id := int64(i.InstanceID); strings.HasPrefix(i.DisplayName, orderPrefix) && !inPool[id] && !used[id] && !orders[i.DisplayName] {
			errs = append(errs, r.orphan(ctx, id, seen))
		}
	}
	r.orphans = seen
	return errors.Join(errs...)
}

func (r *Reconciler) maintainServer(ctx context.Context, s server, used bool, seen map[int64]time.Time) error {
	clusters := s.clusters()
	idle := len(clusters) == 0
	switch {
	case s.Cancelled() && !s.tags[tagCancelled]:
		if err := r.pool().addTag(ctx, s.id(), tagCancelled); err != nil {
			return err
		}
	case !s.Cancelled() && s.tags[tagCancelled]:
		if err := r.pool().removeTag(ctx, s.id(), tagCancelled); err != nil {
			return err
		}
	}
	if used {
		return nil
	}
	if slices.Equal(clusters, []string{r.Config.Cluster}) {
		return r.orphan(ctx, s.id(), seen) // no machine uses the server
	}
	if !idle {
		return nil
	}
	if r.Config.CancelPolicy == CancelBeforeRenewal && !s.Cancelled() && (s.free() || s.tags[tagQuarantine]) {
		return r.cancelBeforeRenewal(ctx, s)
	}
	if s.tags[tagFree] || s.tags[tagQuarantine] {
		return nil
	}

	return r.orphan(ctx, s.id(), seen)
}

// adoptAnnotation holds the id of a server that a machine only releases.
const adoptAnnotation = "autoscaler.contabo.com/adopt"

// orphan handles a server of the pool that no machine and no other cluster
// uses, for example after someone deleted the ContaboMachine objects. After
// one hour, a new machine takes the server and releases the server.
func (r *Reconciler) orphan(ctx context.Context, id int64, seen map[int64]time.Time) error {
	first, known := r.orphans[id]
	if !known {
		first = r.Now()
	}
	seen[id] = first
	if r.Now().Sub(first) < orphanAge {
		return nil
	}
	node := &corev1.Node{}
	switch err := r.Reader.Get(ctx, client.ObjectKey{Name: r.nodeName(id)}, node); {
	case err == nil:
		log.FromContext(ctx).Info("A node of the cluster has no ContaboMachine. The provider leaves the server alone, and the server costs money. Drain and delete the node to release the server", "instance", id, "node", node.Name)
		return nil
	case !apierrors.IsNotFound(err):
		return err
	}
	log.FromContext(ctx).Info("Nobody uses the server. The provider releases the server", "instance", id)
	m := &v1alpha1.ContaboMachine{ObjectMeta: metav1.ObjectMeta{
		Name: fmt.Sprintf("orphan-%d", id), Namespace: r.Namespace, Finalizers: []string{finalizer},
		Annotations: map[string]string{adoptAnnotation: strconv.FormatInt(id, 10)},
	}}
	return client.IgnoreAlreadyExists(r.Client.Create(ctx, m))
}

// adopt claims an orphan and then deletes the machine, so that the normal
// release wipes, cancels and frees the server.
func (r *Reconciler) adopt(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	settle := r.Config.Pool.ClaimSettleTime.Duration
	if m.Status.InstanceID != 0 {
		if passed := r.since(m.Status.PhaseSince); passed < settle {
			return settle - passed, nil
		}
		return 0, client.IgnoreNotFound(r.Client.Delete(ctx, m))
	}
	id, err := strconv.ParseInt(m.Annotations[adoptAnnotation], 10, 64)
	if err != nil {
		return 0, err
	}
	s, inPool, err := r.pool().server(ctx, id)
	if err != nil {
		return 0, err
	}
	if inPool && (s.tags[tagFree] || len(s.clusters()) > 0 && !slices.Equal(s.clusters(), []string{r.Config.Cluster})) {
		return 0, client.IgnoreNotFound(r.Client.Delete(ctx, m)) // another cluster was faster
	}
	m.Status.InstanceID = id
	m.Status.ClaimToken = newToken(r.Config.Cluster, r.Now())
	m.Status.Configured = true // nobody knows, so the server needs a wipe
	m.Status.Quarantine = s.tags[tagQuarantine]
	if err := r.enter(ctx, m, v1alpha1.PhaseClaiming, "claiming a server that nobody uses"); err != nil {
		return 0, err
	}
	if err := r.API.SetDisplayName(ctx, id, m.Status.ClaimToken); err != nil {
		return 0, err
	}
	for _, tag := range []string{tagPool, clusterTag(r.Config.Cluster)} {
		if err := r.pool().addTag(ctx, id, tag); err != nil {
			return 0, err
		}
	}
	return settle, nil
}

func (r *Reconciler) cancelBeforeRenewal(ctx context.Context, s server) error {
	subscription, err := r.API.GetServerSubscription(ctx, s.TenantID, s.id())
	if err != nil {
		return err
	}
	until, err := subscription.PaidUntil()
	if err != nil {
		return err
	}
	if until.Sub(r.Now()) > r.Config.RenewalMargin.Duration {
		return nil
	}
	if age, ok := tokenAge(s.DisplayName, r.Now()); ok && age < freshClaim {
		return nil
	}
	// Another cluster can claim the server while this pass runs.
	now, ok, err := r.pool().server(ctx, s.id())
	if err != nil || !ok || len(now.clusters()) > 0 || now.DisplayName != s.DisplayName {
		return err
	}
	log.FromContext(ctx).Info("Cancelling the free server before its renewal", "instance", s.id(), "paidUntil", until)
	return r.cancel(ctx, s.id())
}
