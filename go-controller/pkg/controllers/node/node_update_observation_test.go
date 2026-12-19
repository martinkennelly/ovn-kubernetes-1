// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestChangedNodeFields(t *testing.T) {
	before := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"example.org/old": "", "k8s.ovn.org/node-id": "4"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	after := before.DeepCopy()
	delete(after.Annotations, "example.org/old")
	after.Annotations["example.org/new"] = ""
	after.Annotations["k8s.ovn.org/node-id"] = "6"
	after.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(time.Unix(20, 0))
	want := []string{"annotation:example.org/new", "annotation:example.org/old", "annotation:k8s.ovn.org/node-id", "status:heartbeat-time-only"}
	if got := changedNodeFields(before, after); !reflect.DeepEqual(got, want) {
		t.Fatalf("changed fields = %v, want %v", got, want)
	}
	if after.Status.Conditions[0].LastHeartbeatTime.IsZero() {
		t.Fatal("changedNodeFields modified the informer object")
	}
	after.Status.Conditions[0].Status = corev1.ConditionFalse
	want[3] = "status:changed"
	if got := changedNodeFields(before, after); !reflect.DeepEqual(got, want) {
		t.Fatalf("changed fields = %v, want %v", got, want)
	}
}
