// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"fmt"
	"testing"
	"time"

	nadtypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	"github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	rafake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/clientset/versioned/fake"
	ralisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/listers/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// The benchmarks below measure the per-reconcile reads and generation that
// grow with cluster size. They fill the informer indexers directly, so they
// exercise the controller's own work without API writes or informer startup.
// Run with:
//
//	go test -run '^$' -bench 'BenchmarkRA' -benchmem ./pkg/clustermanager/routeadvertisements/

// setBenchmarkConfig enables route advertisements for the benchmark and
// restores the global configuration afterwards.
func setBenchmarkConfig(b *testing.B) {
	b.Helper()
	oldDefault, oldFeatures, oldGateway := config.Default, config.OVNKubernetesFeature, config.Gateway
	b.Cleanup(func() {
		config.Default, config.OVNKubernetesFeature, config.Gateway = oldDefault, oldFeatures, oldGateway
	})
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet("10.0.0.0/8"), HostSubnetLength: 24}}
	config.Default.Transport = ""
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableRouteAdvertisements = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = false
	config.Gateway.Mode = config.GatewayModeShared
}

// newBenchmarkController returns a controller over a watch factory whose
// caches the caller fills through the informer indexers.
func newBenchmarkController(b *testing.B) (*Controller, *factory.WatchFactory) {
	b.Helper()
	setBenchmarkConfig(b)
	clients := util.GetOVNClientset().GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(clients)
	if err != nil {
		b.Fatalf("create cluster manager watch factory failed: %v", err)
	}
	b.Cleanup(wf.Shutdown)
	c := NewController(&networkmanager.FakeNetworkManager{}, wf, clients)
	// The controller's queues run from construction, even if it is not started.
	b.Cleanup(c.Stop)
	return c, wf
}

func benchmarkAdd(b *testing.B, indexer interface{ Add(interface{}) error }, obj interface{}) {
	b.Helper()
	if err := indexer.Add(obj); err != nil {
		b.Fatalf("add %T to cache failed: %v", obj, err)
	}
}

// BenchmarkRAGenerate measures generating one RA's configurations for the
// default network on every node, from one source configuration.
func BenchmarkRAGenerate(b *testing.B) {
	for _, nodeCount := range []int{12, 100, 500} {
		b.Run(fmt.Sprintf("nodes=%d", nodeCount), func(b *testing.B) {
			c, wf := newBenchmarkController(b)
			nad := (&testNAD{Name: config.Default.ClusterDefaultNetworkNAD.Name, Namespace: config.Default.ClusterDefaultNetworkNAD.Namespace, Network: types.DefaultNetworkName}).NAD()
			benchmarkAdd(b, wf.NADInformer().Informer().GetIndexer(), nad)
			for i := 0; i < nodeCount; i++ {
				node := (&testNode{
					Name:                     fmt.Sprintf("node-%04d", i),
					PrimaryAddressAnnotation: fmt.Sprintf(`{"ipv4":"172.16.%d.%d/24"}`, i/250, i%250+1),
					SubnetsAnnotation:        fmt.Sprintf(`{"default":"10.%d.%d.0/24"}`, i/256, i%256),
				}).Node()
				benchmarkAdd(b, wf.NodeCoreInformer().Informer().GetIndexer(), node)
			}
			source := (&testFRRConfig{
				Name:      "source",
				Namespace: "frr",
				Routers:   []*testRouter{{ASN: 64512, Neighbors: []*testNeighbor{{ASN: 64513, Address: "192.0.2.1"}}}},
			}).FRRConfiguration()
			benchmarkAdd(b, wf.FRRConfigurationsInformer().Informer().GetIndexer(), source)
			ra := (&testRA{Name: "benchmark", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				generated := c.generateFRRConfigurations(context.Background(), ra)
				if err := generated.failureError(); err != nil {
					b.Fatalf("generate RA configurations failed: %v", err)
				}
				if len(generated.frrConfigs) != nodeCount {
					b.Fatalf("generated %d configurations, want %d", len(generated.frrConfigs), nodeCount)
				}
			}
		})
	}
}

// BenchmarkRAListExisting measures looking up one RA's generated
// configurations in a cache holding the configurations of every RA.
func BenchmarkRAListExisting(b *testing.B) {
	const nodeCount = 100
	for _, raCount := range []int{40, 300} {
		b.Run(fmt.Sprintf("ras=%d/nodes=%d", raCount, nodeCount), func(b *testing.B) {
			c, wf := newBenchmarkController(b)
			indexer := wf.FRRConfigurationsInformer().Informer().GetIndexer()
			for r := 0; r < raCount; r++ {
				ra := fmt.Sprintf("ra-%03d", r)
				for n := 0; n < nodeCount; n++ {
					node := fmt.Sprintf("node-%04d", n)
					cfg := &frrtypes.FRRConfiguration{}
					cfg.Name = ra + "-" + node
					cfg.Namespace = "frr"
					cfg.Labels = map[string]string{
						types.OvnRouteAdvertisementsKey:     ra,
						types.OvnRouteAdvertisementsNodeKey: util.RouteAdvertisementsNodeLabel(node),
					}
					cfg.Annotations = map[string]string{types.OvnRouteAdvertisementsKey: ra + "/source/" + node}
					benchmarkAdd(b, indexer, cfg)
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				configs, err := c.listExistingFRRConfigurations("ra-000")
				if err != nil {
					b.Fatalf("list existing FRR configurations failed: %v", err)
				}
				if len(configs) != nodeCount {
					b.Fatalf("found %d configurations, want %d", len(configs), nodeCount)
				}
			}
		})
	}
}

// BenchmarkRAGetNADUpdates measures computing one RA's NAD annotation
// updates when it selects one network among many.
func BenchmarkRAGetNADUpdates(b *testing.B) {
	for _, nadCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("nads=%d", nadCount), func(b *testing.B) {
			c, wf := newBenchmarkController(b)
			ra := (&testRA{Name: "benchmark", AdvertisePods: true}).RouteAdvertisements()
			intent := util.NewRouteAdvertisementsIntent(ra)
			indexer := wf.NADInformer().Informer().GetIndexer()
			var selected *nadtypes.NetworkAttachmentDefinition
			for i := 0; i < nadCount; i++ {
				// Every NAD is already advertised by another RA, so each one
				// carries annotations that a full scan has to parse.
				nad := (&testNAD{
					Name:        "nad",
					Namespace:   fmt.Sprintf("ns-%04d", i),
					Network:     fmt.Sprintf("%snet-%04d", types.CUDNPrefix, i),
					IsSecondary: true,
					Annotations: map[string]string{
						types.OvnRouteAdvertisementsKey:       `["other"]`,
						types.OvnRouteAdvertisementsIntentKey: `{"other":{}}`,
					},
				}).NAD()
				benchmarkAdd(b, indexer, nad)
				if i == 0 {
					selected = nad
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				updates, err := c.getNADUpdates(ra.Name, intent, []*nadtypes.NetworkAttachmentDefinition{selected})
				if err != nil {
					b.Fatalf("compute NAD updates failed: %v", err)
				}
				if len(updates) != 1 {
					b.Fatalf("got %d NAD updates, want 1", len(updates))
				}
			}
		})
	}
}

// BenchmarkRAReconcileNoop measures reconciling an RA whose configurations
// are already in place, the cost each RA pays when an event reconciles every
// RA but changes nothing for it. Run with KUBE_FEATURE_WatchListClient=false,
// as the fake clients do not support watch lists.
func BenchmarkRAReconcileNoop(b *testing.B) {
	for _, nodeCount := range []int{12, 100, 500} {
		b.Run(fmt.Sprintf("nodes=%d", nodeCount), func(b *testing.B) {
			setBenchmarkConfig(b)
			nad := (&testNAD{Name: config.Default.ClusterDefaultNetworkNAD.Name, Namespace: config.Default.ClusterDefaultNetworkNAD.Namespace, Network: types.DefaultNetworkName}).NAD()
			objects := []runtime.Object{
				nad,
				(&testFRRConfig{
					Name:      "source",
					Namespace: "frr",
					Routers:   []*testRouter{{ASN: 64512, Neighbors: []*testNeighbor{{ASN: 64513, Address: "192.0.2.1"}}}},
				}).FRRConfiguration(),
			}
			for i := 0; i < nodeCount; i++ {
				objects = append(objects, (&testNode{
					Name:                     fmt.Sprintf("node-%04d", i),
					PrimaryAddressAnnotation: fmt.Sprintf(`{"ipv4":"172.16.%d.%d/24"}`, i/250, i%250+1),
					SubnetsAnnotation:        fmt.Sprintf(`{"default":"10.%d.%d.0/24"}`, i/256, i%256),
				}).Node())
			}
			clients := util.GetOVNClientset(objects...).GetClusterManagerClientset()
			addGenerateNameReactor[*frrfake.Clientset](clients.FRRClient)
			versionStatusWrites(clients.RouteAdvertisementsClient.(*rafake.Clientset))
			ra := (&testRA{Name: "benchmark", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
			if _, err := clients.RouteAdvertisementsClient.K8sV1().RouteAdvertisements().Create(context.Background(), ra, metav1.CreateOptions{}); err != nil {
				b.Fatal(err)
			}
			wf, err := factory.NewClusterManagerWatchFactory(clients)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(wf.Shutdown)
			c := NewController(&networkmanager.FakeNetworkManager{}, wf, clients)
			b.Cleanup(c.Stop)
			if err := wf.Start(); err != nil {
				b.Fatal(err)
			}
			ctx := context.Background()
			if err := prepareNoopReconcile(ctx, c, "benchmark"); err != nil {
				b.Fatal(err)
			}
			existing, err := c.listExistingFRRConfigurations("benchmark")
			if err != nil || len(existing) != nodeCount {
				ra, _ := clients.RouteAdvertisementsClient.K8sV1().RouteAdvertisements().Get(ctx, "benchmark", metav1.GetOptions{})
				b.Fatalf("found %d generated configurations, want %d: %v, status %+v", len(existing), nodeCount, err, ra.Status)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := c.reconcile(ctx, "benchmark"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func prepareNoopReconcile(ctx context.Context, c *Controller, name string) error {
	// Converge and wait for the informer to observe each API write.
	for range 2 {
		if err := c.reconcile(ctx, name); err != nil {
			return err
		}
		deadline := time.NewTimer(30 * time.Second)
		poll := time.NewTicker(10 * time.Millisecond)
		for c.pendingFRR.waiting(name) || c.pendingNAD.waiting(name) || c.pendingRA.waiting(name) {
			select {
			case <-ctx.Done():
				poll.Stop()
				deadline.Stop()
				return ctx.Err()
			case <-deadline.C:
				poll.Stop()
				return fmt.Errorf("the cache did not observe writes for %s", name)
			case <-poll.C:
			}
		}
		poll.Stop()
		deadline.Stop()
	}

	type fakeActions interface {
		Actions() []clienttesting.Action
	}
	clients := []fakeActions{c.frrClient.(fakeActions), c.nadClient.(fakeActions), c.raClient.(fakeActions)}
	before := make([]int, len(clients))
	for i, client := range clients {
		before[i] = len(client.Actions())
	}
	if err := c.reconcile(ctx, name); err != nil {
		return err
	}
	for i, client := range clients {
		for _, action := range client.Actions()[before[i]:] {
			switch action.GetVerb() {
			case "create", "update", "patch", "delete", "delete-collection":
				return fmt.Errorf("expected a read-only reconcile, got %s for %s/%s",
					action.GetVerb(), action.GetResource().Resource, action.GetSubresource())
			}
		}
	}
	return nil
}

func TestNoopBenchmarkWaitsForStatusCache(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	c, ctx := tt.c, t.Context()
	ras := c.raClient.K8sV1().RouteAdvertisements()
	writes := versionStatusWrites(c.raClient.(*rafake.Clientset))
	ra, err := ras.Get(ctx, "ra", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	store := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	g.Expect(store.Add(ra)).To(gomega.Succeed())
	c.raLister = ralisters.NewRouteAdvertisementsLister(store)
	c.pendingRA = newPendingWrites(store)

	ready := make(chan error, 1)
	go func() { ready <- prepareNoopReconcile(ctx, c, "ra") }()
	g.Eventually(func() bool { return c.pendingRA.waiting("ra") }).Should(gomega.BeTrue())
	g.Consistently(ready, 100*time.Millisecond).ShouldNot(gomega.Receive())
	current, err := ras.Get(ctx, "ra", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(store.Update(current)).To(gomega.Succeed())
	g.Eventually(ready).Should(gomega.Receive(gomega.Succeed()))
	g.Expect(writes()).To(gomega.Equal(1))
}
