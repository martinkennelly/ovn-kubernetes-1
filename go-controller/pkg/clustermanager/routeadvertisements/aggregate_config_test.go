// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	frrlisters "github.com/metallb/frr-k8s/pkg/client/listers/api/v1beta1"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestValidateAggregateRawOrderAllowsDisjointAggregateVRFs(t *testing.T) {
	candidateKey := aggregateKey{namespace: "frr-k8s-system", template: "uplink", node: "worker"}
	defaultKey := aggregateKey{namespace: "frr-k8s-system", template: "receive-all", node: "worker"}
	candidateRaw := frrtypes.RawConfig{Priority: 20, Config: "vrf cudn\n vni 100\nexit-vrf\n!\nrouter bgp 64512 vrf cudn\nexit\n!\n"}
	generatedDefault := func(asn string, neighbors4, neighbors6 []string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "router bgp %s\n", asn)
		if len(neighbors4) > 0 {
			b.WriteString(" address-family ipv4 unicast\n")
			for _, neighbor := range neighbors4 {
				fmt.Fprintf(&b, "  neighbor %s allowas-in origin\n", neighbor)
			}
			b.WriteString(" exit-address-family\n")
		}
		if len(neighbors6) > 0 {
			b.WriteString(" address-family ipv6 unicast\n")
			for _, neighbor := range neighbors6 {
				fmt.Fprintf(&b, "  neighbor %s allowas-in origin\n", neighbor)
			}
			b.WriteString(" exit-address-family\n")
		}
		b.WriteString("exit\n!\n")
		return b.String()
	}
	generatedEVPN := func(asn string, neighbors []string, vni string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "router bgp %s\n", asn)
		b.WriteString(" address-family l2vpn evpn\n")
		for _, neighbor := range neighbors {
			fmt.Fprintf(&b, "  neighbor %s activate\n", neighbor)
			fmt.Fprintf(&b, "  neighbor %s allowas-in origin\n", neighbor)
		}
		b.WriteString("  advertise-all-vni\n")
		if vni != "" {
			fmt.Fprintf(&b, "  vni %s\n", vni)
			fmt.Fprintf(&b, "   route-target import 64512:%s\n", vni)
			fmt.Fprintf(&b, "   route-target export 64512:%s\n", vni)
			b.WriteString("  exit-vni\n")
		}
		b.WriteString(" exit-address-family\nexit\n!\n")
		return b.String()
	}

	shard := func(key aggregateKey, raw string) *frrtypes.FRRConfiguration {
		return &frrtypes.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{
				Name:      key.baseName() + "-0",
				Namespace: key.namespace,
				Labels: map[string]string{
					aggregateLabel:      "true",
					aggregateGroupLabel: key.group(),
				},
				Annotations: map[string]string{
					aggregateTemplateKey: key.templateName(),
					aggregateNodeKey:     key.node,
					aggregateShardKey:    "0",
				},
			},
			Spec: frrtypes.FRRConfigurationSpec{
				Raw:          frrtypes.RawConfig{Priority: 10, Config: raw},
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "worker"}},
			},
		}
	}
	userConfig := func(raw string) *frrtypes.FRRConfiguration {
		return &frrtypes.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: "frr-k8s-system"},
			Spec: frrtypes.FRRConfigurationSpec{
				Raw:          frrtypes.RawConfig{Priority: 10, Config: raw},
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "worker"}},
			},
		}
	}
	userWithCopiedAggregateMetadata := func(raw string) *frrtypes.FRRConfiguration {
		cfg := userConfig(raw)
		cfg.Labels = map[string]string{
			aggregateLabel:      "true",
			aggregateGroupLabel: defaultKey.group(),
		}
		cfg.Annotations = map[string]string{
			aggregateTemplateKey: defaultKey.templateName(),
			aggregateNodeKey:     defaultKey.node,
			aggregateShardKey:    "0",
		}
		return cfg
	}
	legacyGenerated := func(raw string) *frrtypes.FRRConfiguration {
		now := metav1.NewTime(time.Now())
		return &frrtypes.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{
				Name:         generateName + "abcde",
				GenerateName: generateName,
				Namespace:    "frr-k8s-system",
				ManagedFields: []metav1.ManagedFieldsEntry{
					{Manager: fieldManager, Time: &now},
				},
				Labels: map[string]string{
					types.OvnRouteAdvertisementsKey:     "default",
					types.OvnRouteAdvertisementsNodeKey: util.RouteAdvertisementsNodeLabel("worker"),
				},
				Annotations: map[string]string{
					types.OvnRouteAdvertisementsKey:          "default/receive-all/worker",
					types.OvnRouteAdvertisementsValidatedKey: "true",
				},
			},
			Spec: frrtypes.FRRConfigurationSpec{
				Raw:          frrtypes.RawConfig{Priority: 10, Config: raw},
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "worker"}},
			},
		}
	}
	userWithCopiedLegacyMetadata := func(raw string) *frrtypes.FRRConfiguration {
		cfg := legacyGenerated(raw)
		now := metav1.NewTime(time.Now().Add(time.Second))
		cfg.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "user", Time: &now}}
		return cfg
	}

	tests := []struct {
		name      string
		existing  *frrtypes.FRRConfiguration
		candidate frrtypes.RawConfig
		wantErr   bool
	}{
		{
			name:      "aggregate default VRF and CUDN VRF are disjoint",
			existing:  shard(defaultKey, "router bgp 64512\nexit\n!\n"),
			candidate: candidateRaw,
		},
		{
			name:      "aggregate default VRF overlap",
			existing:  shard(defaultKey, "router bgp 64512\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: "router bgp 64512\n neighbor 192.0.2.1\nexit\n!\n"},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with generated neighbors",
			existing:  shard(defaultKey, generatedDefault("64512", []string{"192.0.2.2"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
		},
		{
			name:      "legacy generated default VRF overlap with generated neighbors",
			existing:  legacyGenerated(generatedDefault("64512", []string{"192.0.2.2"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
		},
		{
			name:      "legacy generated default VRF and CUDN VRF are disjoint",
			existing:  legacyGenerated("router bgp 64512\nexit\n!\n"),
			candidate: candidateRaw,
		},
		{
			name:      "aggregate default VRF overlap with different ASN",
			existing:  shard(defaultKey, generatedDefault("64512", []string{"192.0.2.2"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64513", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with overlapping neighbor",
			existing:  shard(defaultKey, generatedDefault("64512", []string{"192.0.2.1"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with different address families",
			existing:  shard(defaultKey, generatedDefault("64512", []string{"192.0.2.1"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", nil, []string{"2001:db8::1"})},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with unknown router statement",
			existing:  shard(defaultKey, "router bgp 64512\n bgp router-id 1.2.3.4\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with non-generated neighbor options",
			existing:  shard(defaultKey, "router bgp 64512\n neighbor 192.0.2.2 remote-as 64512\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with non-generated unicast activate",
			existing:  shard(defaultKey, "router bgp 64512\n address-family ipv4 unicast\n  neighbor 192.0.2.2 activate\n exit-address-family\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with conflicting address-family state",
			existing:  shard(defaultKey, generatedEVPN("64512", []string{"192.0.2.2"}, "100")),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedEVPN("64512", []string{"192.0.2.1"}, "200")},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with evpn missing advertise-all-vni",
			existing:  shard(defaultKey, "router bgp 64512\n address-family l2vpn evpn\n  neighbor 192.0.2.2 activate\n  neighbor 192.0.2.2 allowas-in origin\n exit-address-family\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with evpn neighbor missing allowas-in",
			existing:  shard(defaultKey, "router bgp 64512\n address-family l2vpn evpn\n  neighbor 192.0.2.2 activate\n  advertise-all-vni\n exit-address-family\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with evpn vni missing route target",
			existing:  shard(defaultKey, "router bgp 64512\n address-family l2vpn evpn\n  neighbor 192.0.2.2 activate\n  neighbor 192.0.2.2 allowas-in origin\n  advertise-all-vni\n  vni 100\n   route-target import 64512:100\n  exit-vni\n exit-address-family\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with duplicate address family",
			existing:  shard(defaultKey, "router bgp 64512\n address-family ipv4 unicast\n  neighbor 192.0.2.2 allowas-in origin\n exit-address-family\n address-family ipv4 unicast\n  neighbor 192.0.2.3 allowas-in origin\n exit-address-family\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with explicit default VRF block",
			existing:  shard(defaultKey, "router bgp 64512\nexit\n!\nvrf default\nexit-vrf\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap with global top-level block",
			existing:  shard(defaultKey, "router bgp 64512\nexit\n!\nrouter ospf 1\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate default VRF overlap ignores disjoint non-default VRF blocks",
			existing:  shard(defaultKey, "vrf blue\n vni 100\nexit-vrf\n!\n"+generatedDefault("64512", []string{"192.0.2.2"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: "vrf red\n vni 200\nexit-vrf\n!\n" + generatedDefault("64512", []string{"192.0.2.1"}, nil)},
		},
		{
			name:      "aggregate default VRF overlap with non-default VRF overlap",
			existing:  shard(defaultKey, "vrf red\n vni 100\nexit-vrf\n!\n"+generatedDefault("64512", []string{"192.0.2.2"}, nil)),
			candidate: frrtypes.RawConfig{Priority: 20, Config: "vrf red\n vni 100\nexit-vrf\n!\n" + generatedDefault("64512", []string{"192.0.2.1"}, nil)},
			wantErr:   true,
		},
		{
			name:      "aggregate CUDN VRF overlap",
			existing:  shard(defaultKey, "router bgp 64512 vrf cudn\nexit\n!\n"),
			candidate: candidateRaw,
			wantErr:   true,
		},
		{
			name:      "user raw config still fails closed",
			existing:  userConfig("router bgp 64512\nexit\n!\n"),
			candidate: candidateRaw,
			wantErr:   true,
		},
		{
			name:      "user raw config with copied aggregate metadata fails closed",
			existing:  userWithCopiedAggregateMetadata("router bgp 64512\nexit\n!\n"),
			candidate: candidateRaw,
			wantErr:   true,
		},
		{
			name:      "user raw config with copied legacy metadata fails closed",
			existing:  userWithCopiedLegacyMetadata("router bgp 64512\nexit\n!\n"),
			candidate: candidateRaw,
			wantErr:   true,
		},
		{
			name: "non-matching selector",
			existing: func() *frrtypes.FRRConfiguration {
				cfg := shard(defaultKey, "router bgp 64512\nexit\n!\n")
				cfg.Spec.NodeSelector.MatchLabels[corev1.LabelHostname] = "other"
				return cfg
			}(),
			candidate: candidateRaw,
		},
		{
			name:      "unknown candidate top-level statement",
			existing:  shard(defaultKey, "router bgp 64512\nexit\n!\n"),
			candidate: frrtypes.RawConfig{Priority: 20, Config: "router bgp 64512 vrf cudn\nexit\n!\nunknown value\n"},
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := nodeIndexer.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "worker", Labels: map[string]string{corev1.LabelHostname: "worker"},
			}}); err != nil {
				t.Fatal(err)
			}
			frrIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			if err := frrIndexer.Add(tt.existing); err != nil {
				t.Fatal(err)
			}
			controller := &Controller{
				nodeLister: corelisters.NewNodeLister(nodeIndexer),
				frrLister:  frrlisters.NewFRRConfigurationLister(frrIndexer),
			}
			err := controller.validateAggregateRawOrder(candidateKey, tt.candidate)
			if tt.wantErr && !errors.Is(err, errConfig) {
				t.Fatalf("validateAggregateRawOrder() error = %v, want errConfig", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("validateAggregateRawOrder() unexpected error = %v", err)
			}
		})
	}
}

func TestNormalizeGeneratedDefaultVRFMatchesGenerator(t *testing.T) {
	g := gomega.NewWithT(t)
	neighbor := func(address string) frrNeighbor {
		n, err := newFRRNeighbor(frrtypes.Neighbor{Address: address})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return n
	}
	for _, tc := range []struct {
		name     string
		selected *selectedNetworks
	}{
		{name: "unicast", selected: &selectedNetworks{}},
		{name: "evpn", selected: &selectedNetworks{
			ipVRFConfigs: []*ipVRFConfig{{
				vrfConfig: vrfConfig{vni: 100, routeTarget: "64512:100"},
				vrfName:   "red",
				hasIPv4:   true,
				hasIPv6:   true,
			}},
			macVRFConfigs: []*vrfConfig{{vni: 200, routeTarget: "64512:200"}},
		}},
	} {
		t.Run(tc.name, func(_ *testing.T) {
			raw := generateRawConfig(tc.selected, map[string][]frrNeighbor{
				"": {neighbor("192.0.2.1"), neighbor("2001:db8::1")},
			}, map[string]uint32{"": 64512})
			canonical, neighbors, ok := normalizeGeneratedDefaultVRF(raw)
			g.Expect(ok).To(gomega.BeTrue())
			g.Expect(neighbors).To(gomega.Equal(map[string]struct{}{
				"192.0.2.1": {}, "2001:db8::1": {},
			}))
			g.Expect(canonical).To(gomega.ContainSubstring("router bgp 64512\n"))
			g.Expect(canonical).NotTo(gomega.ContainSubstring("neighbor "))
		})
	}
}

func TestMergeFRRFragmentsUnionsNeighborReceiveRoutes(t *testing.T) {
	neighbor := func(mode frrtypes.AllowMode, prefixes ...frrtypes.PrefixSelector) frrtypes.Neighbor {
		return frrtypes.Neighbor{
			ASN:     64512,
			Address: "172.18.0.5",
			ToAdvertise: frrtypes.Advertise{Allowed: frrtypes.AllowedOutPrefixes{
				Mode:     frrtypes.AllowRestricted,
				Prefixes: []string{"10.10.1.0/24"},
			}},
			ToReceive: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
				Mode:     mode,
				Prefixes: prefixes,
			}},
		}
	}
	fragment := func(n frrtypes.Neighbor) *frrtypes.FRRConfiguration {
		return &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{
				ASN:       64512,
				Neighbors: []frrtypes.Neighbor{n},
			}}},
		}}
	}
	blue := frrtypes.PrefixSelector{Prefix: "10.10.0.0/16", LE: 24, GE: 24}
	green := frrtypes.PrefixSelector{Prefix: "10.20.0.0/16", LE: 24, GE: 24}

	tests := []struct {
		name string
		a, b frrtypes.Neighbor
		want frrtypes.Receive
	}{
		{
			name: "different receive prefixes are unioned and sorted",
			a:    neighbor(frrtypes.AllowRestricted, green),
			b:    neighbor(frrtypes.AllowRestricted, blue),
			want: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
				Mode:     frrtypes.AllowRestricted,
				Prefixes: []frrtypes.PrefixSelector{blue, green},
			}},
		},
		{
			name: "receive all dominates restricted prefixes",
			a:    neighbor(frrtypes.AllowAll),
			b:    neighbor(frrtypes.AllowRestricted, green),
			want: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
				Mode: frrtypes.AllowAll,
			}},
		},
		{
			name: "restricted prefixes do not override receive all",
			a:    neighbor(frrtypes.AllowRestricted, green),
			b:    neighbor(frrtypes.AllowAll),
			want: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
				Mode: frrtypes.AllowAll,
			}},
		},
		{
			name: "duplicate receive prefixes are deduplicated",
			a:    neighbor(frrtypes.AllowRestricted, blue),
			b:    neighbor(frrtypes.AllowRestricted, blue),
			want: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
				Mode:     frrtypes.AllowRestricted,
				Prefixes: []frrtypes.PrefixSelector{blue},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged, err := mergeFRRFragments([]*frrtypes.FRRConfiguration{fragment(tt.a), fragment(tt.b)})
			if err != nil {
				t.Fatalf("mergeFRRFragments() unexpected error: %v", err)
			}
			got := merged.BGP.Routers[0].Neighbors[0].ToReceive
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("merged toReceive = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestMergeFRRFragmentsStillRejectsIncompatibleNeighborSettings(t *testing.T) {
	fragment := func(asn uint32, mode frrtypes.AllowMode) *frrtypes.FRRConfiguration {
		return &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{
				ASN: 64512,
				Neighbors: []frrtypes.Neighbor{{
					ASN:     asn,
					Address: "172.18.0.5",
					ToReceive: frrtypes.Receive{Allowed: frrtypes.AllowedInPrefixes{
						Mode: mode,
					}},
				}},
			}}},
		}}
	}
	if _, err := mergeFRRFragments([]*frrtypes.FRRConfiguration{
		fragment(64512, frrtypes.AllowRestricted),
		fragment(64513, frrtypes.AllowAll),
	}); !errors.Is(err, errConfig) {
		t.Fatalf("mergeFRRFragments() error = %v, want errConfig", err)
	}
}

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
