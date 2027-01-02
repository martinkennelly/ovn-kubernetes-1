// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"cmp"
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
			received := &router.Neighbors[i].ToReceive.Allowed
			received.Prefixes = sortedUniquePrefixSelectors(received.Prefixes)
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
		// Receive filters are per-RA intent. The merged configuration accepts
		// the union, matching frr-k8s' mergeAllowedIn semantics.
		receiveMode, err := mergeAllowModes(a.ToReceive.Allowed.Mode, b.ToReceive.Allowed.Mode)
		if err != nil {
			return fmt.Errorf("%w: incompatible settings for BGP neighbor %s in VRF %q", errConfig, neighborKey(peer), src.VRF)
		}
		a.ToReceive.Allowed.Mode = receiveMode
		b.ToReceive.Allowed.Mode = receiveMode
		a.ToReceive.Allowed.Prefixes = nil
		b.ToReceive.Allowed.Prefixes = nil
		if !reflect.DeepEqual(a, b) {
			return fmt.Errorf("%w: incompatible settings for BGP neighbor %s in VRF %q", errConfig, neighborKey(peer), src.VRF)
		}
		existing.ToAdvertise.Allowed.Prefixes = append(existing.ToAdvertise.Allowed.Prefixes, peer.ToAdvertise.Allowed.Prefixes...)
		existing.ToReceive.Allowed.Mode = receiveMode
		if receiveMode == frrtypes.AllowAll {
			existing.ToReceive.Allowed.Prefixes = nil
		} else {
			existing.ToReceive.Allowed.Prefixes = append(existing.ToReceive.Allowed.Prefixes, peer.ToReceive.Allowed.Prefixes...)
		}
	}
	return nil
}

// mergeAllowModes returns the receive mode that accepts the union of both
// filters. The FRR-K8s API only defines "all" and "filtered"; an empty mode
// is the CRD default for "filtered".
func mergeAllowModes(a, b frrtypes.AllowMode) (frrtypes.AllowMode, error) {
	if a == b {
		return a, nil
	}
	if a == frrtypes.AllowAll || b == frrtypes.AllowAll {
		return frrtypes.AllowAll, nil
	}
	if (a == "" || a == frrtypes.AllowRestricted) && (b == "" || b == frrtypes.AllowRestricted) {
		return frrtypes.AllowRestricted, nil
	}
	return "", fmt.Errorf("incompatible receive modes %q and %q", a, b)
}

func sortedUniqueStrings(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}

func sortedUniquePrefixSelectors(values []frrtypes.PrefixSelector) []frrtypes.PrefixSelector {
	slices.SortFunc(values, func(a, b frrtypes.PrefixSelector) int {
		if c := strings.Compare(a.Prefix, b.Prefix); c != 0 {
			return c
		}
		if c := cmp.Compare(a.LE, b.LE); c != 0 {
			return c
		}
		return cmp.Compare(a.GE, b.GE)
	})
	return slices.Compact(values)
}
