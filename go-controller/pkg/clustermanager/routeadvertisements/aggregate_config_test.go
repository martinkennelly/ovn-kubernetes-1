// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	"github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	clienttesting "k8s.io/client-go/testing"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestShardedFRRAggregateKeepsOtherVRFsOnWithdrawal(t *testing.T) {
	const count = 500
	raw := frrtypes.RawConfig{Priority: 10, Config: "router bgp 64512\nexit\n"}
	fragments := make([]*frrtypes.FRRConfiguration, 0, count)
	for i := range count {
		prefix := fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
		vrf := fmt.Sprintf("cudn-%03d", i)
		fragments = append(fragments, &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			Raw: raw,
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{
				{ASN: 64512, Prefixes: []string{prefix}, Imports: []frrtypes.Import{{VRF: vrf}}},
				{ASN: 64512, VRF: vrf, Imports: []frrtypes.Import{{VRF: "default"}}},
			}},
		}})
	}

	key := aggregateKey{namespace: "frr", template: "peering", node: "worker"}
	store := newAggregateStore()
	owner := func(index int) fragmentOwner {
		name := fmt.Sprintf("ra-%d", index)
		return fragmentOwner{name: name, uid: ktypes.UID(name), generation: 1}
	}
	var workers sync.WaitGroup
	for _, start := range []int{0, 1} {
		workers.Go(func() {
			for i := start; i < len(fragments); i += 2 {
				store.replace(owner(i), map[aggregateKey]*frrtypes.FRRConfiguration{key: fragments[i]})
			}
		})
	}
	workers.Wait()
	store.replace(owner(count), map[aggregateKey]*frrtypes.FRRConfiguration{key: fragments[0]})

	controller := &Controller{frrClient: frrfake.NewSimpleClientset()}
	publish := func() map[int]*frrtypes.FRRConfiguration {
		t.Helper()
		existing, err := controller.readAggregateShards(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		shards, err := planAggregateShards(key, store.snapshot(key).fragments, existing)
		if err != nil {
			t.Fatal(err)
		}
		if err := controller.writeAggregateShards(t.Context(), key, existing, shards); err != nil {
			t.Fatal(err)
		}
		return shards
	}
	initial := publish()
	if len(initial) != 11 || initial[0].Spec.Raw != raw {
		t.Fatalf("expected 11 shards and the shared raw config in shard zero, got %d shards", len(initial))
	}
	for number, shard := range initial {
		vrfs := sets.New[string]()
		for _, router := range shard.Spec.BGP.Routers {
			vrf := router.VRF
			if vrf == "" {
				vrf = "default"
			}
			vrfs.Insert(vrf)
		}
		for _, router := range shard.Spec.BGP.Routers {
			for _, imported := range router.Imports {
				if !vrfs.Has(imported.VRF) {
					t.Fatalf("shard %d has an import of %s without a local router", number, imported.VRF)
				}
			}
		}
	}
	store.replace(owner(0), nil)
	shared := publish()
	if !sameAggregateSpecs(initial, shared) {
		t.Fatal("withdrawing one of two owners changed the published routes")
	}
	store.replace(owner(count), nil)
	withdrawn := publish()
	changed := 0
	for number, before := range initial {
		after := withdrawn[number]
		if after == nil || len(after.Spec.BGP.Routers) > aggregateRoutersPerShard {
			t.Fatalf("shard %d disappeared or exceeds the router limit", number)
		}
		if !reflect.DeepEqual(after.Spec, before.Spec) {
			changed++
		}
	}
	if changed != 1 || len(withdrawn[0].Spec.BGP.Routers[0].Prefixes) != len(initial[0].Spec.BGP.Routers[0].Prefixes)-1 ||
		shardRoutes(withdrawn[0]).Has(shardRoute{kind: "router", vrf: "cudn-000"}) {
		t.Fatalf("withdrawal affected %d shards or kept the withdrawn VRF or prefix", changed)
	}
}

func TestAggregateReconcilePublishesBeforeAcknowledgingRA(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	c := tt.c
	c.aggregate = c.newAggregateController()

	// The client-go tracker does not implement dry-run admission.
	client := tt.fakeClientset.FRRClient.(*frrfake.Clientset)
	conflict := true
	client.PrependReactor("create", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create := action.(clienttesting.CreateActionImpl)
		if len(create.GetCreateOptions().DryRun) != 0 {
			return true, create.GetObject(), nil
		}
		if conflict {
			conflict = false
			return true, nil, apierrors.NewConflict(create.GetResource().GroupResource(), "shard", fmt.Errorf("concurrent write"))
		}
		return false, nil, nil
	})

	ctx := t.Context()
	tt.useTypedPeeringTemplate()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.aggregate.store.keys()).To(gomega.HaveLen(1))
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	raAPI := tt.fakeClientset.RouteAdvertisementsClient.K8sV1().RouteAdvertisements()
	before, err := raAPI.Get(ctx, "ra", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(before.Status.Conditions).To(gomega.BeEmpty())

	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	g.Expect(apierrors.IsConflict(c.reconcileAggregate(ctx, key.String()))).To(gomega.BeTrue())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	before, err = raAPI.Get(ctx, "ra", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(before.Status.Conditions).To(gomega.BeEmpty())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	tt.expectRAStatus(true, false)
	shards, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards).To(gomega.HaveLen(1))
	g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.0.0/24"}))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
}

func TestAggregateRetriesARejectedFragmentAfterWithdrawal(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	c := tt.c
	c.aggregate = c.newAggregateController()
	c.aggregate.ready.Store(true)
	tt.allowFRRDryRunWrites()

	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	first, next := fragmentOwner{name: "ra-a", uid: "a"}, fragmentOwner{name: "ra-b", uid: "b"}
	set := func(owner fragmentOwner, asn uint32, prefix string) {
		t.Helper()
		config := &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{ASN: asn, Prefixes: []string{prefix}}}},
		}}
		c.aggregate.store.replace(owner, map[aggregateKey]*frrtypes.FRRConfiguration{key: config})
		g.Expect(c.reconcileAggregate(t.Context(), key.String())).To(gomega.Succeed())
	}
	set(first, 64512, "10.0.0.0/24")
	set(next, 64513, "10.0.1.0/24")
	ready, failures := c.aggregate.store.outcome(next.name)
	g.Expect(ready).To(gomega.BeTrue())
	g.Expect(failures).To(gomega.ConsistOf(gomega.MatchError(gomega.ContainSubstring("incompatible BGP router settings"))))
	shards, err := c.readAggregateShards(t.Context(), key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"10.0.0.0/24"}))

	c.aggregate.store.replace(first, nil)
	g.Expect(c.reconcileAggregate(t.Context(), key.String())).To(gomega.Succeed())
	ready, failures = c.aggregate.store.outcome(next.name)
	g.Expect(ready).To(gomega.BeTrue())
	g.Expect(failures).To(gomega.BeEmpty())
	shards, err = c.readAggregateShards(t.Context(), key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"10.0.1.0/24"}))
}

func (tt *frrReconcileTest) useTypedPeeringTemplate() {
	tt.t.Helper()
	ctx := tt.t.Context()
	frrAPI := tt.fakeClientset.FRRClient.ApiV1beta1().FRRConfigurations("frrNamespace")
	template, err := frrAPI.Get(ctx, "frrConfig", metav1.GetOptions{})
	tt.g.Expect(err).NotTo(gomega.HaveOccurred())
	template.Spec.Raw = frrtypes.RawConfig{}
	_, err = frrAPI.Update(ctx, template, metav1.UpdateOptions{})
	tt.g.Expect(err).NotTo(gomega.HaveOccurred())
	tt.waitForFRRCache()
}

func TestAggregateMetricsCountOnlyAdmittedOwnerPrefixes(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	enabled := config.Metrics.EnableScaleMetrics
	config.Metrics.EnableScaleMetrics = true
	t.Cleanup(func() {
		config.Metrics.EnableScaleMetrics = enabled
		metrics.DeleteRouteAdvertisementMetrics("other")
	})
	tt.allowFRRDryRunWrites()
	c := tt.c
	c.aggregate = c.newAggregateController()
	c.aggregate.ready.Store(true)
	ctx := t.Context()
	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	a, b := fragmentOwner{name: "ra", uid: "a"}, fragmentOwner{name: "other", uid: "b"}
	fragment := func(prefix string) map[aggregateKey]*frrtypes.FRRConfiguration {
		return map[aggregateKey]*frrtypes.FRRConfiguration{key: {
			Spec: frrtypes.FRRConfigurationSpec{BGP: frrtypes.BGPConfig{
				Routers: []frrtypes.Router{{ASN: 64512, Prefixes: []string{prefix}}},
			}},
		}}
	}
	c.aggregate.store.replace(a, fragment("10.0.0.0/24"))
	c.aggregate.store.replace(b, fragment("10.0.1.0/24"))
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	shards, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards).To(gomega.HaveLen(1))
	g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.ConsistOf("10.0.0.0/24", "10.0.1.0/24"))

	record := func(name string) {
		t.Helper()
		_, err := c.updateFRRConfigurations(ctx, name, &frrGenerationResult{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
	}
	record(a.name)
	record(b.name)
	expectFRRMetrics(t, a.name, 1, 1, 0)
	expectFRRMetrics(t, b.name, 1, 1, 0)

	c.aggregate.store.replace(a, nil)
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	record(a.name)
	record(b.name)
	expectFRRMetrics(t, a.name, 0, 0, 0)
	expectFRRMetrics(t, b.name, 1, 1, 0)
}

func TestAggregateIsolationHoldsWhenPublishedOwnersDiffer(t *testing.T) {
	g := gomega.NewWithT(t)
	key := aggregateKey{namespace: "frr", template: "peering", node: "worker"}
	fragment := func(name, uid string, asn uint32) aggregateFragment {
		return aggregateFragment{
			owner: fragmentOwner{name: name, uid: ktypes.UID(uid)},
			config: &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
				BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{ASN: asn, Prefixes: []string{"10.0.0.0/24"}}}},
			}},
		}
	}
	previous := fragment("ra", "previous", 64512)
	published := fragment("ra", "replacement", 64512)
	conflict := fragment("conflict", "conflict", 64513)
	existing, err := planAggregateShards(key, []aggregateFragment{published}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(existing).To(gomega.HaveKey(0))
	client := frrfake.NewSimpleClientset(existing[0])
	client.PrependReactor("update", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateActionImpl)
		return len(update.GetUpdateOptions().DryRun) != 0, update.GetObject(), nil
	})
	c := &Controller{frrClient: client}

	// A failed publication changed the persisted UID but left the routes
	// identical. Do not use the previous admission as an isolation baseline.
	_, failures, more, err := c.publishAggregateSnapshot(t.Context(), key,
		aggregateSnapshot{fragments: []aggregateFragment{previous, conflict}},
		aggregateSnapshot{fragments: []aggregateFragment{previous}})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(more).To(gomega.BeFalse())
	g.Expect(failures).To(gomega.HaveKeyWithValue("", gomega.MatchError(gomega.ContainSubstring("incompatible BGP router settings"))))
	after, err := c.readAggregateShards(t.Context(), key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(after).To(gomega.Equal(existing))
}
