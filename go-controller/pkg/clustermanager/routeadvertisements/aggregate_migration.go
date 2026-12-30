// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	"golang.org/x/sync/errgroup"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	ratypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

const (
	migrationName        = "ovn-frr-aggregation-migration"
	migrationDenied      = "OVN FRR aggregation migration is frozen"
	migrationPhaseKey    = "phase"
	migrationFrozen      = "frozen"
	migrationDone        = "complete"
	migrationGroupPrefix = "group-"
	migrationLegacyGroup = "legacy"
	migrationRetiring    = "retiring"
	migrationRetired     = "retired"
	kwokNodeLabel        = "kwok.x-k8s.io/node"
	// Maximum concurrent legacy FRRConfiguration deletes within one group.
	legacyDeleteWorkers = 4
)

func legacyAggregateKey(cfg *frrtypes.FRRConfiguration) (aggregateKey, bool) {
	owner, templateAndNode, found := strings.Cut(cfg.Annotations[types.OvnRouteAdvertisementsKey], "/")
	if !found || owner == "" || cfg.Labels[types.OvnRouteAdvertisementsKey] != owner ||
		!strings.HasPrefix(cfg.Name, generateName) || cfg.Labels[aggregateLabel] == "true" {
		return aggregateKey{}, false
	}
	return aggregateKeyFromString(cfg.Namespace + "/" + templateAndNode)
}

func (c *Controller) migrationState(ctx context.Context) (*corev1.ConfigMap, error) {
	state, err := c.kubeClient.CoreV1().ConfigMaps(config.Kubernetes.OVNConfigNamespace).Get(ctx, migrationName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return state, err
}

func (c *Controller) writeMigrationState(ctx context.Context, state *corev1.ConfigMap, key, value string) error {
	state.Data[key] = value
	current, err := c.kubeClient.CoreV1().ConfigMaps(state.Namespace).Update(ctx, state, metav1.UpdateOptions{})
	if err == nil {
		*state = *current
	}
	return err
}

// verifyMigrationFence uses valid spec updates and requires the policy's own
// denial. An authorization error or a failure from another webhook is not proof.
func (c *Controller) verifyMigrationFence(
	ctx context.Context, probeRA string, ras []*ratypes.RouteAdvertisements, configs []*frrtypes.FRRConfiguration,
) error {
	binding, err := c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, migrationName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read migration admission binding: %w", err)
	}
	param := binding.Spec.ParamRef
	if binding.Spec.PolicyName != migrationName || !slices.Contains(binding.Spec.ValidationActions, "Deny") ||
		param == nil || param.Name != migrationName || param.Namespace != config.Kubernetes.OVNConfigNamespace ||
		param.ParameterNotFoundAction == nil || *param.ParameterNotFoundAction != "Deny" {
		return fmt.Errorf("migration admission binding is not configured to deny writes")
	}
	index := slices.IndexFunc(ras, func(ra *ratypes.RouteAdvertisements) bool { return ra.Name == probeRA })
	if index < 0 {
		return fmt.Errorf("cannot verify migration admission without probe RouteAdvertisements %q", probeRA)
	}
	probe := ras[index].DeepCopy()
	if probe.Spec.TargetVRF == "default" {
		probe.Spec.TargetVRF = "migration-probe"
	} else {
		probe.Spec.TargetVRF = "default"
	}
	dryRun := metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}
	_, err = c.raClient.K8sV1().RouteAdvertisements().Update(ctx, probe, dryRun)
	if !isMigrationDenial(err) {
		return fmt.Errorf("RouteAdvertisements migration probe did not receive the expected denial: %v", err)
	}

	for _, cfg := range configs {
		if strings.HasPrefix(cfg.Name, generateName) {
			continue
		}
		probe := cfg.DeepCopy()
		probe.Spec.NodeSelector = metav1.LabelSelector{
			MatchLabels: map[string]string{"k8s.ovn.org/route-advertisements-migration-probe": "true"},
		}
		_, err := c.frrClient.ApiV1beta1().FRRConfigurations(probe.Namespace).Update(ctx, probe, dryRun)
		if !isMigrationDenial(err) {
			return fmt.Errorf("FRRConfiguration migration probe did not receive the expected denial: %v", err)
		}
		return nil
	}
	return fmt.Errorf("cannot verify migration admission without a user FRRConfiguration to probe")
}

func isMigrationDenial(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), migrationDenied)
}

func (c *Controller) removeMigrationFence(ctx context.Context) error {
	client := c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	binding, err := client.Get(ctx, migrationName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	err = client.Delete(ctx, migrationName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID: ptr.To(binding.UID), ResourceVersion: ptr.To(binding.ResourceVersion),
	}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// compareMigrationSpecs checks that the generated fragments represent the same
// effective typed BGP routes and policies as the existing legacy objects.
func compareMigrationSpecs(legacy, desired []*frrtypes.FRRConfiguration) (bool, error) {
	before, err := mergeFRRFragments(legacy)
	if err != nil {
		return false, err
	}
	after, err := mergeFRRFragments(desired)
	return reflect.DeepEqual(before, after), err
}

// reloadAcknowledged derives the same digest as FRR-K8s from the configs that
// match this node. Older FRR-K8s reports omit the revision and cannot authorize
// deletion of the legacy input.
func (c *Controller) reloadAcknowledged(ctx context.Context, nodeName string, current []*frrtypes.FRRConfiguration) (bool, error) {
	observed, err := c.nodeLister.Get(nodeName)
	if err != nil {
		return false, err
	}
	node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if node.UID != observed.UID || !reflect.DeepEqual(node.Labels, observed.Labels) || nodeFieldsChanged(observed, node) {
		return false, fmt.Errorf("node %s changed since aggregate inputs were rendered", nodeName)
	}
	if node.Labels[kwokNodeLabel] == "fake" {
		return true, nil
	}
	want, err := matchingFRRRevision(node, current)
	if err != nil {
		return false, err
	}
	state, err := c.readFRRNodeState(ctx, nodeName)
	if err != nil {
		return false, err
	}
	// FRR-K8s mirrors revision digests into annotations when an older
	// FRRNodeState CRD prunes the status revision fields. Resolve each field
	// independently: a non-empty status revision stays authoritative, and the
	// annotation is only a fallback. Results always come from status, and the
	// annotation must never override a non-empty mismatched status revision.
	conversionRevision := state.Status.LastConversionRevision
	if conversionRevision == "" {
		conversionRevision = state.Annotations[conversionRevisionAnnotation]
	}
	reloadRevision := state.Status.LastReloadRevision
	if reloadRevision == "" {
		reloadRevision = state.Annotations[reloadRevisionAnnotation]
	}
	return want != "" && state.Status.LastConversionResult == "success" && conversionRevision == want &&
		state.Status.LastReloadResult == "success" && reloadRevision == want, nil
}

func (c *Controller) withdrawLegacyAggregateInputs(ctx context.Context, legacy []*frrtypes.FRRConfiguration, inputs uint64) error {
	errs := make([]error, len(legacy))
	var g errgroup.Group
	g.SetLimit(legacyDeleteWorkers)
	for i, cfg := range legacy {
		g.Go(func() error {
			if c.aggregateInputs.Load() != inputs {
				errs[i] = fmt.Errorf("node or network inputs changed during legacy cleanup")
				return nil
			}
			if cfg.Labels[types.OvnRouteAdvertisementsKey] == "" {
				errs[i] = fmt.Errorf("refusing to retire FRRConfiguration %s/%s without RA ownership", cfg.Namespace, cfg.Name)
				return nil
			}
			err := c.frrClient.ApiV1beta1().FRRConfigurations(cfg.Namespace).Delete(ctx, cfg.Name, metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{UID: ptr.To(cfg.UID), ResourceVersion: ptr.To(cfg.ResourceVersion)},
			})
			if err != nil && !apierrors.IsNotFound(err) {
				errs[i] = fmt.Errorf("retire legacy FRRConfiguration %s/%s: %w", cfg.Namespace, cfg.Name, err)
			}
			return nil
		})
	}
	// Wait for every independent delete before returning so retired/complete
	// cannot advance while any delete is pending. Per-index collection keeps
	// the joined error deterministic and preserves every failure.
	_ = g.Wait()
	return errors.Join(errs...)
}

// migrateLegacyGroups runs before the publisher starts normal reconciliation.
// The durable phase distinguishes a safe fallback before retirement from a
// partial retirement which must finish in the forward direction.
func (c *Controller) migrateLegacyGroups(
	ctx context.Context,
	state *corev1.ConfigMap,
	current []*frrtypes.FRRConfiguration,
	store *aggregateStore,
	legacyCanCoexist func(aggregateKey, string) bool,
	inputs uint64,
) (sets.Set[string], error) {
	legacy := make(map[aggregateKey][]*frrtypes.FRRConfiguration)
	for _, cfg := range current {
		if key, owned := legacyAggregateKey(cfg); owned {
			legacy[key] = append(legacy[key], cfg)
		}
	}

	// Retain decisions for groups with no current advertisements or objects.
	// A new advertisement can select such a group after this restart.
	keepLegacy := sets.New[string]()
	if state != nil {
		for key, phase := range state.Data {
			if group, ok := strings.CutPrefix(key, migrationGroupPrefix); ok && phase == migrationLegacyGroup {
				keepLegacy.Insert(group)
			}
		}
	}
	if state == nil || state.Data[migrationPhaseKey] == migrationDone {
		for _, key := range store.keys() {
			if keepLegacy.Has(key.group()) {
				continue
			}
			// Advertisements that use the legacy publisher can coexist with a
			// migrated group. Only legacy outputs of other owners need fencing.
			if slices.ContainsFunc(legacy[key], func(cfg *frrtypes.FRRConfiguration) bool {
				return !legacyCanCoexist(key, cfg.Labels[types.OvnRouteAdvertisementsKey])
			}) {
				return nil, fmt.Errorf("legacy FRRConfigurations for %s require a verified migration fence", key.String())
			}
		}
		if state != nil {
			return keepLegacy, c.removeMigrationFence(ctx)
		}
		return keepLegacy, nil
	}
	if state.Data[migrationPhaseKey] != migrationFrozen {
		return nil, fmt.Errorf("unexpected aggregation migration phase %q", state.Data[migrationPhaseKey])
	}
	for key := range legacy {
		store.remember(key)
	}

	keys := store.keys()
	slices.SortFunc(keys, func(a, b aggregateKey) int { return strings.Compare(a.String(), b.String()) })
	var pending []error
	for _, key := range keys {
		group := key.group()
		phaseKey := migrationGroupPrefix + group
		phase := state.Data[phaseKey]
		if phase == migrationLegacyGroup {
			continue
		}
		if phase == migrationRetired || (len(legacy[key]) == 0 && phase != migrationRetiring) {
			continue
		}
		if hold := store.groupHold(key); hold != nil {
			pending = append(pending, hold)
			continue
		}
		fragments := store.snapshot(key).fragments
		old := legacy[key]
		existing, err := c.readAggregateShards(ctx, key)
		if err != nil {
			return nil, err
		}
		shards, err := planAggregateShards(key, fragments, existing)
		if phase != migrationRetiring {
			equivalent, compareErr := compareMigrationSpecs(old, aggregateFragmentConfigs(fragments))
			if (!equivalent || compareErr != nil || err != nil) && len(existing) == 0 {
				if err := c.writeMigrationState(ctx, state, phaseKey, migrationLegacyGroup); err != nil {
					return nil, err
				}
				keepLegacy.Insert(group)
				continue
			}
			if !equivalent || compareErr != nil {
				pending = append(pending, fmt.Errorf("%s: candidate no longer matches legacy routes after coexistence began", key.String()))
				continue
			}
		}
		if err != nil {
			pending = append(pending, fmt.Errorf("%s: %w", key.String(), err))
			continue
		}
		if len(shards) == 0 {
			pending = append(pending, fmt.Errorf("%s: cannot prove replacement coverage", key.String()))
			continue
		}
		if candidate := shards[0]; candidate != nil && candidate.Spec.Raw.Config != "" {
			if err := c.validateAggregateRawOrder(key, candidate.Spec.Raw); err != nil {
				if errors.Is(err, errConfig) && phase != migrationRetiring && len(existing) == 0 {
					if err := c.writeMigrationState(ctx, state, phaseKey, migrationLegacyGroup); err != nil {
						return nil, err
					}
					keepLegacy.Insert(group)
					continue
				}
				pending = append(pending, err)
				continue
			}
		}

		if !sameAggregateSpecs(shards, existing) {
			if err := c.applyAggregateShards(ctx, key, existing, shards, []string{metav1.DryRunAll}); err != nil {
				if confirmedAggregateConflict(err) && phase != migrationRetiring && len(existing) == 0 {
					if err := c.writeMigrationState(ctx, state, phaseKey, migrationLegacyGroup); err != nil {
						return nil, err
					}
					keepLegacy.Insert(group)
					continue
				}
				pending = append(pending, err)
				continue
			}
			if err := c.writeAggregateShards(ctx, key, existing, shards); err != nil {
				pending = append(pending, err)
				continue
			}
			pending = append(pending, fmt.Errorf("%s: awaiting the published aggregate revision", key.String()))
			continue
		}
		acknowledged, err := c.reloadAcknowledged(ctx, key.node, current)
		if err != nil || !acknowledged {
			pending = append(pending, errors.Join(fmt.Errorf("%s: waiting for FRR to reload the current inputs", key.String()), err))
			continue
		}
		if len(old) != 0 {
			if c.aggregateInputs.Load() != inputs {
				return nil, fmt.Errorf("node or network inputs changed during migration")
			}
			if phase != migrationRetiring {
				if err := c.writeMigrationState(ctx, state, phaseKey, migrationRetiring); err != nil {
					return nil, err
				}
			}
			if err := c.withdrawLegacyAggregateInputs(ctx, old, inputs); err != nil {
				pending = append(pending, err)
				continue
			}
			pending = append(pending, fmt.Errorf("%s: awaiting FRR reload after legacy cleanup", key.String()))
			continue
		}
		if err := c.writeMigrationState(ctx, state, phaseKey, migrationRetired); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(pending...); err != nil {
		return nil, err
	}
	if err := c.writeMigrationState(ctx, state, migrationPhaseKey, migrationDone); err != nil {
		return nil, err
	}
	return keepLegacy, c.removeMigrationFence(ctx)
}
