// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package poddispatch

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestPodUpdateReachesOnlyItsNetwork(t *testing.T) {
	previous := config.OVNKubernetesFeature
	t.Cleanup(func() { config.OVNKubernetesFeature = previous })
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	client := util.GetOVNClientset().GetClusterManagerClientset()
	pods := client.KubeClient.CoreV1().Pods("test")
	pod, err := pods.Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "test", UID: "pod", ResourceVersion: "1"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wf, err := factory.NewClusterManagerWatchFactory(client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wf.Shutdown)
	if err := wf.Start(); err != nil {
		t.Fatal(err)
	}
	distributor := New(wf, NetworkResolver{
		PrimaryForNamespace: func(string) (string, error) { return "network-0", nil },
		NetworkForNAD:       func(string) string { return "network-1" },
	}.LivePodNetworks)
	if err := distributor.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(distributor.Stop)

	var unrelated atomic.Int64
	var initialAdds int
	updates := make(chan struct{}, 2)
	for i := range 500 {
		synced := false
		handler := cache.ResourceEventHandlerFuncs{
			AddFunc: func(interface{}) {
				if !synced || i != 0 {
					t.Errorf("unexpected initial add to network-%d (synced: %t)", i, synced)
				}
				initialAdds++
			},
			UpdateFunc: func(_, _ interface{}) {
				if i == 0 {
					updates <- struct{}{}
				} else {
					unrelated.Add(1)
				}
			},
		}
		unregister, err := distributor.Register(t.Context(), fmt.Sprintf("network-%d", i), handler,
			func(_ context.Context, objects []interface{}) error {
				if len(objects) != 1 {
					t.Errorf("expected the full pod snapshot, got %d pods", len(objects))
				}
				synced = true
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(unregister)
	}

	if initialAdds != 1 {
		t.Fatalf("expected one initial add, got %d", initialAdds)
	}
	// Delivery of the second update confirms the first dispatch finished.
	for i := 2; i <= 3; i++ {
		pod.Status.Message = fmt.Sprint(i)
		pod.ResourceVersion = fmt.Sprint(i)
		pod, err = pods.UpdateStatus(t.Context(), pod, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-updates:
		case <-time.After(5 * time.Second):
			t.Fatal("pod update did not reach its network")
		}
	}
	if got := unrelated.Load(); got != 0 {
		t.Errorf("unrelated networks received %d updates", got)
	}
}

func TestLivePodNetworksLeavesCleanupAndUnknownMembershipToHandlers(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test"}}
	terminal := pod.DeepCopy()
	terminal.Status.Phase = corev1.PodSucceeded
	attached := pod.DeepCopy()
	attached.Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "other"}
	route := NetworkResolver{
		PrimaryForNamespace: func(string) (string, error) { return "primary", nil },
		NetworkForNAD:       func(string) string { return "" },
	}.LivePodNetworks
	unknown := NetworkResolver{PrimaryForNamespace: func(string) (string, error) { return "", fmt.Errorf("NAD still pending") }}.LivePodNetworks
	for _, tc := range []struct {
		name  string
		event Event
		route Recipients
	}{
		{"delete", Event{Old: pod}, route},
		{"terminal update", Event{Old: pod, New: terminal}, route},
		{"attachment mapping unresolved", Event{Old: attached, New: pod}, route},
		{"unresolved primary network", Event{New: pod}, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if targets := tc.route(tc.event); targets != nil {
				t.Fatalf("expected delivery to all handlers, got %v", targets)
			}
		})
	}
}
