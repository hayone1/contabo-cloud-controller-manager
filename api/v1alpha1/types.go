// Package v1alpha1 holds the ContaboMachine kind. The autoscaler provider
// keeps one ContaboMachine for each node that the Cluster Autoscaler wants.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the API group and version of ContaboMachine.
var GroupVersion = schema.GroupVersion{Group: "autoscaler.contabo.com", Version: "v1alpha1"}

// Phase is the step that a ContaboMachine is in.
type Phase string

// The phases of a ContaboMachine, in order. Failed is a final phase: the
// Cluster Autoscaler deletes a failed ContaboMachine and tries again.
const (
	PhasePending    Phase = ""           // no server yet
	PhaseClaiming   Phase = "Claiming"   // the claim token is written, the waiting time runs
	PhasePreparing  Phase = "Preparing"  // revoke, network, firewall and reinstall
	PhaseInstalling Phase = "Installing" // waits for Talos in maintenance mode
	PhaseJoining    Phase = "Joining"    // Talos has its configuration
	PhaseReady      Phase = "Ready"
	PhaseFailed     Phase = "Failed"
)

// ContaboMachine is one node of an autoscaled node group.
type ContaboMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ContaboMachineSpec   `json:"spec"`
	Status ContaboMachineStatus `json:"status,omitempty"`
}

// ContaboMachineSpec is the wanted state.
type ContaboMachineSpec struct {
	// NodeGroup is the name of the node group in the configuration.
	NodeGroup string `json:"nodeGroup"`
}

// ContaboMachineStatus is the memory of the provider. After a crash, the
// provider continues from here.
type ContaboMachineStatus struct {
	Phase Phase `json:"phase,omitempty"`
	// InstanceID is the Contabo instance of the machine.
	InstanceID int64 `json:"instanceID,omitempty"`
	// ClaimToken is the display name that proves that the instance belongs
	// to this machine.
	ClaimToken string `json:"claimToken,omitempty"`
	NodeName   string `json:"nodeName,omitempty"`
	// OrderedAt is set right before the provider sends an order.
	OrderedAt *metav1.Time `json:"orderedAt,omitempty"`
	// PhaseSince is the time of the last change of the phase.
	PhaseSince *metav1.Time `json:"phaseSince,omitempty"`
	// Installs counts the installations of the instance for this machine.
	Installs int `json:"installs,omitempty"`
	// Configured is true when the instance received the worker
	// configuration, which holds secrets of the cluster.
	Configured bool `json:"configured,omitempty"`
	// Quarantine is true when the instance failed too often.
	Quarantine bool `json:"quarantine,omitempty"`
	// Wipe is the state of the wipe during a release: "", "reset",
	// "reinstall" or "done".
	Wipe   string       `json:"wipe,omitempty"`
	WipeAt *metav1.Time `json:"wipeAt,omitempty"`
	// ErrorCode and ErrorMessage go to the Cluster Autoscaler when the phase
	// is Failed.
	ErrorCode string `json:"errorCode,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ContaboMachineList is a list of ContaboMachine objects.
type ContaboMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ContaboMachine `json:"items"`
}

// AddToScheme registers the kinds.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &ContaboMachine{}, &ContaboMachineList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

// DeepCopy returns a full copy.
func (m *ContaboMachine) DeepCopy() *ContaboMachine {
	if m == nil {
		return nil
	}
	out := *m
	out.ObjectMeta = *m.ObjectMeta.DeepCopy()
	out.Status.OrderedAt = m.Status.OrderedAt.DeepCopy()
	out.Status.PhaseSince = m.Status.PhaseSince.DeepCopy()
	out.Status.WipeAt = m.Status.WipeAt.DeepCopy()
	return &out
}

// DeepCopyObject implements runtime.Object.
func (m *ContaboMachine) DeepCopyObject() runtime.Object { return m.DeepCopy() }

// DeepCopyObject implements runtime.Object.
func (l *ContaboMachineList) DeepCopyObject() runtime.Object {
	if l == nil {
		return nil
	}
	out := *l
	l.DeepCopyInto(&out.ListMeta) // of the list metadata
	out.Items = make([]ContaboMachine, len(l.Items))
	for i := range l.Items {
		out.Items[i] = *l.Items[i].DeepCopy()
	}
	return &out
}
