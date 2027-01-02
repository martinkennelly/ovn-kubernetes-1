// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"

	controllerutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	ratypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const (
	aggregateBootstrap     = "bootstrap"
	maxAdmissionProbes     = 16
	aggregateStatePrefix   = "frrnodestate/"
	aggregateStateInterval = 15 * time.Second
)

var (
	errAggregateHandoff    = fmt.Errorf("%w: restore an aggregate-compatible configuration before changing publication mode", errConfig)
	errAggregateInProgress = errors.New("waiting for FRRConfiguration aggregate publication")
	errAggregateHeld       = errors.New("retaining published FRRConfiguration shards")
)

type aggregateController struct {
	store   *aggregateStore
	queue   controllerutil.Reconciler
	pending *pendingWrites
	ready   atomic.Bool

	bootstrapMu   sync.Mutex
	bootstrapKeys sets.Set[string]
}

// deferUntilReady retains even keys for deleted RAs, which ReconcileAll cannot
// recover from the informer once the store is published.
func (a *aggregateController) deferUntilReady(name string) bool {
	if a.ready.Load() {
		return false
	}
	a.bootstrapMu.Lock()
	defer a.bootstrapMu.Unlock()
	if a.ready.Load() {
		return false
	}
	if a.bootstrapKeys == nil {
		a.bootstrapKeys = sets.New[string]()
	}
	a.bootstrapKeys.Insert(name)
	return true
}

func (c *Controller) newAggregateController() *aggregateController {
	return &aggregateController{
		store: newAggregateStore(),
		queue: controllerutil.NewReconciler("routeadvertisements aggregate publisher", &controllerutil.ReconcilerConfig{
			Reconcile:   c.reconcileAggregate,
			Threadiness: 4,
			MaxAttempts: controllerutil.InfiniteAttempts,
		}),
		pending: newPendingWrites(c.wf.FRRConfigurationsInformer().Informer().GetStore()),
	}
}

func (key aggregateKey) String() string {
	return key.templateName() + "/" + key.node
}

func aggregateKeyFromString(value string) (aggregateKey, bool) {
	parts := strings.Split(value, "/")
	if len(parts) != 3 || slices.Contains(parts, "") {
		return aggregateKey{}, false
	}
	return aggregateKey{namespace: parts[0], template: parts[1], node: parts[2]}, true
}

func aggregateKeyFromShard(object *frrtypes.FRRConfiguration) (aggregateKey, bool) {
	if object == nil || object.Labels[aggregateLabel] != "true" {
		return aggregateKey{}, false
	}
	return aggregateKeyFromString(object.Annotations[aggregateTemplateKey] + "/" + object.Annotations[aggregateNodeKey])
}

func ownerForRA(name string, ra *ratypes.RouteAdvertisements) fragmentOwner {
	owner := fragmentOwner{name: name}
	if ra != nil {
		owner.uid, owner.generation = ra.UID, ra.Generation
	}
	return owner
}

func podNetworkOnly(ra *ratypes.RouteAdvertisements) bool {
	return slices.Equal(ra.Spec.Advertisements, []ratypes.AdvertisementType{ratypes.PodNetwork})
}

func aggregateAdvertisementSupported(ra *ratypes.RouteAdvertisements) bool {
	return podNetworkOnly(ra) && !util.IsEVPNEnabled()
}

// aggregateFragments restricts shared publication to the pod-network unicast
// case for networks that do not require the node's single-owner readiness index.
func (c *Controller) aggregateFragments(ra *ratypes.RouteAdvertisements, result *frrGenerationResult) (map[aggregateKey]*frrtypes.FRRConfiguration, bool, error) {
	if ra != nil && (!aggregateAdvertisementSupported(ra) || result.requiresOwnerLabel) {
		return nil, false, nil
	}
	fragments := make(map[aggregateKey]*frrtypes.FRRConfiguration, len(result.frrConfigs))
	for _, cfg := range result.frrConfigs {
		owner, templateAndNode, ok := strings.Cut(cfg.Annotations[types.OvnRouteAdvertisementsKey], "/")
		key, valid := aggregateKeyFromString(cfg.Namespace + "/" + templateAndNode)
		if !ok || !valid || ra == nil || owner != ra.Name {
			return nil, false, fmt.Errorf("generated FRRConfiguration has invalid ownership")
		}
		template, err := c.frrLister.FRRConfigurations(key.namespace).Get(key.template)
		if err != nil {
			return nil, false, err
		}
		if template.Spec.Raw.Config != "" {
			return nil, false, nil
		}
		fragments[key] = cfg
	}
	return fragments, true, nil
}

func (c *Controller) listFRRConfigurations(ctx context.Context) ([]*frrtypes.FRRConfiguration, error) {
	client := c.frrClient.ApiV1beta1().FRRConfigurations("")
	options := metav1.ListOptions{Limit: 500}
	var configs []*frrtypes.FRRConfiguration
	for {
		page, err := client.List(ctx, options)
		if err != nil {
			return nil, err
		}
		for i := range page.Items {
			configs = append(configs, &page.Items[i])
		}
		if page.Continue == "" {
			return configs, nil
		}
		options.Continue = page.Continue
	}
}

func (c *Controller) bootstrapAggregatePublisher(ctx context.Context) error {
	inputs := c.aggregateInputs.Load()
	state, err := c.migrationState(ctx)
	if err != nil {
		return err
	}
	current, err := c.listFRRConfigurations(ctx)
	if err != nil {
		return err
	}
	ras, err := c.raLister.List(labels.Everything())
	if err != nil {
		return err
	}
	if state != nil && state.Data[migrationPhaseKey] == migrationFrozen {
		if err := c.verifyMigrationFence(ctx, state.Data["probeRA"], ras, current); err != nil {
			return err
		}
		// Make a fresh read behind the admission fence. Do not treat the probe
		// inputs as the snapshot that will authorize retiring legacy objects.
		current, err = c.listFRRConfigurations(ctx)
		if err != nil {
			return err
		}
		live, err := c.raClient.K8sV1().RouteAdvertisements().List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		ras = make([]*ratypes.RouteAdvertisements, 0, len(live.Items))
		for i := range live.Items {
			ras = append(ras, &live.Items[i])
		}
	}

	store := newAggregateStore()
	publishedOwners := make(map[aggregateOwnerID]sets.Set[aggregateKey])
	attributed := sets.New[aggregateKey]()
	unattributed := sets.New[aggregateKey]()
	for _, cfg := range current {
		key, ok := aggregateKeyFromShard(cfg)
		if !ok {
			continue
		}
		store.remember(key)
		// Old shards can repeat the group inventory. New shards list
		// local owners. Union all readable entries, including those on
		// obsolete shards that a partially successful write left behind.
		owners, complete := shardOwnerInventory(cfg)
		for owner := range owners {
			if publishedOwners[owner] == nil {
				publishedOwners[owner] = sets.New[aggregateKey]()
			}
			publishedOwners[owner].Insert(key)
		}
		if complete {
			attributed.Insert(key)
		} else {
			unattributed.Insert(key)
		}
	}
	legacyRAs := sets.New[string]()
	pendingRAs := make(map[string]sets.Set[aggregateKey])
	for _, ra := range ras {
		result := c.generateFRRConfigurations(ctx, ra)
		fragments, supported, err := c.aggregateFragments(ra, &result)
		if !supported && err == nil {
			legacyRAs.Insert(ra.Name)
		}
		failure := errors.Join(result.failureError(), err)
		if failure != nil || !supported {
			keys := publishedOwners[aggregateOwnerID{name: ra.Name, uid: ra.UID}]
			// Names alone are possible matches in older inventories.
			if nameOnly := publishedOwners[aggregateOwnerID{name: ra.Name}]; len(nameOnly) != 0 {
				keys = keys.Union(nameOnly)
			}
			if supported && errors.Is(result.err, errPending) {
				pendingRAs[ra.Name] = keys
			}
			// An RA still on its original, non-PodNetwork-only spec
			// could never have contributed to an older shard.
			if ra.Generation != 1 || podNetworkOnly(ra) {
				keys = keys.Union(unattributed)
			}
			for key := range keys {
				if !supported && err == nil {
					store.hold(key, ra.Name, fmt.Errorf("%w for %s: RouteAdvertisements %s: %w",
						errAggregateHeld, key, ra.Name, errAggregateHandoff))
				} else {
					store.hold(key, ra.Name, fmt.Errorf("%w for %s until RouteAdvertisements %s can regenerate: %w",
						errAggregateHeld, key, ra.Name, failure))
				}
			}
			continue
		}
		if supported {
			store.replace(ownerForRA(ra.Name, ra), fragments)
		}
	}
	legacyCanCoexist := func(key aggregateKey, name string) bool {
		if legacyRAs.Has(name) {
			return true
		}
		// A pending RA can have a per-owner object beside a shard even if
		// generation stopped before discovering its publication mode.
		// A complete inventory must place that object outside the aggregate.
		publishedKeys, pending := pendingRAs[name]
		return pending && attributed.Has(key) && !unattributed.Has(key) && !publishedKeys.Has(key)
	}
	legacy, err := c.migrateLegacyGroups(ctx, state, current, store, legacyCanCoexist, inputs)
	if err != nil {
		return err
	}
	store.excludeLegacy(legacy)
	c.aggregate.bootstrapMu.Lock()
	c.aggregate.store = store
	c.aggregate.ready.Store(true)
	deferred := c.aggregate.bootstrapKeys
	c.aggregate.bootstrapKeys = nil
	c.aggregate.bootstrapMu.Unlock()
	for name := range deferred {
		c.raController.Reconcile(name)
	}
	for _, key := range store.keys() {
		c.aggregate.queue.Reconcile(key.String())
	}
	c.raController.ReconcileAll()
	return nil
}

func (c *Controller) reconcileAggregate(ctx context.Context, value string) error {
	if value == aggregateBootstrap {
		return c.bootstrapAggregatePublisher(ctx)
	}
	if !c.aggregate.ready.Load() {
		return errAggregateInProgress
	}
	if node, ok := strings.CutPrefix(value, aggregateStatePrefix); ok {
		return c.observeAggregateNode(ctx, node)
	}
	key, valid := aggregateKeyFromString(value)
	if !valid {
		return fmt.Errorf("invalid aggregate key %q", value)
	}
	store := c.aggregate.store
	if store.legacy.Has(key.group()) || store.groupHold(key) != nil {
		return nil
	}
	snapshot := store.snapshot(key)
	if snapshot.revision == 0 {
		// Recover an externally created orphan and clean it up safely.
		store.remember(key)
		snapshot = store.snapshot(key)
	}
	published, failures, moreProbes, err := c.publishAggregateSnapshot(ctx, key, snapshot, store.admitted(key))
	if err != nil {
		return err
	}
	waiters, newer := store.complete(key, snapshot.revision, published, failures, moreProbes)
	if newer {
		c.aggregate.queue.Reconcile(value)
	}
	for _, name := range waiters {
		c.raController.Reconcile(name)
	}
	if len(published) > 0 && c.frrClient.ApiV1beta1().RESTClient() != nil {
		c.aggregate.queue.ReconcileAfter(aggregateStatePrefix+key.node, aggregateStateInterval)
	}
	return nil
}

func confirmedAggregateConflict(err error) bool {
	return err != nil && (errors.Is(err, errConfig) ||
		((apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) && strings.Contains(err.Error(), "FRRConfiguration conflict for node ")))
}

func (c *Controller) publishAggregateSnapshot(
	ctx context.Context, key aggregateKey, desired, admitted aggregateSnapshot,
) ([]aggregateFragment, map[string]error, bool, error) {
	existing, err := c.readAggregateShards(ctx, key)
	if err != nil {
		return nil, nil, false, err
	}
	preflight := func(fragments []aggregateFragment) (map[int]*frrtypes.FRRConfiguration, error) {
		shards, err := planAggregateShards(key, fragments, existing)
		if err != nil {
			return nil, err
		}
		if candidate := shards[0]; candidate != nil && candidate.Spec.Raw.Config != "" {
			if current := existing[0]; current == nil || current.Spec.Raw != candidate.Spec.Raw {
				if err := c.validateAggregateRawOrder(key, candidate.Spec.Raw); err != nil {
					return nil, err
				}
			}
		}
		return shards, c.applyAggregateShards(ctx, key, existing, shards, []string{metav1.DryRunAll})
	}
	shards, err := preflight(desired.fragments)
	if err == nil {
		return desired.fragments, nil, false, c.writeAggregateShards(ctx, key, existing, shards)
	}
	if !confirmedAggregateConflict(err) {
		return nil, nil, false, err
	}
	initialConflict := err
	previous, mergeErr := planAggregateShards(key, admitted.fragments, existing)
	if mergeErr != nil || !maps.EqualFunc(previous, existing, func(before, current *frrtypes.FRRConfiguration) bool {
		// Identical routes can have different owners after a partial write.
		return reflect.DeepEqual(before.Spec, current.Spec) &&
			before.Annotations[aggregateOwnersKey] == current.Annotations[aggregateOwnersKey]
	}) {
		// After a restart or partial write the stored configs may not be
		// attributable. Leave the live routes alone until a full candidate fits.
		return admitted.fragments, map[string]error{"": fmt.Errorf("%w on node %s: %v", errConfig, key.node, initialConflict)}, false, nil
	}

	want := make(map[string]aggregateFragment, len(desired.fragments))
	for _, fragment := range desired.fragments {
		want[fragment.owner.name] = fragment
	}
	accepted := make(map[string]aggregateFragment, len(admitted.fragments))
	for _, old := range admitted.fragments {
		if next, exists := want[old.owner.name]; exists && next.owner.uid == old.owner.uid {
			accepted[old.owner.name] = old
		}
	}
	ordered := func(fragments map[string]aggregateFragment) []aggregateFragment {
		result := make([]aggregateFragment, 0, len(fragments))
		for _, name := range slices.Sorted(maps.Keys(fragments)) {
			result = append(result, fragments[name])
		}
		return result
	}

	shards, err = preflight(ordered(accepted))
	if err != nil {
		if !confirmedAggregateConflict(err) {
			return nil, nil, false, err
		}
		return admitted.fragments, map[string]error{"": fmt.Errorf("%w: cannot withdraw exports on node %s: %v", errConfig, key.node, err)}, false, nil
	}
	failures := desired.rejected
	if failures == nil {
		failures = make(map[string]error)
	}
	probes := 0
	moreProbes := false
	for _, candidate := range desired.fragments {
		name := candidate.owner.name
		if failures[name] != nil {
			continue
		}
		before, exists := accepted[name]
		if exists && reflect.DeepEqual(before.config.Spec, candidate.config.Spec) {
			accepted[name] = candidate
			continue
		}
		if probes == maxAdmissionProbes {
			moreProbes = true
			break
		}
		probes++
		accepted[name] = candidate
		next, err := preflight(ordered(accepted))
		if err == nil {
			shards = next
			continue
		}
		if !confirmedAggregateConflict(err) {
			return nil, nil, false, err
		}
		if exists {
			accepted[name] = before
		} else {
			delete(accepted, name)
		}
		failures[name] = fmt.Errorf("%w on node %s: %v", errConfig, key.node, err)
	}
	return ordered(accepted), failures, moreProbes, c.writeAggregateShards(ctx, key, existing, shards)
}

// Collapsing identical blocks is safe for the unicast fixture. A different
// applicable raw block can make a generated object's name significant even
// when both objects have the same priority.
func (c *Controller) validateAggregateRawOrder(key aggregateKey, raw frrtypes.RawConfig) error {
	node, err := c.nodeLister.Get(key.node)
	if err != nil {
		return err
	}
	configs, err := c.frrLister.List(labels.Everything())
	if err != nil {
		return err
	}
	candidateVRFs, candidateScopesKnown := rawConfigVRFScopes(raw.Config)
	for _, cfg := range configs {
		if cfg.Spec.Raw.Config == "" || cfg.Spec.Raw == raw || cfg.Labels[aggregateGroupLabel] == key.group() {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&cfg.Spec.NodeSelector)
		if err != nil {
			return err
		}
		if selector.Matches(labels.Set(node.Labels)) {
			// Different aggregate RAs can safely share a node when their
			// controller-generated raw configs own disjoint VRF scopes.
			// They can also share the default VRF when their router blocks
			// are composable in either order (same ASN, compatible
			// address-family state, and no conflicting neighbors).
			// Preserve the fail-closed behavior for user-authored or
			// unrecognized raw config.
			if candidateScopesKnown && (isManagedAggregateShard(cfg) || isControllerGeneratedLegacyFRRConfiguration(cfg)) {
				existingVRFs, scopesKnown := rawConfigVRFScopes(cfg.Spec.Raw.Config)
				if scopesKnown {
					if disjointVRFScopes(candidateVRFs, existingVRFs) {
						continue
					}
					if composableAggregateDefaultVRF(candidateVRFs, existingVRFs, raw.Config, cfg.Spec.Raw.Config) {
						continue
					}
				}
			}
			return fmt.Errorf("%w: raw config ordering depends on FRRConfiguration %s/%s on node %s", errConfig, cfg.Namespace, cfg.Name, key.node)
		}
	}
	return nil
}

// isControllerGeneratedLegacyFRRConfiguration identifies the per-RA objects
// written by the legacy publisher. Unlike aggregate shards, their names have
// random suffixes, so their validated ownership metadata and controller
// field-manager identity are checked before their raw config can participate
// in aggregate ordering decisions.
func isControllerGeneratedLegacyFRRConfiguration(cfg *frrtypes.FRRConfiguration) bool {
	if cfg.GenerateName != generateName || !strings.HasPrefix(cfg.Name, generateName) {
		return false
	}
	if !isOwnUpdate(cfg.ManagedFields) {
		return false
	}
	if cfg.Annotations[types.OvnRouteAdvertisementsValidatedKey] != "true" {
		return false
	}
	key := strings.Split(cfg.Annotations[types.OvnRouteAdvertisementsKey], "/")
	if len(key) != 3 || key[0] == "" || key[1] == "" || key[2] == "" {
		return false
	}
	return cfg.Labels[types.OvnRouteAdvertisementsKey] == key[0] &&
		cfg.Labels[types.OvnRouteAdvertisementsNodeKey] == util.RouteAdvertisementsNodeLabel(key[2])
}

func sameAggregateSpecs(a, b map[int]*frrtypes.FRRConfiguration) bool {
	return maps.EqualFunc(a, b, func(a, b *frrtypes.FRRConfiguration) bool {
		return reflect.DeepEqual(a.Spec, b.Spec)
	})
}

func (c *Controller) submitAggregate(
	ctx context.Context, name string, ra *ratypes.RouteAdvertisements, result *frrGenerationResult,
) (bool, error) {
	aggregate := c.aggregate
	if aggregate == nil {
		return c.updateFRRConfigurations(ctx, name, result)
	}
	store := aggregate.store
	hold := store.ownerHold(name)
	if hold != nil && ra != nil && result.failureError() != nil {
		return false, hold
	}
	fragments, supported, err := c.aggregateFragments(ra, result)
	if err != nil {
		return false, err
	}
	if !supported {
		if hold != nil {
			return false, hold
		}
		if store.manages(name) {
			return false, fmt.Errorf("%w: %w", errAggregateHeld, errAggregateHandoff)
		}
		return c.updateFRRConfigurations(ctx, name, result)
	}
	var legacyConfigs []*frrtypes.FRRConfiguration
	for key, cfg := range fragments {
		if store.legacy.Has(key.group()) {
			legacyConfigs = append(legacyConfigs, cfg)
			delete(fragments, key)
		}
	}
	if len(fragments) == 0 && !store.manages(name) && hold == nil {
		return c.updateFRRConfigurations(ctx, name, result)
	}
	if hold != nil {
		// A stale informer result cannot authorize retirement of the
		// only published copy. Recheck before releasing the group.
		if err := c.verifyAggregateOwner(ctx, name, ra); err != nil {
			return false, err
		}
	}
	changed := store.replace(ownerForRA(name, ra), fragments)
	changed = append(changed, store.releaseHold(name)...)
	for _, key := range changed {
		aggregate.queue.Reconcile(key.String())
	}
	ready, failures := store.outcome(name)
	for _, failure := range failures {
		if errors.Is(failure, errAggregateHeld) {
			return false, errors.Join(failures...)
		}
	}
	if !ready {
		return false, errAggregateInProgress
	}
	if len(failures) != 0 {
		c.recordFRRConfigurationMetrics(name, nil, true)
		result.failedFRRUpdate = true
		return false, &nodeGenerationError{errs: failures}
	}

	// The asynchronous publication might have completed after an update or a
	// same-name recreation. Recheck identity and generation before NAD writes.
	if err := c.verifyAggregateOwner(ctx, name, ra); err != nil {
		return false, err
	}
	// Keep any deliberately retained legacy groups current without recreating
	// single-RA objects for groups already migrated.
	result.nodeErrors = append(result.nodeErrors, store.nodeFailures(fragments)...)
	result.frrConfigs = legacyConfigs
	return c.updateFRRConfigurations(ctx, name, result)
}

func (c *Controller) verifyAggregateOwner(ctx context.Context, name string, ra *ratypes.RouteAdvertisements) error {
	current, err := c.raClient.K8sV1().RouteAdvertisements().Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if (ra == nil && err == nil) || (ra != nil && (apierrors.IsNotFound(err) || current.UID != ra.UID || current.Generation != ra.Generation)) {
		c.raController.Reconcile(name)
		return errAggregateInProgress
	}
	return nil
}
