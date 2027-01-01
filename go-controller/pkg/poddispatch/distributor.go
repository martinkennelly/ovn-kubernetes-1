// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package poddispatch delivers pod events to network controllers sharing a watch.
package poddispatch

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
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

const startupEventLimit = 4096

type registration struct {
	mu       sync.RWMutex
	handler  cache.ResourceEventHandler
	pending  []Event
	overflow bool
	stopped  bool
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
// Events for this network queue until startup sync and initial adds finish.
// During that time dispatch can continue to other registrations.
func (d *Distributor) Register(ctx context.Context, network string, handler cache.ResourceEventHandler,
	syncExisting func(context.Context, []interface{}) error,
) (func(), error) {
	entry := &registration{}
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

	stop := func() {
		entry.mu.Lock()
		entry.stopped = true
		entry.handler = nil
		entry.pending = nil
		entry.mu.Unlock()
		remove()
	}

	delivered := make(map[cache.ObjectName]*corev1.Pod)
	for {
		err := d.syncStartupPods(ctx, network, handler, syncExisting, delivered)
		if err != nil {
			stop()
			return nil, fmt.Errorf("initial pod sync for network %q: %w", network, err)
		}
		for {
			if err := ctx.Err(); err != nil {
				stop()
				return nil, fmt.Errorf("initial pod delivery for network %q: %w", network, err)
			}
			entry.mu.Lock()
			pending, overflow := entry.pending, entry.overflow
			entry.pending, entry.overflow = nil, false
			if len(pending) == 0 && !overflow {
				entry.handler = handler
				entry.mu.Unlock()
				return stop, nil
			}
			entry.mu.Unlock()
			if overflow {
				// The next snapshot covers changes that could not be
				// buffered. New events queue while it is being taken.
				break
			}
			for _, event := range pending {
				deliverToHandler(handler, event)
				if event.New == nil {
					delete(delivered, podKey(event.Old))
				} else {
					delivered[podKey(event.New)] = event.New
				}
			}
		}
	}
}

func podKey(pod *corev1.Pod) cache.ObjectName {
	return cache.NewObjectName(pod.Namespace, pod.Name)
}

// An overflow can occur after initial callbacks have run. Reconcile the new
// snapshot with those callbacks as well as rerunning the full startup sync.
func (d *Distributor) syncStartupPods(
	ctx context.Context, network string, handler cache.ResourceEventHandler,
	syncExisting func(context.Context, []interface{}) error, delivered map[cache.ObjectName]*corev1.Pod,
) error {
	pods, err := d.watchFactory.GetAllPods()
	if err != nil {
		return err
	}
	items := make([]interface{}, 0, len(pods))
	for _, pod := range pods {
		items = append(items, pod)
	}
	if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, time.Minute, true, func(context.Context) (bool, error) {
		if err := syncExisting(ctx, items); err != nil {
			klog.Warningf("Initial pod sync for network %q failed and will retry: %v", network, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return err
	}

	selected := make(map[cache.ObjectName]*corev1.Pod)
	for _, pod := range pods {
		targets := d.recipients(Event{New: pod})
		if targets == nil || targets.Has(network) {
			selected[podKey(pod)] = pod
		}
	}
	for key, old := range delivered {
		if current := selected[key]; current == nil || current.UID != old.UID {
			handler.OnDelete(old)
		}
	}
	clear(delivered)
	for _, pod := range pods {
		key := podKey(pod)
		if selected[key] != nil {
			handler.OnAdd(pod, false)
			delivered[key] = pod
		}
	}
	return nil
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
	if r.handler != nil {
		defer r.mu.RUnlock()
		deliverToHandler(r.handler, event)
		return
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.stopped:
	case r.handler != nil:
		// Startup completed between acquiring the two locks.
		deliverToHandler(r.handler, event)
	case r.overflow:
	case len(r.pending) == startupEventLimit:
		r.pending = nil
		r.overflow = true
	default:
		r.pending = append(r.pending, event)
	}
}

func deliverToHandler(handler cache.ResourceEventHandler, event Event) {
	switch {
	case event.New == nil:
		handler.OnDelete(event.Old)
	case event.Old == nil:
		handler.OnAdd(event.New, false)
	default:
		handler.OnUpdate(event.Old, event.New)
	}
}
