// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package clustermanager

import (
	"testing"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/poddispatch"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestPodDeleteRecipients(t *testing.T) {
	networks := map[string]string{"test/old-nad": "old-network", "other/another-nad": "another-network"}
	resolver := poddispatch.NetworkResolver{NetworkForNAD: func(nad string) string { return networks[nad] }}
	for _, tc := range []struct {
		name        string
		allocations string
		attachments string
		want        sets.Set[string]
	}{
		{
			name:        "route to the network that allocated the pod",
			allocations: `{"default":{},"test/old-nad":{}}`,
			want:        sets.New("old-network"),
		},
		{
			name:        "keep every recorded allocation owner",
			allocations: `{"test/old-nad":{},"other/another-nad":{}}`,
			want:        sets.New("old-network", "another-network"),
		},
		{
			name:        "skip primary allocators for a default-network pod",
			allocations: `{"default":{}}`,
			want:        sets.New[string](),
		},
		{
			name: "skip primary allocators when the pod has no allocations",
			want: sets.New[string](),
		},
		{
			name:        "keep existing handling when any allocation owner is unresolved",
			allocations: `{"test/old-nad":{},"test/missing":{}}`,
		},
		{
			name:        "keep existing handling for a malformed annotation",
			allocations: `{`,
		},
		{
			name:        "include an explicit attachment even before allocation",
			allocations: `{"test/old-nad":{}}`,
			attachments: "other/another-nad",
			want:        sets.New("old-network", "another-network"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test", Annotations: map[string]string{}},
				Spec:       corev1.PodSpec{NodeName: "worker-0"},
			}
			if tc.allocations != "" {
				pod.Annotations[types.OvnPodAnnotationName] = tc.allocations
			}
			if tc.attachments != "" {
				pod.Annotations[nadapi.NetworkAttachmentAnnot] = tc.attachments
			}

			got := podDeleteRecipients(pod, resolver)
			if (got == nil) != (tc.want == nil) || !got.Equal(tc.want) {
				t.Fatalf("delete recipients = %#v, want %#v", got, tc.want)
			}
		})
	}
}
