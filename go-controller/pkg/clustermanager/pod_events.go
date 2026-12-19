// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package clustermanager

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/poddispatch"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func podRecipients(nm networkmanager.Interface) poddispatch.Recipients {
	resolver := poddispatch.NetworkResolver{
		PrimaryForNamespace: func(namespace string) (string, error) {
			network, err := nm.GetActiveNetworkForNamespace(namespace)
			if err != nil || network == nil {
				return "", err
			}
			return network.GetNetworkName(), nil
		},
		NetworkForNAD: nm.GetNetworkNameForNADKey,
	}
	return func(event poddispatch.Event) sets.Set[string] {
		if event.New == nil {
			return podDeleteRecipients(event.Old, resolver)
		}
		return resolver.LivePodNetworks(event)
	}
}

func podDeleteRecipients(pod *corev1.Pod, resolver poddispatch.NetworkResolver) sets.Set[string] {
	if !util.PodScheduled(pod) || util.PodWantsHostNetwork(pod) {
		return sets.New[string]()
	}

	// Primary allocators use the recorded allocations. Secondary allocators
	// use the explicit selections, including for pods that failed setup.
	allocated := resolver.AllocatedNetworks(pod)
	selected := resolver.SecondarySelections(pod)
	if allocated == nil || selected == nil {
		return nil
	}
	return allocated.Union(selected)
}
