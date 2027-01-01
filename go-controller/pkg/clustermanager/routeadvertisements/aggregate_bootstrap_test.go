// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"errors"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	controllerutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	ratypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1"
	ralisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/listers/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

type pausedRAList struct {
	ralisters.RouteAdvertisementsLister
	listed chan struct{}
	resume chan struct{}
}

func (l pausedRAList) List(selector labels.Selector) ([]*ratypes.RouteAdvertisements, error) {
	ras, err := l.RouteAdvertisementsLister.List(selector)
	close(l.listed)
	<-l.resume
	return ras, err
}

type bootstrapRAQueue struct {
	controllerutil.Controller
	keys []string
}

func (q *bootstrapRAQueue) Reconcile(key string) { q.keys = append(q.keys, key) }
func (q *bootstrapRAQueue) ReconcileAll()        {}

func TestAggregateBootstrapReplaysDeletedOwner(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0", generatedFRRConfig("old", "old-node", true))
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	c.aggregate = c.newAggregateController()
	ras := c.raClient.K8sV1().RouteAdvertisements()
	other := (&testRA{Name: "other", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	_, err := ras.Create(ctx, other, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(other.Name); return err }).Should(gomega.Succeed())

	queue := &bootstrapRAQueue{Controller: c.raController}
	c.raController = queue
	lister := pausedRAList{c.raLister, make(chan struct{}), make(chan struct{})}
	c.raLister = lister
	finished := make(chan error, 1)
	go func() { finished <- c.bootstrapAggregatePublisher(ctx) }()
	t.Cleanup(func() {
		select {
		case <-lister.resume:
		default:
			close(lister.resume)
		}
	})
	<-lister.listed
	g.Expect(ras.Delete(ctx, "ra", metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(func() bool {
		_, err := lister.Get("ra")
		return apierrors.IsNotFound(err)
	}).Should(gomega.BeTrue())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	close(lister.resume)
	g.Expect(<-finished).To(gomega.Succeed())
	c.raLister = lister.RouteAdvertisementsLister
	g.Expect(queue.keys).To(gomega.Equal([]string{"ra"}))

	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	g.Expect(c.reconcile(ctx, queue.keys[0])).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "other")).To(gomega.Succeed())
	g.Expect(c.aggregate.store.snapshot(key).fragments).To(gomega.HaveLen(1))
	g.Expect(c.aggregate.store.snapshot(key).fragments[0].owner.name).To(gomega.Equal("other"))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
	nad := config.Default.ClusterDefaultNetworkNAD
	g.Eventually(func() string {
		current, err := c.nadLister.NetworkAttachmentDefinitions(nad.Namespace).Get(nad.Name)
		if err != nil {
			return err.Error()
		}
		return current.Annotations[types.OvnRouteAdvertisementsKey]
	}).Should(gomega.Equal(`["other"]`))
}

func TestAggregateRestartHoldsUnfencedLegacyHandoff(t *testing.T) {
	for _, test := range []struct {
		name, inventory string
	}{
		{"shard with owner UID", "ra/ra-uid"},
		{"shard with owner name only", "ra"},
		{"older shard without inventory", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			tt := newFRRReconcileTest(t, g, "eth0")
			config.OVNKubernetesFeature.EnableEVPN = false
			config.Default.Transport = types.NetworkTransportNoOverlay
			tt.useTypedPeeringTemplate()
			tt.allowFRRDryRunWrites()
			ctx, c := t.Context(), tt.c
			owner := (&testRA{Name: "ra", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
			owner.UID, owner.Generation = "ra-uid", 1
			tt.updateRA(owner)
			key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
			c.aggregate = c.newAggregateController()
			g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
			g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
			before, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(before).To(gomega.HaveLen(1))

			frrAPI := c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace)
			if before[0].Annotations[aggregateOwnersKey] != test.inventory {
				if test.inventory == "" {
					delete(before[0].Annotations, aggregateOwnersKey)
				} else {
					before[0].Annotations[aggregateOwnersKey] = test.inventory
				}
				before[0], err = frrAPI.Update(ctx, before[0], metav1.UpdateOptions{})
				g.Expect(err).NotTo(gomega.HaveOccurred())
			}
			template, err := frrAPI.Get(ctx, key.template, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			template.Spec.Raw.Config = "router bgp 1\nexit\n"
			_, err = frrAPI.Update(ctx, template, metav1.UpdateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			tt.waitForFRRCache()

			legacyCreates := 0
			c.frrClient.(Fake).PrependReactor("create", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
				create := action.(clienttesting.CreateAction)
				cfg := create.GetObject().(*frrtypes.FRRConfiguration)
				if cfg.Labels[types.OvnRouteAdvertisementsKey] == "ra" {
					legacyCreates++
					return true, nil, errors.New("legacy create failed")
				}
				return false, nil, nil
			})

			c.aggregate = c.newAggregateController()
			g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
			g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
			tt.expectRAStatus(false, true)
			current, err := c.raClient.K8sV1().RouteAdvertisements().Get(ctx, "ra", metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(current.Status.Status).To(gomega.ContainSubstring("restore an aggregate-compatible configuration"))
			g.Expect(legacyCreates).To(gomega.BeZero(), "an unfenced handoff must preserve the shard without attempting a legacy create")
			after, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(after).To(gomega.Equal(before))

			g.Expect(c.raClient.K8sV1().RouteAdvertisements().Delete(ctx, "ra", metav1.DeleteOptions{})).To(gomega.Succeed())
			g.Eventually(func() bool {
				_, err := c.raLister.Get("ra")
				return apierrors.IsNotFound(err)
			}).Should(gomega.BeTrue())
			g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
			g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
			after, err = c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(after).To(gomega.BeEmpty())
		})
	}
}

func TestAggregateRestartDoesNotAttributeDeletedUIDToLegacyReplacement(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}

	previous := (&testRA{Name: "ra", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	previous.UID, previous.Generation = "old-owner", 1
	tt.updateRA(previous)

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	before, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(before).To(gomega.HaveLen(1))
	g.Expect(before[0].Annotations[aggregateOwnersKey]).To(gomega.Equal("ra/old-owner"))

	// The controller only sees the replacement after restart.
	ras := c.raClient.K8sV1().RouteAdvertisements()
	g.Expect(ras.Delete(ctx, previous.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
	replacement := (&testRA{Name: previous.Name, AdvertisePods: true, AdvertiseEgressIPs: true, SelectsDefault: true}).RouteAdvertisements()
	replacement.UID, replacement.Generation = "new-owner", 1
	_, err = ras.Create(ctx, replacement, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() bool {
		current, err := c.raLister.Get(replacement.Name)
		return err == nil && current.UID == replacement.UID
	}).Should(gomega.BeTrue())
	tt.updateNodeSubnets("node", `{"default":"1.1.9.0/24"}`)

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.aggregate.store.groupHold(key)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	after, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(after).To(gomega.BeEmpty())

	g.Expect(c.reconcile(ctx, replacement.Name)).To(gomega.Succeed())
	tt.expectRAStatus(true, false)
	legacy := tt.generatedConfigs(replacement.Name)
	g.Expect(legacy).To(gomega.HaveLen(1))
	g.Expect(legacy["ra/frrConfig/node"].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.9.0/24"}))
}

func TestAggregateRestartAfterPartialShardWrite(t *testing.T) {
	tests := []struct {
		name, staleInventory string
		hold                 bool
	}{
		{name: "owner on stale per-shard inventory", staleInventory: "ra/live-uid", hold: true},
		{name: "old replicated inventory beside new per-shard inventory", staleInventory: "other/other-uid,ra/live-uid", hold: true},
		{name: "inventory-free stale shard beside tracked shard", hold: true},
		{name: "incomplete stale inventory beside tracked shard", staleInventory: "other/other-uid,", hold: true},
		{name: "stale UID belongs to deleted owner", staleInventory: "ra/deleted-uid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			tt := newFRRReconcileTest(t, g, "eth0")
			config.OVNKubernetesFeature.EnableEVPN = false
			config.Default.Transport = types.NetworkTransportNoOverlay
			tt.useTypedPeeringTemplate()
			tt.allowFRRDryRunWrites()
			ctx, c := t.Context(), tt.c
			key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}

			ra := (&testRA{Name: "ra", AdvertisePods: true, AdvertiseEgressIPs: true, SelectsDefault: true}).RouteAdvertisements()
			ra.UID, ra.Generation = "live-uid", 2
			tt.updateRA(ra)
			other := (&testRA{Name: "other", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
			other.UID, other.Generation = "other-uid", 1
			ras := c.raClient.K8sV1().RouteAdvertisements()
			_, err := ras.Create(ctx, other, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Eventually(func() error { _, err := c.raLister.Get(other.Name); return err }).Should(gomega.Succeed())

			result := c.generateFRRConfigurations(ctx, other)
			g.Expect(result.failureError()).To(gomega.Succeed())
			fragments, supported, err := c.aggregateFragments(other, &result)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(supported).To(gomega.BeTrue())
			g.Expect(fragments).To(gomega.HaveKey(key))
			desired, err := planAggregateShards(key, []aggregateFragment{{
				owner: ownerForRA(other.Name, other), config: fragments[key],
			}}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(desired).To(gomega.HaveKey(0))

			stale := desired[0].DeepCopy()
			stale.Name = key.baseName() + "-1"
			stale.Annotations[aggregateShardKey] = "1"
			stale.Spec.BGP.Routers[0].Prefixes = []string{"1.1.9.0/24"}
			if test.staleInventory == "" {
				delete(stale.Annotations, aggregateOwnersKey)
			} else {
				stale.Annotations[aggregateOwnersKey] = test.staleInventory
			}
			frr := c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace)
			stale, err = frr.Create(ctx, stale, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())

			failDelete := true
			c.frrClient.(Fake).PrependReactor("delete", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if failDelete && action.(clienttesting.DeleteAction).GetName() == stale.Name {
					return true, nil, errors.New("injected obsolete shard delete failure")
				}
				return false, nil, nil
			})
			g.Expect(c.writeAggregateShards(ctx, key, map[int]*frrtypes.FRRConfiguration{1: stale}, desired)).
				To(gomega.MatchError(gomega.ContainSubstring("injected obsolete shard delete failure")))
			failDelete = false
			partial, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(partial).To(gomega.HaveLen(2))
			g.Expect(partial[0].Annotations[aggregateOwnersKey]).To(gomega.Equal("other/other-uid"))

			c.aggregate = c.newAggregateController()
			g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
			g.Expect(c.reconcile(ctx, ra.Name)).To(gomega.Succeed())
			after, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			if test.hold {
				g.Expect(c.aggregate.store.groupHold(key)).To(gomega.MatchError(gomega.ContainSubstring("before changing publication mode")))
				g.Expect(after).To(gomega.Equal(partial))
				g.Expect(tt.generatedConfigs(ra.Name)).To(gomega.BeEmpty())
				return
			}

			g.Expect(c.aggregate.store.groupHold(key)).To(gomega.Succeed())
			g.Expect(after).To(gomega.HaveLen(1))
			g.Expect(after).To(gomega.HaveKey(0))
			g.Expect(tt.generatedConfigs(ra.Name)).To(gomega.HaveLen(1))
		})
	}
}
