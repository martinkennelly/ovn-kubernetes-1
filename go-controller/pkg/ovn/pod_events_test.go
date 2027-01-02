// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"testing"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/poddispatch"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestPodDeleteRecipientsRetainAppliedPortOwners(t *testing.T) {
	resolver := poddispatch.NetworkResolver{
		PrimaryForNamespace: func(string) (string, error) { return "primary", nil },
		NetworkForNAD: func(nad string) string {
			return map[string]string{"test/primary": "primary", "test/storage": "storage"}[nad]
		},
	}
	for _, tc := range []struct {
		name        string
		allocations string
		replacement bool
		want        sets.Set[string]
	}{
		{
			name:        "include allocated and cached owners",
			allocations: `{"test/primary":{},"test/storage":{}}`,
			want:        sets.New("primary", "storage", "cached"),
		},
		{
			name:        "missing allocation for selected secondary keeps broad cleanup",
			allocations: `{"test/primary":{}}`,
		},
		{
			name:        "changed primary membership keeps broad cleanup",
			allocations: `{"test/storage":{}}`,
		},
		{
			name:        "unmapped NAD keeps broad cleanup",
			allocations: `{"test/primary":{},"test/storage":{},"test/deleted":{}}`,
		},
		{
			name:        "same-name replacement keeps OVN ownership discovery",
			allocations: `{"test/primary":{},"test/storage":{}}`,
			replacement: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod", Namespace: "test", UID: "old",
					Annotations: map[string]string{
						types.OvnPodAnnotationName:    tc.allocations,
						nadapi.NetworkAttachmentAnnot: "storage",
					},
				},
				Spec: corev1.PodSpec{NodeName: "worker"},
			}
			ports := NewPortCache(t.Context().Done())
			ports.Add(pod, "switch", "test/cached", "cached", "uuid", nil, nil)
			getPod := func(namespace, name string) (*corev1.Pod, error) {
				if tc.replacement {
					return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: "new"}}, nil
				}
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name)
			}

			got := podDeleteRecipients(pod, resolver, ports, getPod)
			if (got == nil) != (tc.want == nil) || !got.Equal(tc.want) {
				t.Fatalf("delete recipients = %#v, want %#v", got, tc.want)
			}
		})
	}
}
