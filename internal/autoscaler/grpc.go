package autoscaler

import (
	"context"
	"fmt"
	"slices"

	"github.com/hayone1/contabo-cloud-controller-manager/api/v1alpha1"
	"github.com/hayone1/contabo-cloud-controller-manager/internal/autoscaler/protos"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Error classes of the Cluster Autoscaler (cloudprovider.InstanceErrorClass).
const (
	classOutOfResources = 1
	classOther          = 99
)

// Server answers the Cluster Autoscaler. The answers only use Kubernetes
// objects and never wait for the Contabo API, because the Cluster Autoscaler
// waits only a few seconds.
type Server struct {
	protos.UnimplementedCloudProviderServer
	Client    client.Client
	Reader    client.Reader // without a cache
	Config    *Config
	Namespace string
}

func (s *Server) group(id string) (*NodeGroup, error) {
	if g := s.Config.Group(id); g != nil {
		return g, nil
	}
	return nil, status.Errorf(codes.NotFound, "no node group %q", id)
}

func pbGroup(g *NodeGroup) *protos.NodeGroup {
	return &protos.NodeGroup{Id: g.Name, MinSize: g.MinSize, MaxSize: g.MaxSize, Debug: fmt.Sprintf("%s (product %s)", g.Name, g.ProductID)}
}

func (s *Server) machines(ctx context.Context, group string) ([]v1alpha1.ContaboMachine, error) {
	list := &v1alpha1.ContaboMachineList{}
	if err := s.Reader.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
		return nil, status.Errorf(codes.Unavailable, "list machines: %v", err)
	}
	return slices.DeleteFunc(list.Items, func(m v1alpha1.ContaboMachine) bool {
		return group != "" && m.Spec.NodeGroup != group
	}), nil
}

func size(machines []v1alpha1.ContaboMachine) int32 {
	n := int32(0)
	for i := range machines {
		if machines[i].DeletionTimestamp.IsZero() {
			n++
		}
	}
	return n
}

// NodeGroups implements the gRPC service.
func (s *Server) NodeGroups(context.Context, *protos.NodeGroupsRequest) (*protos.NodeGroupsResponse, error) {
	out := &protos.NodeGroupsResponse{}
	for i := range s.Config.NodeGroups {
		out.NodeGroups = append(out.NodeGroups, pbGroup(&s.Config.NodeGroups[i]))
	}
	return out, nil
}

// machineID is the id of a machine for the Cluster Autoscaler. The id must be
// the provider ID of the node, also when another controller chose that ID.
func machineID(m *v1alpha1.ContaboMachine, nodeProviderIDs map[string]string) string {
	if id := nodeProviderIDs[m.Status.NodeName]; id != "" {
		return id
	}
	if m.Status.InstanceID != 0 {
		return providerID(m.Status.InstanceID)
	}
	return "contabo://pending/" + m.Name
}

func (s *Server) providerIDs(ctx context.Context) (map[string]string, error) {
	nodes := &corev1.NodeList{}
	if err := s.Client.List(ctx, nodes, client.HasLabels{LabelNodeGroup}); err != nil {
		return nil, status.Errorf(codes.Unavailable, "list nodes: %v", err)
	}
	out := map[string]string{}
	for i := range nodes.Items {
		out[nodes.Items[i].Name] = nodes.Items[i].Spec.ProviderID
	}
	return out, nil
}

// find returns the machine of a node.
func find(machines []v1alpha1.ContaboMachine, ids map[string]string, n *protos.ExternalGrpcNode) *v1alpha1.ContaboMachine {
	for i := range machines {
		m := &machines[i]
		if (n.GetName() != "" && m.Status.NodeName == n.GetName()) || (n.GetProviderID() != "" && machineID(m, ids) == n.GetProviderID()) ||
			(m.Status.InstanceID != 0 && providerID(m.Status.InstanceID) == n.GetProviderID()) {
			return m
		}
	}
	return nil
}

// NodeGroupForNode implements the gRPC service. An empty id means that the
// Cluster Autoscaler must leave the node alone.
func (s *Server) NodeGroupForNode(ctx context.Context, req *protos.NodeGroupForNodeRequest) (*protos.NodeGroupForNodeResponse, error) {
	machines, err := s.machines(ctx, "")
	if err != nil {
		return nil, err
	}
	ids, err := s.providerIDs(ctx)
	if err != nil {
		return nil, err
	}
	if m := find(machines, ids, req.GetNode()); m != nil {
		if g := s.Config.Group(m.Spec.NodeGroup); g != nil {
			return &protos.NodeGroupForNodeResponse{NodeGroup: pbGroup(g)}, nil
		}
	}
	return &protos.NodeGroupForNodeResponse{NodeGroup: &protos.NodeGroup{}}, nil
}

// NodeGroupTargetSize implements the gRPC service.
func (s *Server) NodeGroupTargetSize(ctx context.Context, req *protos.NodeGroupTargetSizeRequest) (*protos.NodeGroupTargetSizeResponse, error) {
	if _, err := s.group(req.GetId()); err != nil {
		return nil, err
	}
	machines, err := s.machines(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &protos.NodeGroupTargetSizeResponse{TargetSize: size(machines)}, nil
}

// NodeGroupIncreaseSize implements the gRPC service.
func (s *Server) NodeGroupIncreaseSize(ctx context.Context, req *protos.NodeGroupIncreaseSizeRequest) (*protos.NodeGroupIncreaseSizeResponse, error) {
	g, err := s.group(req.GetId())
	if err != nil {
		return nil, err
	}
	if req.GetDelta() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "delta must be positive")
	}
	machines, err := s.machines(ctx, g.Name)
	if err != nil {
		return nil, err
	}
	if now := size(machines); now+req.GetDelta() > g.MaxSize {
		return nil, status.Errorf(codes.FailedPrecondition, "node group %s has %d nodes, and %d more are over maxSize %d", g.Name, now, req.GetDelta(), g.MaxSize)
	}
	for range req.GetDelta() {
		m := &v1alpha1.ContaboMachine{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: g.Name + "-", Namespace: s.Namespace, Finalizers: []string{finalizer},
				Labels: map[string]string{LabelNodeGroup: g.Name},
			},
			Spec: v1alpha1.ContaboMachineSpec{NodeGroup: g.Name},
		}
		if err := s.Client.Create(ctx, m); err != nil {
			return nil, status.Errorf(codes.Unavailable, "create machine: %v", err)
		}
	}
	return &protos.NodeGroupIncreaseSizeResponse{}, nil
}

// NodeGroupDeleteNodes implements the gRPC service. The Cluster Autoscaler
// drained the nodes before the call.
func (s *Server) NodeGroupDeleteNodes(ctx context.Context, req *protos.NodeGroupDeleteNodesRequest) (*protos.NodeGroupDeleteNodesResponse, error) {
	if _, err := s.group(req.GetId()); err != nil {
		return nil, err
	}
	machines, err := s.machines(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	ids, err := s.providerIDs(ctx)
	if err != nil {
		return nil, err
	}
	var doomed []*v1alpha1.ContaboMachine
	for _, n := range req.GetNodes() {
		m := find(machines, ids, n)
		if m == nil {
			return nil, status.Errorf(codes.NotFound, "the node %s (%s) is not in the node group %s", n.GetName(), n.GetProviderID(), req.GetId())
		}
		doomed = append(doomed, m)
	}
	for _, m := range doomed {
		if err := client.IgnoreNotFound(s.Client.Delete(ctx, m)); err != nil {
			return nil, status.Errorf(codes.Unavailable, "delete machine %s: %v", m.Name, err)
		}
	}
	return &protos.NodeGroupDeleteNodesResponse{}, nil
}

// NodeGroupDecreaseTargetSize implements the gRPC service. The call only
// takes back requests for nodes that do not exist yet.
func (s *Server) NodeGroupDecreaseTargetSize(ctx context.Context, req *protos.NodeGroupDecreaseTargetSizeRequest) (*protos.NodeGroupDecreaseTargetSizeResponse, error) {
	if _, err := s.group(req.GetId()); err != nil {
		return nil, err
	}
	if req.GetDelta() >= 0 {
		return nil, status.Error(codes.InvalidArgument, "delta must be negative")
	}
	machines, err := s.machines(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	ids, err := s.providerIDs(ctx)
	if err != nil {
		return nil, err
	}
	open := slices.DeleteFunc(machines, func(m v1alpha1.ContaboMachine) bool {
		_, registered := ids[m.Status.NodeName]
		return registered || !m.DeletionTimestamp.IsZero() || m.Status.Phase == v1alpha1.PhaseReady
	})
	// Machines without a server first, because they cost nothing to give up.
	slices.SortStableFunc(open, func(a, b v1alpha1.ContaboMachine) int {
		return progress(&a) - progress(&b)
	})
	n := int(-req.GetDelta())
	if n > len(open) {
		return nil, status.Errorf(codes.FailedPrecondition, "only %d nodes of the node group %s do not exist yet, not %d", len(open), req.GetId(), n)
	}
	for i := range open[:n] {
		if err := client.IgnoreNotFound(s.Client.Delete(ctx, &open[i])); err != nil {
			return nil, status.Errorf(codes.Unavailable, "delete machine %s: %v", open[i].Name, err)
		}
	}
	return &protos.NodeGroupDecreaseTargetSizeResponse{}, nil
}

func progress(m *v1alpha1.ContaboMachine) int {
	switch {
	case m.Status.Phase == v1alpha1.PhaseFailed:
		return 0
	case m.Status.InstanceID == 0 && m.Status.OrderedAt == nil:
		return 1
	case m.Status.Phase == v1alpha1.PhaseClaiming:
		return 2
	}
	return 3
}

// NodeGroupNodes implements the gRPC service.
func (s *Server) NodeGroupNodes(ctx context.Context, req *protos.NodeGroupNodesRequest) (*protos.NodeGroupNodesResponse, error) {
	if _, err := s.group(req.GetId()); err != nil {
		return nil, err
	}
	machines, err := s.machines(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	ids, err := s.providerIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := &protos.NodeGroupNodesResponse{}
	for i := range machines {
		m := &machines[i]
		st := &protos.InstanceStatus{InstanceState: protos.InstanceStatus_instanceCreating}
		switch {
		case !m.DeletionTimestamp.IsZero():
			st.InstanceState = protos.InstanceStatus_instanceDeleting
		case m.Status.Phase == v1alpha1.PhaseReady:
			st.InstanceState = protos.InstanceStatus_instanceRunning
		case m.Status.Phase == v1alpha1.PhaseFailed:
			class := int32(classOther)
			if m.Status.ErrorCode == codeNoServer || m.Status.ErrorCode == codeOrderRefused {
				class = classOutOfResources
			}
			st.ErrorInfo = &protos.InstanceErrorInfo{ErrorCode: m.Status.ErrorCode, ErrorMessage: m.Status.Message, InstanceErrorClass: class}
		}
		out.Instances = append(out.Instances, &protos.Instance{Id: machineID(m, ids), Status: st})
	}
	return out, nil
}

// NodeGroupTemplateNodeInfo implements the gRPC service.
func (s *Server) NodeGroupTemplateNodeInfo(_ context.Context, req *protos.NodeGroupTemplateNodeInfoRequest) (*protos.NodeGroupTemplateNodeInfoResponse, error) {
	g, err := s.group(req.GetId())
	if err != nil {
		return nil, err
	}
	raw, err := s.Config.TemplateNode(g).Marshal()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode node: %v", err)
	}
	return &protos.NodeGroupTemplateNodeInfoResponse{NodeBytes: raw}, nil
}

// GPULabel implements the gRPC service.
func (s *Server) GPULabel(context.Context, *protos.GPULabelRequest) (*protos.GPULabelResponse, error) {
	return &protos.GPULabelResponse{}, nil
}

// GetAvailableGPUTypes implements the gRPC service.
func (s *Server) GetAvailableGPUTypes(context.Context, *protos.GetAvailableGPUTypesRequest) (*protos.GetAvailableGPUTypesResponse, error) {
	return &protos.GetAvailableGPUTypesResponse{}, nil
}

// Refresh implements the gRPC service.
func (s *Server) Refresh(context.Context, *protos.RefreshRequest) (*protos.RefreshResponse, error) {
	return &protos.RefreshResponse{}, nil
}

// Cleanup implements the gRPC service.
func (s *Server) Cleanup(context.Context, *protos.CleanupRequest) (*protos.CleanupResponse, error) {
	return &protos.CleanupResponse{}, nil
}
