package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/contabo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	finalizer = "autoscaler.contabo.com/release"

	maxInstalls = 3
	// installGrace is how long the old system can still answer after
	// Contabo accepted a reinstall.
	installGrace     = 45 * time.Second
	installTimeout   = 20 * time.Minute
	joinTimeout      = 15 * time.Minute
	provisionTimeout = 30 * time.Minute
	// orderSearch is how long the provider looks for a server after an
	// order without a clear answer, before the provider orders again.
	orderSearch  = 15 * time.Minute
	resetTimeout = 10 * time.Minute
	// stuckTimeout is how long a server may stay in one phase with errors.
	stuckTimeout = time.Hour
	// skipTime keeps the provider away from a server that did not work.
	skipTime = 24 * time.Hour
	// revokeTimeout is how long the provider tries to revoke a cancellation.
	revokeTimeout = 10 * time.Minute
	readyCheck    = 5 * time.Minute
	poll          = 10 * time.Second
)

// Error codes for the Cluster Autoscaler.
const (
	codeNoServer      = "NoFreeServer"
	codeOrderRefused  = "OrderRefused"
	codeDryRun        = "DryRun"
	codeInstallFailed = "InstallFailed"
)

var (
	errGone = errors.New("the instance does not exist any more")
	errLost = errors.New("the claim token on the instance changed")
	// errNotVisible is not a loss: Contabo confirmed the order.
	errNotVisible = errors.New("the ordered server is not visible yet")
)

// Reconciler moves each ContaboMachine through its phases. Every step can
// run again after a crash.
type Reconciler struct {
	Client client.Client
	// Reader reads from the API server without a cache. An old status could
	// make the provider order a second server.
	Reader     client.Reader
	API        API
	Talos      Talos
	Config     *Config
	BaseConfig []byte // the worker configuration of the cluster, a secret
	Namespace  string
	Events     events.EventRecorder
	Now        func() time.Time

	// choose serializes the choice of a server, so that two machines never
	// choose the same server.
	choose sync.Mutex
	skip   map[int64]time.Time
	// orphans holds the time when the provider first saw a server that no
	// machine and no other cluster uses.
	orphans map[int64]time.Time
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// A change of the status must not start the next step at once. An
		// error message in the status would otherwise skip the waiting time
		// between two tries. The deletion of a machine changes the generation.
		For(&v1alpha1.ContaboMachine{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		Complete(r)
}

func (r *Reconciler) pool() *pool { return &pool{api: r.API} }

func (r *Reconciler) event(m *v1alpha1.ContaboMachine, kind, reason, format string, args ...any) {
	r.Events.Eventf(m, nil, kind, reason, reason, format, args...)
}

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	m := &v1alpha1.ContaboMachine{}
	if err := r.Reader.Get(ctx, req.NamespacedName, m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	wait, err := r.step(ctx, m)
	if err != nil && r.stuck(m) {
		return ctrl.Result{}, r.fail(ctx, m, codeInstallFailed, fmt.Sprintf("the server %d made no progress for %s: %s", m.Status.InstanceID, stuckTimeout, err.Error()))
	}
	if err != nil {
		// Keep the reason where the owner can see it. The phase stays.
		if msg := err.Error(); m.Status.Message != msg && m.Status.Phase != v1alpha1.PhaseFailed {
			m.Status.Message = msg
			if saveErr := r.save(ctx, m); saveErr != nil {
				log.FromContext(ctx).Info("Could not save the error in the status", "error", saveErr.Error())
			}
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// stuck reports whether the machine must give up. The Cluster Autoscaler
// deletes a slow node only above the minimum size of the group.
func (r *Reconciler) stuck(m *v1alpha1.ContaboMachine) bool {
	return m.DeletionTimestamp.IsZero() && (m.Status.Phase == v1alpha1.PhasePreparing || m.Status.Phase == v1alpha1.PhaseInstalling) &&
		r.since(m.Status.PhaseSince) > stuckTimeout
}

func (r *Reconciler) step(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	if r.Config.DryRun && (m.Status.InstanceID != 0 || m.Status.OrderedAt != nil) {
		return readyCheck, nil // a machine from the time before the dry run
	}
	if !m.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(m, finalizer) {
			return 0, nil
		}
		return r.release(ctx, m)
	}
	if m.Status.Phase == v1alpha1.PhaseFailed {
		return 0, nil // the Cluster Autoscaler deletes the machine
	}
	if m.Annotations[adoptAnnotation] != "" {
		return r.adopt(ctx, m)
	}
	group := r.Config.Group(m.Spec.NodeGroup)
	if group == nil && m.Status.Phase != v1alpha1.PhaseJoining && m.Status.Phase != v1alpha1.PhaseReady {
		// The Cluster Autoscaler does not know the group any more, so the
		// Cluster Autoscaler never deletes the machine. A running node stays.
		return 0, client.IgnoreNotFound(r.Client.Delete(ctx, m))
	}
	switch m.Status.Phase {
	case v1alpha1.PhasePending:
		return r.pending(ctx, m, group)
	case v1alpha1.PhaseClaiming:
		return r.claiming(ctx, m)
	case v1alpha1.PhasePreparing:
		return r.preparing(ctx, m)
	case v1alpha1.PhaseInstalling:
		return r.installing(ctx, m, group)
	case v1alpha1.PhaseJoining:
		return r.joining(ctx, m, group)
	case v1alpha1.PhaseReady:
		return r.ready(ctx, m)
	default:
		return 0, fmt.Errorf("unknown phase %q", m.Status.Phase)
	}
}

func (r *Reconciler) save(ctx context.Context, m *v1alpha1.ContaboMachine) error {
	return r.Client.Status().Update(ctx, m)
}

func (r *Reconciler) enter(ctx context.Context, m *v1alpha1.ContaboMachine, phase v1alpha1.Phase, message string) error {
	log.FromContext(ctx).Info("Phase change", "from", m.Status.Phase, "to", phase, "instance", m.Status.InstanceID, "message", message)
	m.Status.Phase = phase
	m.Status.PhaseSince = &metav1.Time{Time: r.Now()}
	m.Status.Message = message
	return r.save(ctx, m)
}

func (r *Reconciler) fail(ctx context.Context, m *v1alpha1.ContaboMachine, code, message string) error {
	m.Status.ErrorCode = code
	r.event(m, corev1.EventTypeWarning, code, "%s", message)
	return r.enter(ctx, m, v1alpha1.PhaseFailed, message)
}

func (r *Reconciler) since(t *metav1.Time) time.Duration {
	if t == nil {
		return 0
	}
	return r.Now().Sub(t.Time)
}

func (r *Reconciler) machines(ctx context.Context) ([]v1alpha1.ContaboMachine, error) {
	list := &v1alpha1.ContaboMachineList{}
	err := r.Reader.List(ctx, list, client.InNamespace(r.Namespace))
	return list.Items, err
}

// pending finds a server: a free server without a cancel date, then a free
// cancelled server, then a new server.
func (r *Reconciler) pending(ctx context.Context, m *v1alpha1.ContaboMachine, g *NodeGroup) (time.Duration, error) {
	r.choose.Lock()
	defer r.choose.Unlock()

	if m.Status.OrderedAt != nil {
		return r.findOrder(ctx, m)
	}
	servers, err := r.pool().servers(ctx)
	if err != nil {
		return 0, err
	}
	machines, err := r.machines(ctx)
	if err != nil {
		return 0, err
	}
	best := r.best(servers, machines, g)
	if best == nil {
		return r.order(ctx, m, g, servers, machines)
	}
	if r.Config.DryRun {
		return 0, r.fail(ctx, m, codeDryRun, fmt.Sprintf("dry run: the provider would claim the server %d (cancelled: %t)", best.id(), best.Cancelled()))
	}

	m.Status.InstanceID = best.id()
	m.Status.ClaimToken = newToken(r.Config.Cluster, r.Now())
	if err := r.enter(ctx, m, v1alpha1.PhaseClaiming, "claiming the server"); err != nil {
		return 0, err
	}
	if err := r.API.SetDisplayName(ctx, best.id(), m.Status.ClaimToken); err != nil {
		return 0, err
	}
	if err := r.pool().addTag(ctx, best.id(), clusterTag(r.Config.Cluster)); err != nil {
		return 0, err
	}
	// The waiting time starts after the last write.
	return r.Config.Pool.ClaimSettleTime.Duration, r.enter(ctx, m, v1alpha1.PhaseClaiming, "waiting for other claims")
}

func (r *Reconciler) best(servers []server, machines []v1alpha1.ContaboMachine, g *NodeGroup) *server {
	taken := map[int64]bool{}
	for i := range machines {
		taken[machines[i].Status.InstanceID] = true
	}
	now := r.Now()
	var best *server
	var bestLeft time.Duration
	for i := range servers {
		s := &servers[i]
		if !s.free() || taken[s.id()] || s.ProductID != g.ProductID || s.Region != r.Config.Region || now.Before(r.skip[s.id()]) {
			continue
		}
		if s.Status != "running" && s.Status != "stopped" {
			continue
		}
		if age, ok := tokenAge(s.DisplayName, now); ok && age < freshClaim {
			continue
		}
		left, cancelled := remaining(s.Instance, now)
		if !cancelled {
			return s
		}
		if left >= r.Config.Pool.MinRemainingTime.Duration && (best == nil || left > bestLeft) {
			best, bestLeft = s, left
		}
	}
	return best
}

func orderName(m *v1alpha1.ContaboMachine) string { return orderPrefix + string(m.UID) }

// order buys a server when the limits of the owner allow the order.
func (r *Reconciler) order(ctx context.Context, m *v1alpha1.ContaboMachine, g *NodeGroup, servers []server, machines []v1alpha1.ContaboMachine) (time.Duration, error) {
	noServer := func(reason string) (time.Duration, error) {
		return 0, r.fail(ctx, m, codeNoServer, fmt.Sprintf("no free server with the product %s in %s, and %s", g.ProductID, r.Config.Region, reason))
	}
	o := r.Config.Orders
	if !o.Enabled {
		return noServer("orders are off")
	}
	instances, err := r.API.ListInstances(ctx)
	if err != nil {
		return 0, err
	}
	inPool := map[int64]bool{}
	for _, s := range servers {
		inPool[s.id()] = true
	}
	total, today := 0, 0
	listed := map[int64]bool{}
	for _, i := range instances {
		listed[int64(i.InstanceID)] = true
		if !inPool[int64(i.InstanceID)] && !strings.HasPrefix(i.DisplayName, orderPrefix) {
			continue
		}
		total++
		if created, err := time.Parse(time.RFC3339, i.CreatedDate); err != nil || r.Now().Sub(created) < 24*time.Hour {
			today++
		}
	}
	for i := range machines { // orders that the list does not show yet
		if s := machines[i].Status; s.OrderedAt != nil && !listed[s.InstanceID] && r.since(s.OrderedAt) < 24*time.Hour {
			total++
			today++
		}
	}
	if total >= r.Config.Pool.MaxServers {
		return noServer(fmt.Sprintf("the pool already has %d servers (pool.maxServers is %d)", total, r.Config.Pool.MaxServers))
	}
	if today >= o.MaxPerDay {
		return noServer(fmt.Sprintf("the provider already ordered %d servers in 24 hours (orders.maxPerDay is %d)", today, o.MaxPerDay))
	}
	if r.Config.DryRun {
		return 0, r.fail(ctx, m, codeDryRun, fmt.Sprintf("dry run: the provider would buy 1 server with the product %s", g.ProductID))
	}

	// The time is saved before the order. After a crash, the provider looks
	// for the server before the provider orders again.
	m.Status.OrderedAt = &metav1.Time{Time: r.Now()}
	m.Status.Message = "ordering a server"
	if err := r.save(ctx, m); err != nil {
		return 0, err
	}
	body := contabo.InstanceOrder{
		ImageID: r.Config.Install.ImageID, ProductID: g.ProductID, Region: r.Config.Region,
		Period: o.Period, DisplayName: orderName(m), DefaultUser: "root",
	}
	body.AddOns.AddOnsIDs = []contabo.AddOnQuantity{{ID: privateNetworkAddOn(g.ProductID), Quantity: 1}}
	id, err := r.API.CreateInstance(ctx, body)
	if err != nil {
		if apiErr, ok := errors.AsType[*contabo.APIError](err); ok && apiErr.StatusCode < 500 {
			// Contabo refused the order, so no server exists.
			m.Status.OrderedAt = nil
			if apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusUnauthorized {
				return 0, errors.Join(err, r.save(ctx, m))
			}
			return 0, r.fail(ctx, m, codeOrderRefused, err.Error())
		}
		log.FromContext(ctx).Error(err, "The order has no clear answer. The provider looks for the server before the provider orders again")
		return 30 * time.Second, nil
	}
	ordersTotal.WithLabelValues(g.Name).Inc()
	r.event(m, corev1.EventTypeNormal, "ServerOrdered", "Bought the server %d with the product %s for %d month(s)", id, g.ProductID, o.Period)
	return r.adoptOrder(ctx, m, id)
}

func (r *Reconciler) adoptOrder(ctx context.Context, m *v1alpha1.ContaboMachine, id int64) (time.Duration, error) {
	m.Status.InstanceID = id
	m.Status.ClaimToken = orderName(m)
	return poll, r.enter(ctx, m, v1alpha1.PhasePreparing, "waiting for the new server")
}

// searchOrder looks for the server of an order. waiting is true while the
// server can still appear.
func (r *Reconciler) searchOrder(ctx context.Context, m *v1alpha1.ContaboMachine) (id int64, waiting bool, err error) {
	instances, err := r.API.ListInstances(ctx)
	if err != nil {
		return 0, true, err
	}
	for _, i := range instances {
		if i.DisplayName == orderName(m) {
			return int64(i.InstanceID), false, nil
		}
	}
	return 0, r.since(m.Status.OrderedAt) < orderSearch, nil
}

func (r *Reconciler) findOrder(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	id, waiting, err := r.searchOrder(ctx, m)
	switch {
	case err != nil:
		return 0, err
	case id != 0:
		return r.adoptOrder(ctx, m, id)
	case waiting:
		return 30 * time.Second, nil
	}
	m.Status.OrderedAt = nil
	m.Status.Message = "the order did not make a server"
	return time.Second, r.save(ctx, m)
}

// owned reads the instance and checks that the instance still belongs to the
// machine. Every step that changes the server calls owned first.
func (r *Reconciler) owned(ctx context.Context, m *v1alpha1.ContaboMachine) (contabo.Instance, error) {
	i, err := r.API.GetInstance(ctx, m.Status.InstanceID)
	if contabo.IsNotFound(err) {
		return i, r.confirmGone(ctx, m)
	}
	if err != nil {
		return i, err
	}
	if m.Status.ClaimToken != "" && i.DisplayName == m.Status.ClaimToken {
		return i, nil
	}
	if strings.HasPrefix(i.DisplayName, tokenPrefix) {
		return i, errLost
	}
	// A person can rename a server in the control panel. The tags then
	// still show the owner.
	s, ok, err := r.pool().server(ctx, m.Status.InstanceID)
	if err != nil {
		return i, err
	}
	if !ok || s.tags[tagFree] || !slices.Equal(s.clusters(), []string{r.Config.Cluster}) {
		return i, errLost
	}
	log.FromContext(ctx).Info("Someone renamed the server. The provider restores the claim token", "instance", s.id(), "name", i.DisplayName)
	return i, r.API.SetDisplayName(ctx, s.id(), m.Status.ClaimToken)
}

// confirmGone checks an answer "not found" against the list of all instances.
// A wrong answer would make the provider forget a server that costs money.
func (r *Reconciler) confirmGone(ctx context.Context, m *v1alpha1.ContaboMachine) error {
	instances, err := r.API.ListInstances(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(instances, func(i contabo.Instance) bool { return int64(i.InstanceID) == m.Status.InstanceID }) {
		return fmt.Errorf("contabo lists the server %d but does not find the server", m.Status.InstanceID)
	}
	if ordered(m) && r.since(m.Status.OrderedAt) < orderSearch {
		return errNotVisible
	}
	return errGone
}

// ordered reports whether Contabo confirmed an order for the machine.
func ordered(m *v1alpha1.ContaboMachine) bool {
	return m.Status.OrderedAt != nil && strings.HasPrefix(m.Status.ClaimToken, orderPrefix)
}

// again gives up the server and starts from the beginning.
func (r *Reconciler) again(ctx context.Context, m *v1alpha1.ContaboMachine, reason string) (time.Duration, error) {
	m.Status = v1alpha1.ContaboMachineStatus{}
	return time.Second, r.enter(ctx, m, v1alpha1.PhasePending, reason)
}

// lost handles an instance that is gone or that another cluster took.
func (r *Reconciler) lost(ctx context.Context, m *v1alpha1.ContaboMachine, cause error) (time.Duration, error) {
	if errors.Is(cause, errNotVisible) {
		return 30 * time.Second, nil
	}
	if errors.Is(cause, errLost) {
		if err := r.pool().removeTag(ctx, m.Status.InstanceID, clusterTag(r.Config.Cluster)); err != nil {
			return 0, err
		}
	} else if !errors.Is(cause, errGone) {
		return 0, cause
	} else if ordered(m) {
		// A new try could buy a second server, so the machine keeps the time
		// of the order and gives up.
		return 0, r.fail(ctx, m, codeOrderRefused, fmt.Sprintf("the ordered server %d disappeared", m.Status.InstanceID))
	}
	return r.again(ctx, m, cause.Error())
}

func (r *Reconciler) claiming(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	settle := r.Config.Pool.ClaimSettleTime.Duration
	if passed := r.since(m.Status.PhaseSince); passed < settle {
		return settle - passed, nil
	}
	s, ok, err := r.pool().server(ctx, m.Status.InstanceID)
	if err != nil {
		return 0, err
	}
	switch {
	case !ok:
		return r.lost(ctx, m, errGone)
	case s.DisplayName == m.Status.ClaimToken && s.free():
		// The provider wrote the name, but the tag failed.
		if err := r.pool().addTag(ctx, s.id(), clusterTag(r.Config.Cluster)); err != nil {
			return 0, err
		}
		return settle, r.enter(ctx, m, v1alpha1.PhaseClaiming, "waiting for other claims")
	case s.DisplayName != m.Status.ClaimToken || s.tags[tagQuarantine] || !s.tags[clusterTag(r.Config.Cluster)]:
		return r.lost(ctx, m, errLost)
	case len(s.clusters()) > 1:
		// The token is ours, so the other cluster lost and removes its tag.
		if r.since(m.Status.PhaseSince) < 5*settle+time.Minute {
			return settle, nil
		}
		return r.lost(ctx, m, errLost)
	}
	if err := r.pool().removeTag(ctx, s.id(), tagFree); err != nil {
		return 0, err
	}
	reusedTotal.WithLabelValues(m.Spec.NodeGroup).Inc()
	r.event(m, corev1.EventTypeNormal, "ServerClaimed", "Claimed the free server %d", s.id())
	return time.Second, r.enter(ctx, m, v1alpha1.PhasePreparing, "preparing the server")
}

func (r *Reconciler) preparing(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	i, err := r.owned(ctx, m)
	if err != nil {
		return r.lost(ctx, m, err)
	}
	id := m.Status.InstanceID
	if strings.HasPrefix(m.Status.ClaimToken, orderPrefix) {
		for _, tag := range []string{tagPool, clusterTag(r.Config.Cluster)} {
			if err := r.pool().addTag(ctx, id, tag); err != nil {
				return 0, err
			}
		}
	}
	if i.Cancelled() {
		if err := r.revoke(ctx, i); err != nil {
			// Giving up too early could make the provider buy a server.
			if contabo.IsTemporary(err) && r.since(m.Status.PhaseSince) < revokeTimeout {
				return 0, err
			}
			log.FromContext(ctx).Error(err, "Could not revoke the cancellation. The provider skips the server", "instance", id)
			return r.giveBack(ctx, m)
		}
	}
	if (i.Status != "running" && i.Status != "stopped") || i.IPConfig.V4.IP == "" {
		if r.since(m.Status.PhaseSince) > provisionTimeout {
			return 0, r.fail(ctx, m, codeInstallFailed, fmt.Sprintf("the server %d has the status %q after %s", id, i.Status, provisionTimeout))
		}
		return poll, nil
	}
	changed, err := r.network(ctx, id)
	if err != nil {
		return 0, err
	}
	if changed {
		return 5 * time.Second, nil // check the result before the installation
	}
	// A node object from an earlier life of the server would look ready.
	if err := r.deleteNode(ctx, r.nodeName(id)); err != nil {
		return 0, err
	}
	schematicID, err := r.schematicID(ctx, i)
	if err != nil {
		return 0, err
	}
	if err := r.API.ReinstallInstance(ctx, id, r.Config.Install.ImageID, r.Config.userData(schematicID)); err != nil {
		return 0, err
	}
	m.Status.Installs++
	return installGrace, r.enter(ctx, m, v1alpha1.PhaseInstalling, "installing Talos")
}

func (r *Reconciler) schematicID(ctx context.Context, i contabo.Instance) (string, error) {
	schematic, err := r.Config.schematic(i)
	if err != nil {
		return "", err
	}
	return r.Talos.Schematic(ctx, schematic)
}

func (r *Reconciler) revoke(ctx context.Context, i contabo.Instance) error {
	id := int64(i.InstanceID)
	if err := r.API.RevokeServerCancellation(ctx, i.TenantID, id); err != nil {
		return err
	}
	after, err := r.API.GetInstance(ctx, id)
	if err != nil {
		return err
	}
	if after.Cancelled() {
		return fmt.Errorf("the server %d still has the cancel date %s after the revoke", id, *after.CancelDate)
	}
	revokedTotal.Inc()
	return r.pool().removeTag(ctx, id, tagCancelled)
}

// avoid keeps the provider away from a server for some time.
func (r *Reconciler) avoid(id int64) {
	r.choose.Lock()
	defer r.choose.Unlock()
	if r.skip == nil {
		r.skip = map[int64]time.Time{}
	}
	r.skip[id] = r.Now().Add(skipTime)
}

// giveBack returns a claimed server that the provider did not change.
func (r *Reconciler) giveBack(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	r.avoid(m.Status.InstanceID)
	if r.Config.CancelPolicy == CancelImmediate {
		// A revoke that seemed to fail can still have an effect.
		if err := r.cancel(ctx, m.Status.InstanceID); err != nil {
			return 0, err
		}
	}
	if err := r.markFree(ctx, m.Status.InstanceID); err != nil {
		return 0, err
	}
	return r.again(ctx, m, "the cancellation of the last server could not be revoked")
}

func (r *Reconciler) markFree(ctx context.Context, id int64) error {
	if err := r.pool().addTag(ctx, id, tagFree); err != nil {
		return err
	}
	if err := r.API.SetDisplayName(ctx, id, fmt.Sprintf("cas-free-%d", id)); err != nil {
		return err
	}
	return r.pool().removeTag(ctx, id, clusterTag(r.Config.Cluster))
}

// network puts the server into the private network and behind the firewall of
// the cluster, and nowhere else. changed is true until the API shows the
// wanted state.
func (r *Reconciler) network(ctx context.Context, id int64) (changed bool, err error) {
	firewalls, err := r.API.ListFirewalls(ctx)
	if err != nil {
		return false, err
	}
	known, protected := false, false
	for _, f := range firewalls {
		known = known || (f.FirewallID == r.Config.FirewallID && f.Status == "active")
		for _, s := range f.InstanceStatus {
			if int64(s.InstanceID) != id {
				continue
			}
			if f.FirewallID == r.Config.FirewallID {
				protected = s.Status == "ok"
				continue
			}
			changed = true
			if err := r.API.UnassignFirewall(ctx, f.FirewallID, id); err != nil {
				return true, err
			}
		}
	}
	if !known {
		return false, fmt.Errorf("the firewall %s does not exist or is not active", r.Config.FirewallID)
	}
	if !protected {
		changed = true
		if err := r.API.AssignFirewall(ctx, r.Config.FirewallID, id); err != nil {
			return true, err
		}
	}
	networks, err := r.API.ListPrivateNetworks(ctx)
	if err != nil {
		return false, err
	}
	member := false
	for _, n := range networks {
		for _, i := range n.Instances {
			if int64(i.InstanceID) != id {
				continue
			}
			if int64(n.PrivateNetworkID) == r.Config.PrivateNetworkID {
				member = true
				continue
			}
			changed = true
			if err := r.API.UnassignPrivateNetwork(ctx, int64(n.PrivateNetworkID), id); err != nil {
				return true, err
			}
		}
	}
	if !member {
		return true, r.API.AssignPrivateNetwork(ctx, r.Config.PrivateNetworkID, id)
	}
	return changed, nil
}

func (r *Reconciler) privateAddress(ctx context.Context, id int64) (netip.Prefix, error) {
	networks, err := r.API.ListPrivateNetworks(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	for _, n := range networks {
		if int64(n.PrivateNetworkID) != r.Config.PrivateNetworkID {
			continue
		}
		cidr, err := netip.ParsePrefix(n.CIDR)
		if err != nil {
			return netip.Prefix{}, err
		}
		for _, i := range n.Instances {
			if int64(i.InstanceID) == id && len(i.PrivateIPConfig.V4) > 0 {
				addr, err := netip.ParseAddr(i.PrivateIPConfig.V4[0].IP)
				return netip.PrefixFrom(addr, cidr.Bits()), err
			}
		}
	}
	return netip.Prefix{}, fmt.Errorf("the server %d has no address in the private network %d", id, r.Config.PrivateNetworkID)
}

func (r *Reconciler) nodeName(id int64) string {
	return fmt.Sprintf("cas-%s-%d", r.Config.Cluster, id)
}

func (r *Reconciler) installing(ctx context.Context, m *v1alpha1.ContaboMachine, g *NodeGroup) (time.Duration, error) {
	passed := r.since(m.Status.PhaseSince)
	if passed < installGrace {
		return installGrace - passed, nil
	}
	i, err := r.owned(ctx, m)
	if err != nil {
		return r.lost(ctx, m, err)
	}
	if m.Status.Configured {
		// Talos can take the configuration although the provider got no answer
		// or crashed. Another installation would erase a working node.
		joined, err := r.joined(ctx, m)
		if err != nil {
			return 0, err
		}
		if joined {
			return time.Second, r.enter(ctx, m, v1alpha1.PhaseJoining, "waiting for the node")
		}
	}
	if !r.Talos.InMaintenance(ctx, i.IPConfig.V4.IP) {
		if passed > installTimeout {
			return r.reinstall(ctx, m, "Talos did not start")
		}
		return poll, nil
	}
	return poll, r.configure(ctx, m, g, i)
}

// joined reports whether the server registered its node after the current
// installation. The old system can still answer in the first seconds.
func (r *Reconciler) joined(ctx context.Context, m *v1alpha1.ContaboMachine) (bool, error) {
	node := &corev1.Node{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Name: m.Status.NodeName}, node); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return node.CreationTimestamp.After(m.Status.PhaseSince.Add(installGrace)), nil
}

func (r *Reconciler) configure(ctx context.Context, m *v1alpha1.ContaboMachine, g *NodeGroup, i contabo.Instance) error {
	id := int64(i.InstanceID)
	private, err := r.privateAddress(ctx, id)
	if err != nil {
		return err
	}
	schematicID, err := r.schematicID(ctx, i)
	if err != nil {
		return err
	}
	config, err := r.Config.machineConfig(r.BaseConfig, g, r.nodeName(id), schematicID, id, i.IPConfig.V4.IP, private)
	if err != nil {
		return err
	}
	// The status says "configured" before the secrets leave the provider, so
	// a release after a crash always wipes the server.
	m.Status.Configured = true
	m.Status.NodeName = r.nodeName(id)
	if err := r.save(ctx, m); err != nil {
		return err
	}
	if err := r.Talos.Apply(ctx, i.IPConfig.V4.IP, config); err != nil {
		return fmt.Errorf("send the Talos configuration: %w", err)
	}
	return r.enter(ctx, m, v1alpha1.PhaseJoining, "waiting for the node")
}

func (r *Reconciler) joining(ctx context.Context, m *v1alpha1.ContaboMachine, _ *NodeGroup) (time.Duration, error) {
	node := &corev1.Node{}
	err := r.Reader.Get(ctx, client.ObjectKey{Name: m.Status.NodeName}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	if err == nil && nodeReady(node) {
		r.event(m, corev1.EventTypeNormal, "NodeReady", "The server %d is ready as the node %s", m.Status.InstanceID, node.Name)
		return readyCheck, r.enter(ctx, m, v1alpha1.PhaseReady, "")
	}
	if r.since(m.Status.PhaseSince) > joinTimeout {
		if _, err := r.owned(ctx, m); err != nil {
			return r.lost(ctx, m, err)
		}
		return r.reinstall(ctx, m, "the node did not become ready")
	}
	return poll, nil
}

// reinstall tries the installation again, or puts the server into quarantine.
func (r *Reconciler) reinstall(ctx context.Context, m *v1alpha1.ContaboMachine, reason string) (time.Duration, error) {
	if m.Status.Installs < maxInstalls {
		return time.Second, r.enter(ctx, m, v1alpha1.PhasePreparing, reason+", so the provider installs the server again")
	}
	if err := r.pool().addTag(ctx, m.Status.InstanceID, tagQuarantine); err != nil {
		return 0, err
	}
	m.Status.Quarantine = true
	return 0, r.fail(ctx, m, codeInstallFailed, fmt.Sprintf("%s after %d installations. The server %d is in quarantine", reason, m.Status.Installs, m.Status.InstanceID))
}

func (r *Reconciler) ready(ctx context.Context, m *v1alpha1.ContaboMachine) (time.Duration, error) {
	i, err := r.owned(ctx, m)
	switch {
	case errors.Is(err, errGone), errors.Is(err, errLost):
		r.event(m, corev1.EventTypeWarning, "ServerLost", "The server %d is lost: %s", m.Status.InstanceID, err.Error())
		return 0, client.IgnoreNotFound(r.Client.Delete(ctx, m))
	case err != nil:
		return 0, err
	}
	if i.Cancelled() {
		if err := r.revoke(ctx, i); err != nil {
			r.event(m, corev1.EventTypeWarning, "CancelledMember", "Contabo deletes the server of the node %s on %s, and the revoke failed: %s", m.Status.NodeName, *i.CancelDate, err.Error())
			return 0, err
		}
		r.event(m, corev1.EventTypeWarning, "CancellationRevoked", "Someone cancelled the server %d. The provider revoked the cancellation", m.Status.InstanceID)
	}
	return readyCheck, nil
}

func (r *Reconciler) deleteNode(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}))
}
