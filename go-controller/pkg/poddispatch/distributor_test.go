// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package poddispatch

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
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

func newStartupTestDistributor(t *testing.T) (*Distributor, *corev1.Pod) {
	t.Helper()
	previous := config.OVNKubernetesFeature
	t.Cleanup(func() { config.OVNKubernetesFeature = previous })
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	client := util.GetOVNClientset().GetClusterManagerClientset()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "test", UID: "pod", ResourceVersion: "1"}}
	_, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{})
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
	return New(wf, func(Event) sets.Set[string] { return nil }), pod
}

func TestStartingRegistrationDoesNotBlockBroadcast(t *testing.T) {
	d, pod := newStartupTestDistributor(t)
	var receivedB []string
	stopB, err := d.Register(t.Context(), "b", cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(_, obj interface{}) { receivedB = append(receivedB, obj.(*corev1.Pod).ResourceVersion) },
	}, func(context.Context, []interface{}) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopB)

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var receivedA []string
	stops := make(chan func(), 1)
	errs := make(chan error, 1)
	go func() {
		stop, err := d.Register(t.Context(), "a", cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj interface{}) { receivedA = append(receivedA, obj.(*corev1.Pod).ResourceVersion) },
			UpdateFunc: func(_, obj interface{}) { receivedA = append(receivedA, obj.(*corev1.Pod).ResourceVersion) },
		}, func(context.Context, []interface{}) error {
			close(started)
			<-release
			return nil
		})
		if err != nil {
			errs <- err
			return
		}
		stops <- stop
	}()
	<-started

	d.mu.RLock()
	a, b := d.handlers["a"], d.handlers["b"]
	d.mu.RUnlock()
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		for _, version := range []string{"2", "3"} {
			next := pod.DeepCopy()
			next.ResourceVersion = version
			event := Event{Old: pod, New: next}
			a.deliver(event)
			b.deliver(event)
		}
	}()
	select {
	case <-dispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("starting registration blocked delivery to the running registration")
	}
	if !slices.Equal(receivedB, []string{"2", "3"}) {
		t.Fatalf("unexpected delivery to B: %v", receivedB)
	}
	close(release)
	select {
	case stop := <-stops:
		stop()
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not finish")
	}
	a.deliver(Event{Old: pod, New: pod})
	if !slices.Equal(receivedA, []string{"1", "2", "3"}) {
		t.Fatalf("unexpected delivery to A before or after unregister: %v", receivedA)
	}
}

func TestStartingRegistrationResyncsAfterOverflow(t *testing.T) {
	d, original := newStartupTestDistributor(t)
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	finished := make(chan error, 1)
	var seen []string
	go func() {
		stop, err := d.Register(t.Context(), "a", cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				pod := obj.(*corev1.Pod)
				seen = append(seen, "add "+string(pod.UID))
				if pod.UID == original.UID {
					close(started)
					<-release
				}
			},
			UpdateFunc: func(_, _ interface{}) { seen = append(seen, "buffered update") },
			DeleteFunc: func(obj interface{}) { seen = append(seen, "delete "+string(obj.(*corev1.Pod).UID)) },
		}, func(context.Context, []interface{}) error { return nil })
		if err == nil {
			stop()
		}
		finished <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial add did not run")
	}

	replacement := original.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "replacement", "2"
	if err := d.watchFactory.PodInformer().GetStore().Update(replacement); err != nil {
		t.Fatal(err)
	}
	d.mu.RLock()
	a := d.handlers["a"]
	d.mu.RUnlock()
	buffered := make(chan struct{})
	go func() {
		for range startupEventLimit + 1 {
			a.deliver(Event{Old: original, New: replacement})
		}
		close(buffered)
	}()
	select {
	case <-buffered:
	case <-time.After(5 * time.Second):
		t.Fatal("buffer overflow blocked pod delivery")
	}
	close(release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not finish after overflow")
	}
	if want := []string{"add pod", "delete pod", "add replacement"}; !slices.Equal(seen, want) {
		t.Fatalf("callbacks after overflow: got %v, want %v", seen, want)
	}
}
