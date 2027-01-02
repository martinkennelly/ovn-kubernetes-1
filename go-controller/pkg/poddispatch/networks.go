// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package poddispatch

import (
	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// NetworkResolver translates pod attachment and allocation state into network
// names. A nil result means at least one network could not be resolved.
type NetworkResolver struct {
	PrimaryForNamespace func(namespace string) (string, error)
	NetworkForNAD       func(nad string) string
}

// LivePodNetworks selects the networks for an add or update. Cleanup events
// still need the component's applied state to identify their recipients.
func (r NetworkResolver) LivePodNetworks(event Event) sets.Set[string] {
	pod := event.New
	if pod == nil || util.PodCompleted(pod) || pod.DeletionTimestamp != nil {
		return nil
	}

	networks := r.SecondarySelections(pod)
	if networks == nil {
		return nil
	}
	// A changed request can also affect the previously selected network.
	if event.Old != nil && event.Old.Annotations[nadapi.NetworkAttachmentAnnot] != pod.Annotations[nadapi.NetworkAttachmentAnnot] {
		previous := r.SecondarySelections(event.Old)
		if previous == nil {
			return nil
		}
		networks.Insert(previous.UnsortedList()...)
	}
	primary, err := r.PrimaryForNamespace(pod.Namespace)
	if err != nil || primary == "" {
		return nil
	}
	if primary != types.DefaultNetworkName {
		networks.Insert(primary)
	}
	return networks
}

// SecondarySelections returns the networks named by the Multus attachment
// request. Multiple interfaces on the same network need only one recipient.
func (r NetworkResolver) SecondarySelections(pod *corev1.Pod) sets.Set[string] {
	networks := sets.New[string]()
	if pod.Annotations[nadapi.NetworkAttachmentAnnot] == "" {
		return networks
	}
	selections, err := util.GetK8sPodAllNetworkSelections(pod)
	if err != nil {
		return nil
	}
	for _, selection := range selections {
		namespace := selection.Namespace
		if namespace == "" {
			namespace = pod.Namespace
		}
		network := r.NetworkForNAD(util.GetNADName(namespace, selection.Name))
		if network == "" {
			return nil
		}
		networks.Insert(network)
	}
	return networks
}

// AllocatedNetworks returns the network owners recorded in the OVN allocation
// annotation. The default controller receives its events from a separate watch.
func (r NetworkResolver) AllocatedNetworks(pod *corev1.Pod) sets.Set[string] {
	allocations, err := util.UnmarshalPodAnnotationAllNetworks(pod.Annotations)
	if err != nil {
		return nil
	}
	networks := sets.New[string]()
	for key := range allocations {
		if key == types.DefaultNetworkName {
			continue
		}
		nad, _, err := util.GetNadFromIndexedNADKey(key)
		if err != nil {
			return nil
		}
		network := r.NetworkForNAD(nad)
		if network == "" {
			return nil
		}
		networks.Insert(network)
	}
	return networks
}
