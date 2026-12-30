// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const (
	aggregateLabel       = "k8s.ovn.org/route-advertisements-aggregate"
	aggregateGroupLabel  = "k8s.ovn.org/route-advertisements-group"
	aggregateTemplateKey = "k8s.ovn.org/route-advertisements-template"
	aggregateShardKey    = "k8s.ovn.org/route-advertisements-shard"
	aggregateOwnersKey   = "k8s.ovn.org/route-advertisements-owners"
	aggregateNodeKey     = "k8s.ovn.org/route-advertisements-node-name"

	// A settings-only shard has a known empty inventory. Older shards
	// without this annotation may have owners we cannot identify.
	emptyAggregateOwnerInventory = "[]"
)

type aggregateOwnerID struct {
	name string
	uid  ktypes.UID
}

func (owner aggregateOwnerID) inventoryEntry() string {
	if owner.uid == "" {
		return owner.name
	}
	return owner.name + "/" + string(owner.uid)
}

// shardOwnerInventory returns all readable owners even when part of the
// inventory is unknown. A missing shard has no owners.
func shardOwnerInventory(shard *frrtypes.FRRConfiguration) (sets.Set[aggregateOwnerID], bool) {
	if shard == nil {
		return nil, true
	}
	inventory := shard.Annotations[aggregateOwnersKey]
	switch inventory {
	case "":
		return nil, false
	case emptyAggregateOwnerInventory:
		return nil, len(shard.Spec.BGP.Routers) == 0
	}
	owners := sets.New[aggregateOwnerID]()
	complete := true
	for entry := range strings.SplitSeq(inventory, ",") {
		name, uid, hasUID := strings.Cut(entry, "/")
		if len(validation.IsDNS1123Subdomain(name)) != 0 || (hasUID && (uid == "" || strings.ContainsAny(uid, "/ \t\r\n"))) {
			complete = false
			continue
		}
		owners.Insert(aggregateOwnerID{name: name, uid: ktypes.UID(uid)})
	}
	return owners, complete
}

func (key aggregateKey) group() string {
	sum := sha256.Sum256([]byte(key.namespace + "/" + key.template + "/" + key.node))
	return fmt.Sprintf("%x", sum[:12])
}

func (key aggregateKey) templateName() string {
	return key.namespace + "/" + key.template
}

func (key aggregateKey) baseName() string {
	node := strings.TrimRight(key.node[:min(40, len(key.node))], ".-")
	return generateName + "node-" + node + "-" + key.group()
}

func (key aggregateKey) ownsShard(cfg *frrtypes.FRRConfiguration, number int) bool {
	return cfg.Namespace == key.namespace &&
		cfg.Name == fmt.Sprintf("%s-%d", key.baseName(), number) &&
		cfg.Labels[aggregateLabel] == "true" &&
		cfg.Labels[aggregateGroupLabel] == key.group() &&
		cfg.Annotations[aggregateTemplateKey] == key.templateName()
}

// isManagedAggregateShard identifies the complete controller-owned shard
// identity, not just user-copyable labels.
func isManagedAggregateShard(cfg *frrtypes.FRRConfiguration) bool {
	key, ok := aggregateKeyFromShard(cfg)
	if !ok {
		return false
	}
	number, err := strconv.Atoi(cfg.Annotations[aggregateShardKey])
	return err == nil && number >= 0 && key.ownsShard(cfg, number)
}

// readAggregateShards reads the group's admitted baseline. This also recovers
// shard placement after a restart without needing the original RA fragments.
func (c *Controller) readAggregateShards(ctx context.Context, key aggregateKey) (map[int]*frrtypes.FRRConfiguration, error) {
	client := c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace)
	existing, err := client.List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{aggregateGroupLabel: key.group()}.AsSelector().String(),
	})
	if err != nil {
		return nil, err
	}
	result := make(map[int]*frrtypes.FRRConfiguration, len(existing.Items))
	for i := range existing.Items {
		cfg := &existing.Items[i]
		number, err := strconv.Atoi(cfg.Annotations[aggregateShardKey])
		if err != nil || number < 0 || !key.ownsShard(cfg, number) {
			return nil, fmt.Errorf("cannot identify aggregate shard %s/%s", cfg.Namespace, cfg.Name)
		}
		result[number] = cfg
	}
	return result, nil
}

func aggregateFragmentConfigs(fragments []aggregateFragment) []*frrtypes.FRRConfiguration {
	configs := make([]*frrtypes.FRRConfiguration, 0, len(fragments))
	for _, fragment := range fragments {
		configs = append(configs, fragment.config)
	}
	return configs
}

func planAggregateShards(
	key aggregateKey,
	fragments []aggregateFragment,
	existing map[int]*frrtypes.FRRConfiguration,
) (map[int]*frrtypes.FRRConfiguration, error) {
	if len(fragments) == 0 {
		return nil, nil
	}
	configs := aggregateFragmentConfigs(fragments)
	spec, err := mergeFRRFragments(configs)
	if err != nil {
		return nil, err
	}
	desired := &frrtypes.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.baseName(),
			Namespace: key.namespace,
			Labels: map[string]string{
				aggregateLabel:                      "true",
				aggregateGroupLabel:                 key.group(),
				types.OvnRouteAdvertisementsNodeKey: util.RouteAdvertisementsNodeLabel(key.node),
			},
			Annotations: map[string]string{
				aggregateTemplateKey: key.templateName(),
				aggregateNodeKey:     key.node,
			},
		},
		Spec: spec,
	}
	return shardFRRConfiguration(desired, fragments, existing)
}

// Order updates so retained routes and owner identities keep a published
// copy during a move. Obsolete shards are deleted after all updates.
func aggregateWriteOrder(existing, desired map[int]*frrtypes.FRRConfiguration) ([]int, error) {
	remainingRoutes := make(map[shardRoute]int)
	remainingOwners := make(map[aggregateOwnerID]int)
	desiredOwners := make(map[string]aggregateOwnerID)
	for _, cfg := range desired {
		owners, _ := shardOwnerInventory(cfg)
		for owner := range owners {
			desiredOwners[owner.name] = owner
		}
	}
	ownersForWrite := func(cfg *frrtypes.FRRConfiguration) (sets.Set[aggregateOwnerID], bool) {
		inventory, complete := shardOwnerInventory(cfg)
		for owner := range inventory {
			if target, ok := desiredOwners[owner.name]; ok && owner != target && (owner.uid == "" || target.uid == "") {
				// A name-only entry is evidence for a possible match.
				// Two different known UIDs are separate owners.
				inventory.Delete(owner)
				inventory.Insert(target)
			}
		}
		return inventory, complete
	}

	unknownInventories := 0
	for _, cfg := range existing {
		for route := range shardRoutes(cfg) {
			remainingRoutes[route]++
		}
		owners, complete := ownersForWrite(cfg)
		for owner := range owners {
			remainingOwners[owner]++
		}
		if !complete {
			unknownInventories++
		}
	}
	retainedRoutes := sets.New[shardRoute]()
	type change struct {
		addRoutes, removeRoutes sets.Set[shardRoute]
		addOwners, removeOwners sets.Set[aggregateOwnerID]
		inventoryDelta          int
	}
	changes := make(map[int]change, len(desired))
	for number, cfg := range desired {
		before, after := shardRoutes(existing[number]), shardRoutes(cfg)
		for route := range after {
			retainedRoutes.Insert(route)
		}
		beforeOwners, beforeComplete := ownersForWrite(existing[number])
		afterOwners, afterComplete := ownersForWrite(cfg)
		delta := 0
		if !beforeComplete {
			delta--
		}
		if !afterComplete {
			delta++
		}
		changes[number] = change{
			addRoutes: after.Difference(before), removeRoutes: before.Difference(after),
			addOwners: afterOwners.Difference(beforeOwners), removeOwners: beforeOwners.Difference(afterOwners),
			inventoryDelta: delta,
		}
	}
	numbers := slices.Sorted(maps.Keys(desired))
	var order []int
	for len(numbers) > 0 {
		index := slices.IndexFunc(numbers, func(number int) bool {
			update := changes[number]
			for route := range update.removeRoutes {
				if retainedRoutes.Has(route) && remainingRoutes[route] == 1 {
					return false
				}
			}
			for owner := range update.removeOwners {
				if desiredOwners[owner.name] == owner && remainingOwners[owner] == 1 {
					return false
				}
			}
			if update.inventoryDelta < 0 && unknownInventories == 1 {
				// Preserve the last evidence of uncertain ownership
				// until every desired owner has a recorded copy.
				for _, owner := range desiredOwners {
					if remainingOwners[owner] == 0 && !update.addOwners.Has(owner) {
						return false
					}
				}
			}
			return true
		})
		if index < 0 {
			return nil, fmt.Errorf("%w: cannot move BGP routes or owners between shards without withdrawing them first", errConfig)
		}
		number := numbers[index]
		update := changes[number]
		for route := range update.removeRoutes {
			remainingRoutes[route]--
		}
		for route := range update.addRoutes {
			remainingRoutes[route]++
		}
		for owner := range update.removeOwners {
			remainingOwners[owner]--
		}
		for owner := range update.addOwners {
			remainingOwners[owner]++
		}
		unknownInventories += update.inventoryDelta
		order = append(order, number)
		numbers = slices.Delete(numbers, index, index+1)
	}
	return order, nil
}

// writeAggregateShards publishes desired shards before deleting obsolete ones.
// Each write is independent. If a later operation fails, the next reconcile
// starts from the shards that the API actually admitted.
func (c *Controller) writeAggregateShards(
	ctx context.Context,
	key aggregateKey,
	existing, desired map[int]*frrtypes.FRRConfiguration,
) error {
	return c.applyAggregateShards(ctx, key, existing, desired, nil)
}

func (c *Controller) applyAggregateShards(
	ctx context.Context,
	key aggregateKey,
	existing, desired map[int]*frrtypes.FRRConfiguration,
	dryRun []string,
) error {
	order, err := aggregateWriteOrder(existing, desired)
	if err != nil {
		return err
	}
	client := c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace)
	for _, number := range order {
		cfg := desired[number]
		old := existing[number]
		if old == nil {
			created, err := client.Create(ctx, cfg, metav1.CreateOptions{FieldManager: fieldManager, DryRun: dryRun})
			if err != nil {
				return fmt.Errorf("create aggregate shard %s/%s: %w", cfg.Namespace, cfg.Name, err)
			}
			if c.aggregate != nil && len(dryRun) == 0 {
				c.aggregate.pending.written(key.String(), created)
			}
			continue
		}

		if reflect.DeepEqual(cfg.Spec, old.Spec) && maps.Equal(cfg.Labels, old.Labels) && maps.Equal(cfg.Annotations, old.Annotations) {
			continue
		}
		update := cfg.DeepCopy()
		update.ResourceVersion = old.ResourceVersion
		updated, err := client.Update(ctx, update, metav1.UpdateOptions{FieldManager: fieldManager, DryRun: dryRun})
		if err != nil {
			return fmt.Errorf("update aggregate shard %s/%s: %w", cfg.Namespace, cfg.Name, err)
		}
		if c.aggregate != nil && len(dryRun) == 0 {
			c.aggregate.pending.written(key.String(), updated)
		}
	}
	for _, number := range slices.Sorted(maps.Keys(existing)) {
		if desired[number] != nil {
			continue
		}
		cfg := existing[number]
		err := client.Delete(ctx, cfg.Name, metav1.DeleteOptions{DryRun: dryRun, Preconditions: &metav1.Preconditions{
			UID: ptr.To(cfg.UID), ResourceVersion: ptr.To(cfg.ResourceVersion),
		}})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete aggregate shard %s/%s: %w", cfg.Namespace, cfg.Name, err)
		}
		if c.aggregate != nil && len(dryRun) == 0 {
			c.aggregate.pending.deleted(key.String(), cfg)
		}
	}
	return nil
}
