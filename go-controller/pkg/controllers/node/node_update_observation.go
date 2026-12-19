// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// nodeUpdateObservation summarizes the updates seen by one controller's existing informer.
type nodeUpdateObservation struct {
	mu         sync.Mutex
	lastReport time.Time
	total      uint64
	counts     map[string]uint64
}

func (o *nodeUpdateObservation) record(controller string, oldNode, newNode *corev1.Node) {
	fields := changedNodeFields(oldNode, newNode)
	klog.V(4).InfoS("OVN Node watch update", "controller", controller,
		"node", newNode.Name, "uid", newNode.UID, "resourceVersion", newNode.ResourceVersion,
		"changedFields", fields)

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.counts == nil {
		o.counts = make(map[string]uint64)
	}
	o.total++
	if len(fields) == 0 {
		o.counts["no-observed-field-change"]++
	}
	for _, field := range fields {
		switch field {
		case "annotation:k8s.ovn.org/node-id", "annotation:k8s.ovn.org/node-chassis-id":
		default:
			if strings.HasPrefix(field, "annotation:") {
				if strings.HasPrefix(field, "annotation:k8s.ovn.org/") {
					field = "annotation:ovn-other"
				} else {
					field = "annotation:other"
				}
			}
		}
		o.counts[field]++
	}
	now := time.Now()
	if now.Sub(o.lastReport) >= 30*time.Second {
		klog.InfoS("OVN Node watch update counts", "controller", controller,
			"updates", o.total, "changedFields", o.counts)
		o.lastReport = now
	}
}

func changedNodeFields(oldNode, newNode *corev1.Node) []string {
	var fields []string
	for key, value := range oldNode.Annotations {
		if next, ok := newNode.Annotations[key]; !ok || next != value {
			fields = append(fields, "annotation:"+key)
		}
	}
	for key := range newNode.Annotations {
		if _, ok := oldNode.Annotations[key]; !ok {
			fields = append(fields, "annotation:"+key)
		}
	}
	oldStatus, newStatus := oldNode.Status, newNode.Status
	if !equality.Semantic.DeepEqual(oldStatus, newStatus) {
		oldStatus.Conditions = withoutHeartbeatTimes(oldStatus.Conditions)
		newStatus.Conditions = withoutHeartbeatTimes(newStatus.Conditions)
		if equality.Semantic.DeepEqual(oldStatus, newStatus) {
			fields = append(fields, "status:heartbeat-time-only")
		} else {
			fields = append(fields, "status:changed")
		}
	}
	for _, field := range []struct {
		name     string
		old, new any
	}{
		{"labels", oldNode.Labels, newNode.Labels},
		{"spec", oldNode.Spec, newNode.Spec},
		{"deletionTimestamp", oldNode.DeletionTimestamp, newNode.DeletionTimestamp},
		{"finalizers", oldNode.Finalizers, newNode.Finalizers},
	} {
		if !reflect.DeepEqual(field.old, field.new) {
			fields = append(fields, field.name)
		}
	}
	slices.Sort(fields)
	return fields
}

func withoutHeartbeatTimes(conditions []corev1.NodeCondition) []corev1.NodeCondition {
	cloned := slices.Clone(conditions)
	for i := range cloned {
		cloned[i].LastHeartbeatTime = metav1.Time{}
	}
	return cloned
}
