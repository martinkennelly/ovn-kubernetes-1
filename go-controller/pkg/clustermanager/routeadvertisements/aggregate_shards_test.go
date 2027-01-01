// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"fmt"
	"strings"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			shard, err := buildAggregateShard(desired, 0, []*frrtypes.FRRConfiguration{fragment})
			if err != nil || (shard != nil) != tt.fits {
				t.Errorf("got shard: %t, error: %v, want shard: %t and nil error", shard != nil, err, tt.fits)
			}
		})
	}
}
