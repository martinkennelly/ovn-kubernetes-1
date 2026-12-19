// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package poddispatch

import (
	"testing"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestLivePodNetworksIncludePrimaryAndSecondarySelections(t *testing.T) {
	resolver := NetworkResolver{
		PrimaryForNamespace: func(string) (string, error) { return "primary", nil },
		NetworkForNAD: func(nad string) string {
			return map[string]string{"test/old": "old", "test/storage": "storage", "other/backup": "backup"}[nad]
		},
	}
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "test", Annotations: map[string]string{nadapi.NetworkAttachmentAnnot: "old"},
	}}
	pod := old.DeepCopy()
	pod.Annotations[nadapi.NetworkAttachmentAnnot] = "storage,other/backup,storage"
	got := resolver.LivePodNetworks(Event{Old: old, New: pod})
	want := sets.New("primary", "old", "storage", "backup")
	if !got.Equal(want) {
		t.Fatalf("live pod networks = %v, want %v", got, want)
	}

	resolver.PrimaryForNamespace = func(string) (string, error) { return types.DefaultNetworkName, nil }
	if got, want := resolver.LivePodNetworks(Event{New: pod}), sets.New("storage", "backup"); !got.Equal(want) {
		t.Fatalf("networks for a pod with a default primary = %v, want %v", got, want)
	}
}

func TestAllocatedNetworksResolveIndexedNADKeys(t *testing.T) {
	resolver := NetworkResolver{
		NetworkForNAD: func(nad string) string {
			if nad == "test/storage" {
				return "storage"
			}
			return ""
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{types.OvnPodAnnotationName: `{"default":{},"test/storage":{},"test/storage/1":{}}`},
	}}
	if got, want := resolver.AllocatedNetworks(pod), sets.New("storage"); !got.Equal(want) {
		t.Fatalf("allocated networks = %v, want %v", got, want)
	}
}
