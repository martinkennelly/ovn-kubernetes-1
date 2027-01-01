// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	"k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	// FRRConfiguration's schema allows up to 50 BGP routers.
	aggregateRoutersPerShard = 50
	// Leave room for metadata added by the API server and admission.
	aggregateShardBytes = 512 * 1024
)

type shardRoute struct {
	kind, vrf, peer, value string
}

// shardRoutes identifies the routing contributions that must survive a move
// between shards. A VRF such as the default router can occur in several shards.
func shardRoutes(config *frrtypes.FRRConfiguration) sets.Set[shardRoute] {
	result := sets.New[shardRoute]()
	if config == nil {
		return result
	}
	for _, router := range config.Spec.BGP.Routers {
		result.Insert(shardRoute{kind: "router", vrf: router.VRF})
		for _, prefix := range router.Prefixes {
			result.Insert(shardRoute{kind: "prefix", vrf: router.VRF, value: prefix})
		}
		for _, imported := range router.Imports {
			result.Insert(shardRoute{kind: "import", vrf: router.VRF, value: imported.VRF})
		}
		for _, neighbor := range router.Neighbors {
			peer := neighborKey(neighbor)
			result.Insert(shardRoute{kind: "neighbor", vrf: router.VRF, peer: peer})
			for _, prefix := range neighbor.ToAdvertise.Allowed.Prefixes {
				result.Insert(shardRoute{kind: "export", vrf: router.VRF, peer: peer, value: prefix})
			}
		}
	}
	return result
}

type aggregateShard struct {
	// Keep the full template settings while merging contributions. Each
	// published object then carries only the settings that it needs.
	fragments *frrtypes.FRRConfiguration
	owners    []string
	object    *frrtypes.FRRConfiguration
}

func aggregateShardObject(desired *frrtypes.FRRConfiguration, number int, spec frrtypes.FRRConfigurationSpec) *frrtypes.FRRConfiguration {
	shard := *desired
	shard.Name = fmt.Sprintf("%s-%d", desired.Name, number)
	shard.Annotations = maps.Clone(desired.Annotations)
	shard.Annotations[aggregateShardKey] = strconv.Itoa(number)
	shard.Spec = spec
	if number != 0 {
		shard.Spec.Raw = frrtypes.RawConfig{}
		referenced := sets.New[string]()
		for _, router := range spec.BGP.Routers {
			for _, neighbor := range router.Neighbors {
				if neighbor.BFDProfile != "" {
					referenced.Insert(neighbor.BFDProfile)
				}
			}
		}
		shard.Spec.BGP.BFDProfiles = nil
		for _, profile := range spec.BGP.BFDProfiles {
			if referenced.Has(profile.Name) {
				shard.Spec.BGP.BFDProfiles = append(shard.Spec.BGP.BFDProfiles, profile)
			}
		}
	}
	return &shard
}

func appendShardFragment(
	desired *frrtypes.FRRConfiguration,
	number int,
	shard *aggregateShard,
	fragment aggregateFragment,
) (*aggregateShard, error) {
	if shard != nil {
		// Skip a full shard before attempting to merge or encode it.
		vrfs := sets.New[string]()
		for _, router := range shard.fragments.Spec.BGP.Routers {
			vrfs.Insert(router.VRF)
		}
		for _, router := range fragment.config.Spec.BGP.Routers {
			vrfs.Insert(router.VRF)
		}
		if len(vrfs) > aggregateRoutersPerShard {
			return nil, nil
		}
	}
	return buildAggregateShard(desired, number, []aggregateFragment{fragment}, shard)
}

// buildAggregateShard returns a nil shard and nil error when a placement does not fit.
func buildAggregateShard(
	desired *frrtypes.FRRConfiguration, number int, fragments []aggregateFragment, previous *aggregateShard,
) (*aggregateShard, error) {
	inputs := aggregateFragmentConfigs(fragments)
	var owners []string
	if previous != nil {
		inputs = append(inputs, previous.fragments)
		owners = previous.owners
	}
	for _, fragment := range fragments {
		if fragment.owner.name != "" {
			owner := aggregateOwnerID{name: fragment.owner.name, uid: fragment.owner.uid}
			owners = append(owners, owner.inventoryEntry())
		}
	}
	spec, err := mergeFRRFragments(inputs)
	if err != nil {
		return nil, err
	}
	if len(spec.BGP.Routers) > aggregateRoutersPerShard {
		return nil, nil
	}
	object := aggregateShardObject(desired, number, spec)
	if len(owners) != 0 {
		object.Annotations[aggregateOwnersKey] = strings.Join(owners, ",")
	}
	// Metadata has a separate API limit and can fill a shard even when
	// its merged routes fit. Try placing the remaining fragments elsewhere.
	if validation.ValidateAnnotationsSize(object.Annotations) != nil {
		return nil, nil
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	if len(encoded) > aggregateShardBytes {
		return nil, nil
	}
	return &aggregateShard{fragments: &frrtypes.FRRConfiguration{Spec: spec}, owners: owners, object: object}, nil
}

// Shard complete rendered fragments. FRR-K8s resolves imports and BFD
// references within one FRRConfiguration, so a shared router can be repeated
// with just the prefixes and imports for that shard.
func shardFRRConfiguration(
	desired *frrtypes.FRRConfiguration,
	fragments []aggregateFragment,
	published map[int]*frrtypes.FRRConfiguration,
) (map[int]*frrtypes.FRRConfiguration, error) {
	slots := map[int]*aggregateShard{0: nil}
	previousRoutes := make(map[int]sets.Set[shardRoute], len(published))
	previousOwners := make(map[int]sets.Set[aggregateOwnerID], len(published))
	for number, object := range published {
		slots[number] = nil
		previousRoutes[number] = shardRoutes(object)
		previousOwners[number], _ = shardOwnerInventory(object)
	}
	numbers := slices.Sorted(maps.Keys(slots))
	try := func(number int, fragment aggregateFragment) (bool, error) {
		built, err := appendShardFragment(desired, number, slots[number], fragment)
		if built != nil {
			slots[number] = built
		}
		return built != nil, err
	}

	var pending []aggregateFragment
	preferred := make(map[int][]aggregateFragment, len(published))
	for _, fragment := range fragments {
		routes := shardRoutes(fragment.config)
		owner := aggregateOwnerID{name: fragment.owner.name, uid: fragment.owner.uid}
		// Overlapping routes can fit in multiple old shards. Prefer
		// the shard that already contains this owner's fragment.
		position := slices.IndexFunc(numbers, func(number int) bool {
			return previousOwners[number].Has(owner) && previousRoutes[number].IsSuperset(routes)
		})
		if position < 0 {
			position = slices.IndexFunc(numbers, func(number int) bool {
				return previousRoutes[number].IsSuperset(routes)
			})
		}
		if position < 0 {
			pending = append(pending, fragment)
			continue
		}
		number := numbers[position]
		preferred[number] = append(preferred[number], fragment)
	}
	for _, number := range numbers {
		inputs := preferred[number]
		if len(inputs) == 0 {
			continue
		}
		// Most publications keep almost every fragment in its previous shard.
		// Merge and size that set once. If the new representation no longer
		// fits, keep as many old placements as the budget allows.
		built, err := buildAggregateShard(desired, number, inputs, nil)
		if err != nil {
			return nil, err
		}
		if built != nil {
			slots[number] = built
			continue
		}
		for _, fragment := range inputs {
			fits, err := try(number, fragment)
			if err != nil {
				return nil, err
			}
			if !fits {
				pending = append(pending, fragment)
			}
		}
	}
	for _, fragment := range pending {
		placed := false
		for _, number := range numbers {
			fits, err := try(number, fragment)
			if err != nil {
				return nil, err
			}
			if fits {
				placed = true
				break
			}
		}
		if placed {
			continue
		}

		number := 1
		for slices.Contains(numbers, number) {
			number++
		}
		fits, err := try(number, fragment)
		if err != nil {
			return nil, err
		}
		if !fits {
			return nil, fmt.Errorf("%w: FRR fragment exceeds a shard limit (%d routers, %d object bytes, %d annotation bytes)",
				errConfig, aggregateRoutersPerShard, aggregateShardBytes, validation.TotalAnnotationSizeLimitB)
		}
		numbers = append(numbers, number)
		slices.Sort(numbers)
	}

	result := make(map[int]*frrtypes.FRRConfiguration, len(slots))
	for number, shard := range slots {
		if shard != nil {
			// Canonicalize once, after placement. Preferred and pending
			// fragments can arrive at the same shard in different orders.
			if len(shard.owners) != 0 {
				slices.Sort(shard.owners)
				shard.object.Annotations[aggregateOwnersKey] = strings.Join(shard.owners, ",")
			}
			result[number] = shard.object
		}
	}
	if result[0] == nil && (desired.Spec.Raw.Config != "" || len(desired.Spec.BGP.BFDProfiles) != 0) {
		// Shard zero carries shared settings and no local fragments.
		spec := desired.Spec
		spec.BGP.Routers = nil
		object := aggregateShardObject(desired, 0, spec)
		object.Annotations[aggregateOwnersKey] = emptyAggregateOwnerInventory
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, err
		}
		if len(encoded) > aggregateShardBytes {
			return nil, fmt.Errorf("%w: shared FRR settings exceed the shard byte budget", errConfig)
		}
		result[0] = object
	}
	return result, nil
}
