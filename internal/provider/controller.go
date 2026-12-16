package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

// ClassControllerName is the name of the controller for Services with
// spec.loadBalancerClass set to LoadBalancerClass. Select it with
// --controllers.
const ClassControllerName = "contabo-load-balancer"

// classFinalizer keeps a Service until its load balancer is released.
const classFinalizer = "load-balancer.contabo.com/cleanup"

// excludeLabel removes a node from every load balancer.
const excludeLabel = "node.kubernetes.io/exclude-from-external-load-balancers"

// ClassController manages the load balancers of the Services with the
// class contabo.com/load-balancer. The service controller of Kubernetes
// ignores these Services, so this controller can run next to another
// load balancer implementation, for example the node IPAM of Cilium.
type ClassController struct {
	client      kubernetes.Interface
	lbs         *LoadBalancers
	clusterName string

	services  corelisters.ServiceLister
	nodes     corelisters.NodeLister
	synced    []cache.InformerSynced
	queue     workqueue.TypedRateLimitingInterface[string]
	recorder  record.EventRecorder
	broadcast record.EventBroadcaster
}

// NewClassController builds the controller and registers its event
// handlers. Start the informer factory after this call.
func NewClassController(client kubernetes.Interface, factory informers.SharedInformerFactory, lbs *LoadBalancers, clusterName string) (*ClassController, error) {
	broadcast := record.NewBroadcaster()
	c := &ClassController{
		client:      client,
		lbs:         lbs,
		clusterName: clusterName,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](5*time.Second, 5*time.Minute),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: ClassControllerName},
		),
		broadcast: broadcast,
		recorder:  broadcast.NewRecorder(scheme.Scheme, v1.EventSource{Component: ClassControllerName}),
	}
	services := factory.Core().V1().Services()
	nodes := factory.Core().V1().Nodes()
	slices := factory.Discovery().V1().EndpointSlices()
	c.services, c.nodes = services.Lister(), nodes.Lister()
	if lbs.endpointSlices == nil {
		lbs.endpointSlices = slices.Lister()
	}
	c.synced = []cache.InformerSynced{services.Informer().HasSynced, nodes.Informer().HasSynced, slices.Informer().HasSynced}

	if _, err := services.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.enqueueService(obj) },
		UpdateFunc: func(_, obj any) { c.enqueueService(obj) },
		DeleteFunc: func(obj any) { c.enqueueService(obj) },
	}); err != nil {
		return nil, err
	}
	if _, err := nodes.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { c.enqueueAll() },
		UpdateFunc: func(old, obj any) {
			if nodeChanged(old.(*v1.Node), obj.(*v1.Node)) {
				c.enqueueAll()
			}
		},
		DeleteFunc: func(any) { c.enqueueAll() },
	}); err != nil {
		return nil, err
	}
	if _, err := slices.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.enqueueSlice(obj) },
		UpdateFunc: func(_, obj any) { c.enqueueSlice(obj) },
		DeleteFunc: func(obj any) { c.enqueueSlice(obj) },
	}); err != nil {
		return nil, err
	}
	return c, nil
}

// Name returns the name of the controller.
func (c *ClassController) Name() string { return ClassControllerName }

func isClassService(svc *v1.Service) bool {
	return svc.Spec.LoadBalancerClass != nil && *svc.Spec.LoadBalancerClass == LoadBalancerClass
}

func (c *ClassController) enqueueService(obj any) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	svc, ok := obj.(*v1.Service)
	if !ok {
		return
	}
	if isClassService(svc) || slices.Contains(svc.Finalizers, classFinalizer) {
		c.queue.Add(svc.Namespace + "/" + svc.Name)
	}
}

func (c *ClassController) enqueueSlice(obj any) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	slice, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok {
		return
	}
	name := slice.Labels[discoveryv1.LabelServiceName]
	if name == "" {
		return
	}
	if svc, err := c.services.Services(slice.Namespace).Get(name); err == nil && isClassService(svc) {
		c.queue.Add(slice.Namespace + "/" + name)
	}
}

func (c *ClassController) enqueueAll() {
	all, err := c.services.List(labels.Everything())
	if err != nil {
		return
	}
	for _, svc := range all {
		if isClassService(svc) && svc.Spec.Type == v1.ServiceTypeLoadBalancer {
			c.queue.Add(svc.Namespace + "/" + svc.Name)
		}
	}
}

// nodeChanged reports a change that can change the servers.
func nodeChanged(old, cur *v1.Node) bool {
	return nodeReady(old) != nodeReady(cur) ||
		!apiequality.Semantic.DeepEqual(old.Labels, cur.Labels) ||
		!apiequality.Semantic.DeepEqual(old.Status.Addresses, cur.Status.Addresses) ||
		old.Spec.ProviderID != cur.Spec.ProviderID
}

func nodeReady(node *v1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == v1.NodeReady {
			return cond.Status == v1.ConditionTrue
		}
	}
	return false
}

// Run starts the workers and blocks until ctx ends.
func (c *ClassController) Run(ctx context.Context, workers int) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()
	c.broadcast.StartStructuredLogging(3)
	c.broadcast.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: c.client.CoreV1().Events("")})
	defer c.broadcast.Shutdown()

	klog.Infof("Starting the %s controller", ClassControllerName)
	if !cache.WaitForNamedCacheSync(ClassControllerName, ctx.Done(), c.synced...) {
		return
	}
	c.lbs.endpointsReady.Store(true)
	for range workers {
		go wait.UntilWithContext(ctx, c.worker, time.Second)
	}
	// A periodic pass repairs changes that someone made by hand.
	go wait.UntilWithContext(ctx, func(context.Context) { c.enqueueAll() }, 10*time.Minute)
	<-ctx.Done()
}

func (c *ClassController) worker(ctx context.Context) {
	for c.next(ctx) {
	}
}

func (c *ClassController) next(ctx context.Context) bool {
	key, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(key)
	if err := c.reconcile(ctx, key); err != nil {
		klog.Errorf("Service %s: %v", key, err)
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	return true
}

func (c *ClassController) reconcile(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil //nolint:nilerr // a bad key never becomes good
	}
	svc, err := c.services.Services(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	svc = svc.DeepCopy()

	wanted := isClassService(svc) && svc.Spec.Type == v1.ServiceTypeLoadBalancer && svc.DeletionTimestamp == nil
	if !wanted {
		if !slices.Contains(svc.Finalizers, classFinalizer) {
			return nil
		}
		if err := c.lbs.EnsureLoadBalancerDeleted(ctx, c.clusterName, svc); err != nil {
			c.recorder.Eventf(svc, v1.EventTypeWarning, "DeleteLoadBalancerFailed", "The load balancer was not released: %v", err)
			return err
		}
		c.recorder.Event(svc, v1.EventTypeNormal, "DeletedLoadBalancer", "The load balancer was released")
		if svc.DeletionTimestamp == nil && len(svc.Status.LoadBalancer.Ingress) > 0 {
			if err := c.patchStatus(ctx, svc, &v1.LoadBalancerStatus{}); err != nil {
				return err
			}
		}
		return c.setFinalizer(ctx, svc, false)
	}

	if !slices.Contains(svc.Finalizers, classFinalizer) {
		if err := c.setFinalizer(ctx, svc, true); err != nil {
			return err
		}
	}
	nodes, err := c.candidateNodes()
	if err != nil {
		return err
	}
	status, err := c.lbs.EnsureLoadBalancer(ctx, c.clusterName, svc, nodes)
	if errors.Is(err, errNoEndpointCache) {
		return err
	}
	if err != nil {
		c.recorder.Eventf(svc, v1.EventTypeWarning, "SyncLoadBalancerFailed", "%v", err)
		return err
	}
	if !apiequality.Semantic.DeepEqual(status, &svc.Status.LoadBalancer) {
		if err := c.patchStatus(ctx, svc, status); err != nil {
			return err
		}
		c.recorder.Eventf(svc, v1.EventTypeNormal, "EnsuredLoadBalancer", "The load balancer has the address %s", firstIP(status))
	}
	return nil
}

// candidateNodes returns the ready nodes that are not excluded from load
// balancers.
func (c *ClassController) candidateNodes() ([]*v1.Node, error) {
	all, err := c.nodes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var nodes []*v1.Node
	for _, node := range all {
		if _, excluded := node.Labels[excludeLabel]; excluded || node.DeletionTimestamp != nil || !nodeReady(node) {
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (c *ClassController) setFinalizer(ctx context.Context, svc *v1.Service, add bool) error {
	finalizers := slices.DeleteFunc(slices.Clone(svc.Finalizers), func(f string) bool { return f == classFinalizer })
	if add {
		finalizers = append(finalizers, classFinalizer)
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"finalizers":      finalizers,
		"resourceVersion": svc.ResourceVersion,
	}})
	if err != nil {
		return err
	}
	_, err = c.client.CoreV1().Services(svc.Namespace).Patch(ctx, svc.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("update the finalizers: %w", err)
	}
	return nil
}

func (c *ClassController) patchStatus(ctx context.Context, svc *v1.Service, status *v1.LoadBalancerStatus) error {
	ingress := status.Ingress
	if ingress == nil {
		ingress = []v1.LoadBalancerIngress{}
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"loadBalancer": map[string]any{"ingress": ingress}}})
	if err != nil {
		return err
	}
	_, err = c.client.CoreV1().Services(svc.Namespace).Patch(ctx, svc.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if err != nil {
		return fmt.Errorf("update the status: %w", err)
	}
	return nil
}

func firstIP(status *v1.LoadBalancerStatus) string {
	if status == nil || len(status.Ingress) == 0 {
		return "(none)"
	}
	return status.Ingress[0].IP
}
