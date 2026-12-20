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
)

const (
	// FRRConfiguration's schema allows up to 50 BGP routers.
	aggregateRoutersPerShard = 50
	// Leave room for metadata added by the API server and admission.
	aggregateShardBytes = 512 * 1024
)

// shardFRRConfiguration keeps a router in its published shard while it fits.
// Separate routers can reference each other's VRFs because FRR-K8s merges the
// configurations that select a node. Shared BFD and raw settings live in shard 0.
func shardFRRConfiguration(
	desired *frrtypes.FRRConfiguration,
	published map[int]*frrtypes.FRRConfiguration,
) (map[int]*frrtypes.FRRConfiguration, error) {
	shards := map[int]*frrtypes.FRRConfiguration{}
	bytesByShard := map[int]int{}
	previousShard := map[string]int{}
	newShard := func(number int) error {
		shard := *desired
		shard.Name = fmt.Sprintf("%s-%d", desired.Name, number)
		shard.Annotations = maps.Clone(desired.Annotations)
		shard.Annotations[aggregateShardKey] = strconv.Itoa(number)
		shard.Spec.BGP.Routers = nil
		if number != 0 {
			shard.Spec.BGP.BFDProfiles = nil
			shard.Spec.Raw = frrtypes.RawConfig{}
		}
		encoded, err := json.Marshal(&shard)
		if err != nil {
			return err
		}
		// Reserve the JSON field name and delimiters when adding the routers array.
		bytesByShard[number] = len(encoded) + len(`,"routers":[]`)
		if bytesByShard[number] > aggregateShardBytes {
			return fmt.Errorf("%w: FRRConfiguration %s exceeds the aggregate byte budget", errConfig, shard.Name)
		}
		shards[number] = &shard
		return nil
	}
	if err := newShard(0); err != nil {
		return nil, err
	}

	for _, number := range slices.Sorted(maps.Keys(published)) {
		if number != 0 {
			if err := newShard(number); err != nil {
				return nil, err
			}
		}
		for _, router := range published[number].Spec.BGP.Routers {
			previousShard[router.VRF] = number
		}
	}

	fits := func(number, size int) bool {
		return len(shards[number].Spec.BGP.Routers) < aggregateRoutersPerShard &&
			bytesByShard[number]+size <= aggregateShardBytes
	}
	place := func(number, size int, router frrtypes.Router) {
		shards[number].Spec.BGP.Routers = append(shards[number].Spec.BGP.Routers, router)
		bytesByShard[number] += size
	}

	type pendingRouter struct {
		router frrtypes.Router
		size   int
	}
	var pending []pendingRouter
	for _, router := range desired.Spec.BGP.Routers {
		encoded, err := json.Marshal(router)
		if err != nil {
			return nil, err
		}
		size := len(encoded) + 1 // allow for the comma between routers
		if number, ok := previousShard[router.VRF]; ok && fits(number, size) {
			place(number, size, router)
		} else {
			pending = append(pending, pendingRouter{router: router, size: size})
		}
	}
	numbers := slices.Sorted(maps.Keys(shards))
	for _, entry := range pending {
		index := slices.IndexFunc(numbers, func(number int) bool { return fits(number, entry.size) })
		if index == -1 {
			number := 1
			for shards[number] != nil {
				number++
			}
			if err := newShard(number); err != nil {
				return nil, err
			}
			if !fits(number, entry.size) {
				return nil, fmt.Errorf("%w: BGP router for VRF %q exceeds the aggregate byte budget", errConfig, entry.router.VRF)
			}
			numbers = append(numbers, number)
			slices.Sort(numbers)
			place(number, entry.size, entry.router)
			continue
		}
		place(numbers[index], entry.size, entry.router)
	}

	for number, shard := range shards {
		routers := shard.Spec.BGP.Routers
		if len(routers) == 0 && (number != 0 || (shard.Spec.Raw.Config == "" && len(shard.Spec.BGP.BFDProfiles) == 0)) {
			delete(shards, number)
			continue
		}
		slices.SortFunc(routers, func(a, b frrtypes.Router) int { return strings.Compare(a.VRF, b.VRF) })
	}
	return shards, nil
}
