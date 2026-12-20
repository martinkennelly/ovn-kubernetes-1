// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestNodeNeedsReconcileOnHeartbeatUpdate(t *testing.T) {
	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker", ResourceVersion: "1",
			Annotations: map[string]string{util.OvnNodeChassisID: "old-chassis"},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{
				Type:               corev1.NodeReady,
				Status:             corev1.ConditionTrue,
				LastHeartbeatTime:  metav1.NewTime(time.Unix(1, 0)),
				LastTransitionTime: metav1.NewTime(time.Unix(1, 0)),
			}},
		},
	}
	controller := &NodeController{}
	for _, tc := range []struct {
		name          string
		change        func(*corev1.Node)
		wantReconcile bool
	}{
		{name: "heartbeat only", wantReconcile: false},
		{
			name: "heartbeat and Ready transition",
			change: func(node *corev1.Node) {
				node.Status.Conditions[0].Status = corev1.ConditionFalse
				node.Status.Conditions[0].LastTransitionTime = node.Status.Conditions[0].LastHeartbeatTime
			},
			wantReconcile: true,
		},
		{
			name: "new condition",
			change: func(node *corev1.Node) {
				node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
					Type: corev1.NodeNetworkUnavailable, Status: corev1.ConditionTrue,
				})
			},
			wantReconcile: true,
		},
		{
			name: "address change",
			change: func(node *corev1.Node) {
				node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}
			},
			wantReconcile: true,
		},
		{
			name: "heartbeat and OVN chassis ID change",
			change: func(node *corev1.Node) {
				node.Annotations[util.OvnNodeChassisID] = "new-chassis"
			},
			wantReconcile: true,
		},
		{
			name: "label change",
			change: func(node *corev1.Node) {
				node.Labels = map[string]string{"role": "worker"}
			},
			wantReconcile: true,
		},
		{
			name: "provider ID change",
			change: func(node *corev1.Node) {
				node.Spec.ProviderID = "test-provider"
			},
			wantReconcile: true,
		},
		{
			name: "resource version change without a heartbeat",
			change: func(node *corev1.Node) {
				node.Status.Conditions[0].LastHeartbeatTime = oldNode.Status.Conditions[0].LastHeartbeatTime
			},
			wantReconcile: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newNode := oldNode.DeepCopy()
			newNode.ResourceVersion = "2"
			newNode.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(time.Unix(2, 0))
			if tc.change != nil {
				tc.change(newNode)
			}
			if needsReconcile := controller.nodeNeedsReconcile(oldNode, newNode); needsReconcile != tc.wantReconcile {
				t.Fatalf("nodeNeedsReconcile = %t, want %t", needsReconcile, tc.wantReconcile)
			}
		})
	}
	if !controller.nodeNeedsReconcile(nil, oldNode) {
		t.Fatal("expected an add event to queue reconciliation")
	}
}
