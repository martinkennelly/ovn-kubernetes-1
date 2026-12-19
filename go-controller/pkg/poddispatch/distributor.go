// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package poddispatch delivers pod events to network controllers sharing a watch.
package poddispatch

import (
	"context"
	"fmt"
	"sync"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type Event struct {
	Old *corev1.Pod // nil on add
	New *corev1.Pod // nil on delete
}

// Recipients returns network names. A nil set forwards the event to all
// registrations so existing filters and retries handle ambiguous events.
// An empty, non-nil set delivers the event to no one.
type Recipients func(Event) sets.Set[string]

type Distributor struct {
	watchFactory *factory.WatchFactory
	recipients   Recipients
	watch        *factory.Handler

	mu       sync.RWMutex
	handlers map[string]*registration
}

type registration struct {
	mu      sync.RWMutex
	handler cache.ResourceEventHandler
}

func New(wf *factory.WatchFactory, recipients Recipients) *Distributor {
	return &Distributor{
		watchFactory: wf,
		recipients:   recipients,
		handlers:     make(map[string]*registration),
	}
}

func (d *Distributor) Start() error {
	handler, err := d.watchFactory.AddPodHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { d.dispatch(Event{New: obj.(*corev1.Pod)}) },
		UpdateFunc: func(old, new interface{}) { d.dispatch(Event{Old: old.(*corev1.Pod), New: new.(*corev1.Pod)}) },
		DeleteFunc: func(obj interface{}) { d.dispatch(Event{Old: obj.(*corev1.Pod)}) },
	}, nil)
	if err == nil {
		d.watch = handler
	}
	return err
}

func (d *Distributor) Stop() {
	if d.watch != nil {
		d.watchFactory.RemovePodHandler(d.watch)
		d.watch = nil
	}
}

// Register publishes the registration before taking its startup snapshot.
// Events for this network wait for startup sync and initial adds to finish.
// Other registrations can start independently.
func (d *Distributor) Register(ctx context.Context, network string, handler cache.ResourceEventHandler,
	syncExisting func(context.Context, []interface{}) error,
) (func(), error) {
	entry := &registration{}
	entry.mu.Lock()
	defer entry.mu.Unlock()

	d.mu.Lock()
	if _, exists := d.handlers[network]; exists {
		d.mu.Unlock()
		return nil, fmt.Errorf("pod handler already registered for network %q", network)
	}
	d.handlers[network] = entry
	d.mu.Unlock()

	remove := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.handlers[network] == entry {
			delete(d.handlers, network)
		}
	}

	pods, err := d.watchFactory.GetAllPods()
	if err != nil {
		remove()
		return nil, err
	}
	// Give sync the full snapshot, as WatchResource does. The controller also
	// uses this pass to clean up stale allocations or logical ports.
	items := make([]interface{}, 0, len(pods))
	for _, pod := range pods {
		items = append(items, pod)
	}
	err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, time.Minute, true, func(context.Context) (bool, error) {
		if err := syncExisting(ctx, items); err != nil {
			klog.Warningf("Initial pod sync for network %q failed and will retry: %v", network, err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		remove()
		return nil, fmt.Errorf("initial pod sync for network %q: %w", network, err)
	}
	for _, pod := range pods {
		targets := d.recipients(Event{New: pod})
		if targets == nil || targets.Has(network) {
			handler.OnAdd(pod, false)
		}
	}
	entry.handler = handler

	return func() {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		entry.handler = nil
		remove()
	}, nil
}

func (d *Distributor) dispatch(event Event) {
	targets := d.recipients(event)
	d.mu.RLock()
	entries := make([]*registration, 0, len(targets))
	if targets == nil {
		for _, entry := range d.handlers {
			entries = append(entries, entry)
		}
	} else {
		for network := range targets {
			if entry := d.handlers[network]; entry != nil {
				entries = append(entries, entry)
			}
		}
	}
	d.mu.RUnlock()

	for _, entry := range entries {
		entry.deliver(event)
	}
}

func (r *registration) deliver(event Event) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.handler == nil {
		return
	}
	switch {
	case event.New == nil:
		r.handler.OnDelete(event.Old)
	case event.Old == nil:
		r.handler.OnAdd(event.New, false)
	default:
		r.handler.OnUpdate(event.Old, event.New)
	}
}

// PrimaryNetwork routes ordinary pods that have no explicit attachments.
// Cleanup, explicit attachments and unresolved membership use the existing
// handlers because the current primary network may not describe all owners.
func PrimaryNetwork(resolve func(namespace string) (string, error)) Recipients {
	return func(event Event) sets.Set[string] {
		pod := event.New
		if pod == nil || util.PodCompleted(pod) || pod.DeletionTimestamp != nil ||
			pod.Annotations[nadapi.NetworkAttachmentAnnot] != "" {
			return nil
		}
		if event.Old != nil && event.Old.Annotations[nadapi.NetworkAttachmentAnnot] != "" {
			return nil
		}
		name, err := resolve(pod.Namespace)
		if err != nil || name == "" {
			return nil
		}
		return sets.New(name)
	}
}
