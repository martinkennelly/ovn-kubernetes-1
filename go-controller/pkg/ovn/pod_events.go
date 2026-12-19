// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/poddispatch"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// PodEventRecipients selects the UDN controllers that should handle a pod event.
func PodEventRecipients(wf *factory.WatchFactory, nm networkmanager.Interface, ports *PortCache) poddispatch.Recipients {
	resolver := poddispatch.NetworkResolver{
		PrimaryForNamespace: func(namespace string) (string, error) {
			nad, err := nm.GetPrimaryNADForNamespace(namespace)
			if err != nil || nad == types.DefaultNetworkName {
				return nad, err
			}
			return nm.GetNetworkNameForNADKey(nad), nil
		},
		NetworkForNAD: nm.GetNetworkNameForNADKey,
	}
	return func(event poddispatch.Event) sets.Set[string] {
		if event.New == nil {
			return podDeleteRecipients(event.Old, resolver, ports, wf.GetPod)
		}
		networks := resolver.LivePodNetworks(event)
		if networks != nil && event.Old != nil {
			// A controller can still have applied state for a previous selection.
			ports.insertAppliedNetworks(event.Old, networks)
		}
		return networks
	}
}

func podDeleteRecipients(pod *corev1.Pod, resolver poddispatch.NetworkResolver, ports *PortCache,
	getPod func(namespace, name string) (*corev1.Pod, error),
) sets.Set[string] {
	if util.PodCompleted(pod) || util.PodWantsHostNetwork(pod) || !util.PodScheduled(pod) {
		// Terminal bookkeeping and port-group cleanup can outlive a port.
		return nil
	}

	current, err := getPod(pod.Namespace, pod.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil
	}
	if err == nil && current.UID != pod.UID {
		// The cache is keyed by namespace/name and can describe the new pod.
		// Each controller must check OVN ownership before removing a port.
		return nil
	}

	allocated := resolver.AllocatedNetworks(pod)
	selected := resolver.SecondarySelections(pod)
	if len(allocated) == 0 || selected == nil || !allocated.IsSuperset(selected) {
		// An incomplete allocation annotation cannot rule out remaining OVN ports.
		return nil
	}
	primary, err := resolver.PrimaryForNamespace(pod.Namespace)
	if err != nil || primary == "" || (primary != types.DefaultNetworkName && !allocated.Has(primary)) {
		// If namespace membership changed, the old controller may still own ports.
		return nil
	}
	ports.insertAppliedNetworks(pod, allocated)
	return allocated
}
