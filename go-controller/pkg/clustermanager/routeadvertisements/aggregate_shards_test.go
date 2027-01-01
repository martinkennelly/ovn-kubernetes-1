// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestBuildAggregateShardFit(t *testing.T) {
	tests := []struct {
		name    string
		routers int
		raw     string
		fits    bool
	}{
		{name: "fits", routers: 1, fits: true},
		{name: "too many routers", routers: aggregateRoutersPerShard + 1},
		{name: "too many bytes", routers: 1, raw: strings.Repeat("a", aggregateShardBytes)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := &frrtypes.FRRConfiguration{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			desired.Spec.Raw.Config = tt.raw
			fragment := &frrtypes.FRRConfiguration{}
			fragment.Spec.Raw = desired.Spec.Raw
			for i := range tt.routers {
				fragment.Spec.BGP.Routers = append(fragment.Spec.BGP.Routers, frrtypes.Router{
					ASN: 64512, VRF: fmt.Sprintf("vrf-%d", i),
				})
			}
			shard, err := buildAggregateShard(desired, 0, []aggregateFragment{{config: fragment}}, nil)
			if err != nil || (shard != nil) != tt.fits {
				t.Errorf("got shard: %t, error: %v, want shard: %t and nil error", shard != nil, err, tt.fits)
			}
		})
	}
}

func TestAggregateShardInventoryFitsKubernetesAnnotationLimit(t *testing.T) {
	key := aggregateKey{namespace: "frr", template: "peering", node: "worker"}
	const ownerCount = 2700
	fragments := make([]aggregateFragment, 0, ownerCount)
	names := make([]string, 0, ownerCount)
	entries := make([]string, 0, ownerCount)
	for i := range ownerCount {
		name := fmt.Sprintf("%s-%04d", strings.Repeat("a", 58), i)
		uid := fmt.Sprintf("01920a26-acd0-4c73-80e0-%012d", i)
		names = append(names, name)
		entries = append(entries, name+"/"+uid)
		network := i % 10
		cfg := &frrtypes.FRRConfiguration{}
		cfg.Spec.BGP.Routers = []frrtypes.Router{{
			ASN: 64512, VRF: fmt.Sprintf("vrf-%d", network),
			Prefixes: []string{fmt.Sprintf("10.%d.0.0/24", network)},
		}}
		fragments = append(fragments, aggregateFragment{
			owner: fragmentOwner{name: name, uid: ktypes.UID(uid)}, config: cfg,
		})
	}

	shards, err := planAggregateShards(key, fragments, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 2 {
		t.Fatalf("expected two shards for the owner inventory, got %d", len(shards))
	}
	oldAnnotations := maps.Clone(shards[0].Annotations)
	oldAnnotations[aggregateOwnersKey] = strings.Join(names, ",")
	if err := validation.ValidateAnnotationsSize(oldAnnotations); err != nil {
		t.Fatalf("the old name-only group inventory should fit: %v", err)
	}
	oldAnnotations[aggregateOwnersKey] = strings.Join(entries, ",")
	if err := validation.ValidateAnnotationsSize(oldAnnotations); err == nil {
		t.Fatal("the old replicated UID inventory should exceed the API limit")
	} else {
		t.Logf("old group-wide inventory: %v", err)
	}

	owners := sets.New[string]()
	for number, shard := range shards {
		if err := validation.ValidateAnnotationsSize(shard.Annotations); err != nil {
			t.Fatalf("shard %d fails Kubernetes metadata validation: %v", number, err)
		}
		for entry := range strings.SplitSeq(shard.Annotations[aggregateOwnersKey], ",") {
			if owners.Has(entry) {
				t.Fatalf("owner %q was copied into more than one shard", entry)
			}
			owners.Insert(entry)
		}
	}
	if !owners.Equal(sets.New(entries...)) {
		t.Fatalf("the shards contain %d owner entries, want all %d original name/UID pairs", owners.Len(), ownerCount)
	}

	// Both shards contain overlapping routes. Even with a different
	// fragment order, their recorded owners should retain each placement.
	slices.Reverse(fragments)
	replanned, err := planAggregateShards(key, fragments, shards)
	if err != nil || !reflect.DeepEqual(replanned, shards) {
		t.Fatalf("unchanged fragments with overlapping routes must keep their owner placements: %v", err)
	}
}

func TestBuildAggregateShardChecksTotalAnnotationBytes(t *testing.T) {
	const paddingKey = "example.com/padding"
	desired := &frrtypes.FRRConfiguration{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{paddingKey: ""}}}
	fragments := []aggregateFragment{{
		owner: fragmentOwner{name: "ra", uid: "uid"}, config: &frrtypes.FRRConfiguration{},
	}}
	baseline := aggregateShardObject(desired, 0, frrtypes.FRRConfigurationSpec{})
	baseline.Annotations[aggregateOwnersKey] = "ra/uid"
	padding := validation.TotalAnnotationSizeLimitB
	for key, value := range baseline.Annotations {
		padding -= len(key) + len(value)
	}
	desired.Annotations[paddingKey] = strings.Repeat("a", padding)
	shard, err := buildAggregateShard(desired, 0, fragments, nil)
	if err != nil || shard == nil {
		t.Fatalf("a shard at the Kubernetes limit should fit, got shard %t, error %v", shard != nil, err)
	}
	if err := validation.ValidateAnnotationsSize(shard.object.Annotations); err != nil {
		t.Fatalf("shard at the limit fails Kubernetes validation: %v", err)
	}
	desired.Annotations[paddingKey] += "a"
	shard, err = buildAggregateShard(desired, 0, fragments, nil)
	if err != nil || shard != nil {
		t.Fatalf("a shard one byte over the limit should not fit, got shard %t, error %v", shard != nil, err)
	}
}
