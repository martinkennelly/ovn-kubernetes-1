// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
)

// mergeFRRFragments combines fragments of a single peering template and node.
// Each caller retains its fragment for ownership and withdrawal.
func mergeFRRFragments(fragments []*frrtypes.FRRConfiguration) (frrtypes.FRRConfigurationSpec, error) {
	if len(fragments) == 0 {
		return frrtypes.FRRConfigurationSpec{}, nil
	}
	result := fragments[0].Spec.DeepCopy()
	result.BGP.Routers = nil
	routers := make(map[string]*frrtypes.Router)
	for _, fragment := range fragments {
		settings := fragment.Spec
		settings.BGP.Routers = nil
		if !reflect.DeepEqual(*result, settings) {
			return frrtypes.FRRConfigurationSpec{}, fmt.Errorf("%w: incompatible FRR template settings or raw configuration", errConfig)
		}
		for _, router := range fragment.Spec.BGP.Routers {
			existing := routers[router.VRF]
			if existing == nil {
				routers[router.VRF] = router.DeepCopy()
				continue
			}
			if err := mergeFRRRouter(existing, router); err != nil {
				return frrtypes.FRRConfigurationSpec{}, err
			}
		}
	}
	for _, vrf := range slices.Sorted(maps.Keys(routers)) {
		router := routers[vrf]
		router.Prefixes = sortedUniqueStrings(router.Prefixes)
		slices.SortFunc(router.Imports, func(a, b frrtypes.Import) int {
			return strings.Compare(a.VRF, b.VRF)
		})
		router.Imports = slices.Compact(router.Imports)
		slices.SortFunc(router.Neighbors, func(a, b frrtypes.Neighbor) int {
			return strings.Compare(neighborKey(a), neighborKey(b))
		})
		for i := range router.Neighbors {
			allowed := &router.Neighbors[i].ToAdvertise.Allowed
			allowed.Prefixes = sortedUniqueStrings(allowed.Prefixes)
		}
		result.BGP.Routers = append(result.BGP.Routers, *router)
	}
	return *result, nil
}

func mergeFRRRouter(dst *frrtypes.Router, src frrtypes.Router) error {
	a, b := *dst, src
	a.Prefixes, a.Imports, a.Neighbors = nil, nil, nil
	b.Prefixes, b.Imports, b.Neighbors = nil, nil, nil
	if !reflect.DeepEqual(a, b) {
		return fmt.Errorf("%w: incompatible BGP router settings for VRF %q", errConfig, src.VRF)
	}
	dst.Prefixes = append(dst.Prefixes, src.Prefixes...)
	dst.Imports = append(dst.Imports, src.Imports...)
	for _, peer := range src.Neighbors {
		index := slices.IndexFunc(dst.Neighbors, func(n frrtypes.Neighbor) bool {
			return neighborKey(n) == neighborKey(peer)
		})
		if index == -1 {
			dst.Neighbors = append(dst.Neighbors, *peer.DeepCopy())
			continue
		}

		existing := &dst.Neighbors[index]
		a, b := *existing, peer
		a.ToAdvertise.Allowed.Prefixes = nil
		b.ToAdvertise.Allowed.Prefixes = nil
		if !reflect.DeepEqual(a, b) {
			return fmt.Errorf("%w: incompatible settings for BGP neighbor %s in VRF %q", errConfig, neighborKey(peer), src.VRF)
		}
		existing.ToAdvertise.Allowed.Prefixes = append(existing.ToAdvertise.Allowed.Prefixes, peer.ToAdvertise.Allowed.Prefixes...)
	}
	return nil
}

func sortedUniqueStrings(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}
