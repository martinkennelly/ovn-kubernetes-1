// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"slices"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAggregateWriteOrderRetainsOwnersWithIdenticalRoutes(t *testing.T) {
	tests := []struct {
		name, sourceInventory string
		want                  []int
	}{
		{name: "exact UID moves", sourceInventory: "ra/live", want: []int{1, 0}},
		{name: "name only may be the same owner", sourceInventory: "ra", want: []int{1, 0}},
		{name: "the last unknown inventory is replaced", want: []int{1, 0}},
		{name: "different UID can be withdrawn", sourceInventory: "ra/deleted", want: []int{0, 1}},
	}
	shard := func(inventory string) *frrtypes.FRRConfiguration {
		cfg := &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{ASN: 64512, Prefixes: []string{"10.0.0.0/24"}}}},
		}}
		if inventory != "" {
			cfg.Annotations = map[string]string{aggregateOwnersKey: inventory}
		}
		return cfg
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := map[int]*frrtypes.FRRConfiguration{0: shard(tt.sourceInventory), 1: shard("other/other")}
			desired := map[int]*frrtypes.FRRConfiguration{0: shard("new/new"), 1: shard("other/other,ra/live")}
			// The written route set never changes. Only the inventory
			// reveals that writing shard zero first can lose an owner.
			if !sameAggregateSpecs(existing, desired) {
				t.Fatal("the test requires identical routing specs across the write")
			}
			order, err := aggregateWriteOrder(existing, desired)
			if err != nil || !slices.Equal(order, tt.want) {
				t.Fatalf("got order %v, error %v, want order %v", order, err, tt.want)
			}
		})
	}
}

func TestAggregateSettingsOnlyShardHasKnownEmptyInventory(t *testing.T) {
	key := aggregateKey{namespace: "frr", template: "peering", node: "worker"}
	fragment := aggregateFragment{
		owner: fragmentOwner{name: "ra", uid: "uid"},
		config: &frrtypes.FRRConfiguration{Spec: frrtypes.FRRConfigurationSpec{
			Raw: frrtypes.RawConfig{Config: "router bgp 64512\nexit\n"},
			BGP: frrtypes.BGPConfig{Routers: []frrtypes.Router{{ASN: 64512, Prefixes: []string{"10.0.0.0/24"}}}},
		}},
	}
	desired := &frrtypes.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: key.baseName(), Annotations: map[string]string{aggregateOwnersKey: "ra/uid"}},
	}
	prior := aggregateShardObject(desired, 1, fragment.config.Spec)
	shards, err := planAggregateShards(key, []aggregateFragment{fragment}, map[int]*frrtypes.FRRConfiguration{1: prior})
	if err != nil {
		t.Fatal(err)
	}
	settings := shards[0]
	if settings == nil || len(settings.Spec.BGP.Routers) != 0 || settings.Spec.Raw != fragment.config.Spec.Raw {
		t.Fatalf("expected shared settings without routers in shard zero, got %#v", settings)
	}
	owners, complete := shardOwnerInventory(settings)
	if !complete || len(owners) != 0 {
		t.Fatalf("expected a known empty inventory on shard zero, got %v, complete %t", owners, complete)
	}
	delete(settings.Annotations, aggregateOwnersKey)
	if _, complete := shardOwnerInventory(settings); complete {
		t.Fatal("an old shard without the inventory annotation must remain unattributed")
	}
}
