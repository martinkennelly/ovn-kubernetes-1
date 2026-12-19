// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type terminalPodEventHandler struct {
	DefaultEventHandler
	pod        *corev1.Pod
	adds       int
	updates    int
	deletePod  func(*corev1.Pod, interface{}) error
	cacheEntry interface{}
}

func (h *terminalPodEventHandler) AddResource(context.Context, interface{}, bool) error {
	h.adds++
	return nil
}

func (h *terminalPodEventHandler) UpdateResource(context.Context, interface{}, interface{}, bool) error {
	h.updates++
	return nil
}

func (h *terminalPodEventHandler) DeleteResource(_ context.Context, obj, cachedObj interface{}) error {
	return h.deletePod(obj.(*corev1.Pod), cachedObj)
}

func (h *terminalPodEventHandler) GetResourceFromInformerCache(string) (interface{}, error) {
	return h.pod, nil
}

func (h *terminalPodEventHandler) GetInternalCacheEntry(interface{}) interface{} {
	return h.cacheEntry
}

func (h *terminalPodEventHandler) IsObjectInTerminalState(obj interface{}) bool {
	return util.PodCompleted(obj.(*corev1.Pod))
}

func (h *terminalPodEventHandler) FilterOutResource(interface{}) bool { return false }

func TestWatchWithStartsRetriesAfterRegistration(t *testing.T) {
	stop := make(chan struct{})
	var done sync.WaitGroup
	t.Cleanup(func() {
		close(stop)
		done.Wait()
	})

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "pod"}}
	handler := &terminalPodEventHandler{pod: pod}
	r := NewRetryFramework("test", stop, &done, nil, &ResourceHandler{ObjType: factory.PodType, EventHandler: handler})
	registrationErr := errors.New("registration failed")
	_, err := r.WatchWith(t.Context(), "network", func(context.Context, string, cache.ResourceEventHandler, func(context.Context, []interface{}) error) (func(), error) {
		return nil, registrationErr
	})
	require.ErrorIs(t, err, registrationErr)
	noRetryLoop := make(chan struct{})
	go func() {
		done.Wait()
		close(noRetryLoop)
	}()
	select {
	case <-noRetryLoop:
	case <-time.After(time.Second):
		t.Fatal("retry loop started after failed registration")
	}

	unregistered := false
	unregister, err := r.WatchWith(t.Context(), "network", func(ctx context.Context, key string, events cache.ResourceEventHandler, syncExisting func(context.Context, []interface{}) error) (func(), error) {
		require.Equal(t, "network", key)
		require.NoError(t, syncExisting(ctx, []interface{}{pod}))
		events.OnAdd(pod, true)
		return func() { unregistered = true }, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, handler.adds)
	r.RequestRetryObjs()
	require.Eventually(t, func() bool { return len(r.retryChan) == 0 }, time.Second, time.Millisecond)
	unregister()
	require.True(t, unregistered)
}

func TestResourceRetryCompletedPod(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		completedBeforeQueue bool
		alreadyProcessed     bool
		pendingDeletion      bool
		replacement          bool
		failDeleteOnce       bool
		updateRetry          bool
	}{
		{name: "completed before enqueue", completedBeforeQueue: true},
		{name: "completed before retry"},
		{name: "already cleaned up", alreadyProcessed: true},
		{name: "terminal cleanup fails", failDeleteOnce: true},
		{name: "terminal cleanup still pending", alreadyProcessed: true, pendingDeletion: true, failDeleteOnce: true},
		{name: "replacement waits for old cleanup", pendingDeletion: true, replacement: true, failDeleteOnce: true},
		{name: "update retry becomes cleanup", updateRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "pod", UID: "current"},
				Spec:       corev1.PodSpec{NodeName: "node"},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			completed := pod.DeepCopy()
			completed.Status.Phase = corev1.PodSucceeded
			handler := &terminalPodEventHandler{pod: pod, cacheEntry: "current cached state"}
			r := NewRetryFramework("test", nil, nil, nil, &ResourceHandler{
				ObjType:                factory.PodType,
				NeedsUpdateDuringRetry: tc.updateRetry,
				EventHandler:           handler,
			})
			key, err := GetResourceKey(pod)
			require.NoError(t, err)
			if tc.alreadyProcessed {
				r.terminatedObjects.Store(key, true)
			}
			oldPod := pod.DeepCopy()
			if tc.replacement {
				oldPod.UID = "old"
			}
			if tc.pendingDeletion {
				r.initRetryObjWithDelete(oldPod, key, "pending cached state", true)
			}
			if tc.completedBeforeQueue {
				handler.pod = completed
			}
			// A delayed retry request can enqueue a running snapshot after completion.
			require.NoError(t, r.AddRetryObjWithAddNoBackoff(pod))
			if tc.updateRetry {
				r.initRetryObjWithUpdate(pod, pod, key)
			}
			handler.pod = completed

			var deleted []types.UID
			failDelete := tc.failDeleteOnce
			handler.deletePod = func(deleting *corev1.Pod, cachedObj interface{}) error {
				if tc.pendingDeletion && len(deleted) == 0 {
					require.Equal(t, oldPod.UID, deleting.UID)
					require.Equal(t, "pending cached state", cachedObj)
				} else {
					require.Equal(t, completed, deleting)
					require.Equal(t, handler.cacheEntry, cachedObj)
				}
				if failDelete {
					failDelete = false
					return errors.New("cleanup failed")
				}
				deleted = append(deleted, deleting.UID)
				return nil
			}

			r.resourceRetry(key, time.Now())
			if tc.failDeleteOnce {
				entry, found := r.getRetryObj(key)
				require.True(t, found, "failed cleanup must remain retryable")
				require.NotNil(t, entry.oldObj)
				require.EqualValues(t, 1, entry.failedAttempts)
				r.setRetryObjWithNoBackoff(entry)
				r.resourceRetry(key, time.Now())
			}
			var expected []types.UID
			if tc.pendingDeletion {
				expected = append(expected, oldPod.UID)
			}
			if !tc.alreadyProcessed {
				expected = append(expected, pod.UID)
			}
			require.Equal(t, expected, deleted)
			require.Zero(t, handler.adds)
			require.Zero(t, handler.updates)
			_, found := r.getRetryObj(key)
			require.False(t, found)
		})
	}
}
