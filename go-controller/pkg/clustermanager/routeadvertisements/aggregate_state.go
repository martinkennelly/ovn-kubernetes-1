// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

type aggregateKey struct {
	namespace string
	template  string
	node      string
}

type fragmentOwner struct {
	name       string
	uid        types.UID
	generation int64
}

type aggregateFragment struct {
	owner  fragmentOwner
	config *frrtypes.FRRConfiguration
}

type aggregateSnapshot struct {
	revision  uint64
	fragments []aggregateFragment
	rejected  map[string]error
}

type aggregateGroup struct {
	revision          uint64
	candidates        map[string]aggregateFragment
	waiters           map[string]struct{}
	completed         uint64
	failures          map[string]error
	published         aggregateSnapshot
	isolationRevision uint64
	isolationFailures map[string]error
}

type advertisementFragments struct {
	owner     fragmentOwner
	fragments map[aggregateKey]*frrtypes.FRRConfiguration
}

// aggregateStore indexes desired fragments in both directions. The rendered
// configs are immutable after insertion, so publishing does not hold the lock.
type aggregateStore struct {
	mu       sync.Mutex
	revision uint64
	byRA     map[string]advertisementFragments
	byKey    map[aggregateKey]*aggregateGroup
	waiting  map[string]map[aggregateKey]uint64
	legacy   sets.Set[string]
	holds    map[aggregateKey]map[string]error
	runtime  map[string]string
}

func newAggregateStore() *aggregateStore {
	return &aggregateStore{
		byRA:    make(map[string]advertisementFragments),
		byKey:   make(map[aggregateKey]*aggregateGroup),
		waiting: make(map[string]map[aggregateKey]uint64),
		runtime: make(map[string]string),
		holds:   make(map[aggregateKey]map[string]error),
	}
}

// replace also keeps rejected desired candidates, so a later change to an
// affected aggregate can retry them without another RA informer event.
func (s *aggregateStore) replace(owner fragmentOwner, desired map[aggregateKey]*frrtypes.FRRConfiguration) []aggregateKey {
	s.mu.Lock()
	defer s.mu.Unlock()

	old := s.byRA[owner.name]
	changed := make([]aggregateKey, 0, max(len(old.fragments), len(desired)))
	for key, previous := range old.fragments {
		next, exists := desired[key]
		if exists && old.owner == owner && reflect.DeepEqual(previous.Spec, next.Spec) {
			continue
		}
		group := s.byKey[key]
		delete(group.candidates, owner.name)
		if !exists {
			s.markChanged(owner.name, key, group)
			changed = append(changed, key)
		}
	}
	for key, cfg := range desired {
		group := s.byKey[key]
		if group == nil {
			group = s.addGroup(key)
		}
		if _, exists := group.candidates[owner.name]; exists {
			continue
		}
		s.markChanged(owner.name, key, group)
		group.candidates[owner.name] = aggregateFragment{owner: owner, config: cfg}
		changed = append(changed, key)
	}
	if len(desired) == 0 {
		delete(s.byRA, owner.name)
	} else {
		s.byRA[owner.name] = advertisementFragments{owner: owner, fragments: maps.Clone(desired)}
	}
	return changed
}

func (s *aggregateStore) snapshot(key aggregateKey) aggregateSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	group := s.byKey[key]
	if group == nil {
		return aggregateSnapshot{}
	}
	result := aggregateSnapshot{revision: group.revision}
	if group.isolationRevision == group.revision {
		result.rejected = maps.Clone(group.isolationFailures)
	}
	for _, name := range slices.Sorted(maps.Keys(group.candidates)) {
		result.fragments = append(result.fragments, group.candidates[name])
	}
	return result
}

// addGroup and markChanged run with the store lock held.
func (s *aggregateStore) addGroup(key aggregateKey) *aggregateGroup {
	group := &aggregateGroup{
		candidates: make(map[string]aggregateFragment),
		waiters:    make(map[string]struct{}),
	}
	s.byKey[key] = group
	return group
}

func (s *aggregateStore) markChanged(name string, key aggregateKey, group *aggregateGroup) {
	s.revision++
	group.revision = s.revision
	if s.waiting[name] == nil {
		s.waiting[name] = make(map[aggregateKey]uint64)
	}
	s.waiting[name][key] = group.revision
	group.waiters[name] = struct{}{}
}

// excludeLegacy runs during startup, before the store is shared.
func (s *aggregateStore) excludeLegacy(groups sets.Set[string]) {
	s.legacy = groups
	for key := range s.byKey {
		if !s.legacy.Has(key.group()) {
			continue
		}
		delete(s.byKey, key)
		delete(s.holds, key)
		for name, entry := range s.byRA {
			delete(entry.fragments, key)
			delete(s.waiting[name], key)
			if len(entry.fragments) == 0 {
				delete(s.byRA, name)
			}
			if len(s.waiting[name]) == 0 {
				delete(s.waiting, name)
			}
		}
	}
}

func (s *aggregateStore) remember(key aggregateKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byKey[key] == nil {
		s.revision++
		s.addGroup(key).revision = s.revision
	}
}

// hold is only used while rebuilding the store. The live controller can
// release these holds after successful generation or owner deletion.
func (s *aggregateStore) hold(key aggregateKey, name string, err error) {
	if s.holds[key] == nil {
		s.holds[key] = make(map[string]error)
	}
	s.holds[key][name] = err
}

func (s *aggregateStore) groupHold(key aggregateKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(slices.Collect(maps.Values(s.holds[key]))...)
}

func (s *aggregateStore) ownerHold(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, owners := range s.holds {
		if err := owners[name]; err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *aggregateStore) releaseHold(name string) []aggregateKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	var released []aggregateKey
	for key, owners := range s.holds {
		if owners[name] == nil {
			continue
		}
		delete(owners, name)
		// Even a deleted owner with no generated fragment must wait for
		// the group's withdrawal before cleaning up its NAD references.
		s.markChanged(name, key, s.byKey[key])
		if len(owners) == 0 {
			delete(s.holds, key)
			released = append(released, key)
		}
	}
	return released
}

func (s *aggregateStore) manages(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, exists := s.byRA[name]
	return exists || len(s.waiting[name]) != 0
}

func (s *aggregateStore) keys() []aggregateKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.byKey))
}

func (s *aggregateStore) admitted(key aggregateKey) aggregateSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if group := s.byKey[key]; group != nil {
		return group.published
	}
	return aggregateSnapshot{}
}

func (s *aggregateStore) admittedConfigurations(name string) []*frrtypes.FRRConfiguration {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := sets.KeySet(s.byRA[name].fragments).Union(sets.KeySet(s.waiting[name]))
	var configs []*frrtypes.FRRConfiguration
	for key := range keys {
		for _, fragment := range s.byKey[key].published.fragments {
			if fragment.owner.name == name {
				configs = append(configs, fragment.config)
				break
			}
		}
	}
	return configs
}

func (s *aggregateStore) invalidate(key aggregateKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if group := s.byKey[key]; group != nil {
		s.revision++
		group.revision = s.revision
	}
}

// Complete records the actual admitted snapshot even if a newer revision
// arrived during the write. Only current results wake status waiters.
func (s *aggregateStore) complete(
	key aggregateKey, revision uint64, published []aggregateFragment, failures map[string]error, moreProbes bool,
) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group := s.byKey[key]
	if group == nil {
		return nil, false
	}
	group.published = aggregateSnapshot{revision: revision, fragments: published}
	if group.revision != revision {
		return nil, true
	}
	if moreProbes {
		group.isolationRevision, group.isolationFailures = revision, failures
		return nil, true
	}
	group.isolationRevision, group.isolationFailures = 0, nil
	group.completed, group.failures = revision, failures
	waiters := slices.Sorted(maps.Keys(group.waiters))
	if len(group.candidates) == 0 && len(waiters) == 0 && len(published) == 0 {
		delete(s.byKey, key)
	}
	return waiters, false
}

func (s *aggregateStore) outcome(name string) (bool, []error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting := s.waiting[name]
	var holds []error
	for key := range waiting {
		holds = append(holds, slices.Collect(maps.Values(s.holds[key]))...)
	}
	if len(holds) != 0 {
		// The hold owner will requeue this group when it can be rebuilt.
		return false, holds
	}
	for key, revision := range waiting {
		group := s.byKey[key]
		// A newer desired revision can change whether this fragment is still
		// admitted, so do not complete against an older publication.
		if group.completed < revision || group.completed != group.revision {
			return false, nil
		}
	}

	var failures []error
	for key := range waiting {
		group := s.byKey[key]
		if err := errors.Join(group.failures[name], group.failures[""]); err != nil {
			failures = append(failures, err)
			// Keep the waiter so a subsequent dependency change can resolve it.
			continue
		}
		delete(group.waiters, name)
		delete(waiting, key)
		if len(group.waiters) == 0 && len(group.candidates) == 0 && len(group.published.fragments) == 0 {
			delete(s.byKey, key)
		}
	}
	if len(waiting) == 0 {
		delete(s.waiting, name)
	}
	return true, failures
}

func (s *aggregateStore) recordNodeFailure(node, failure string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runtime[node] == failure {
		return nil
	}
	if failure == "" {
		delete(s.runtime, node)
	} else {
		s.runtime[node] = failure
	}
	names := make(map[string]struct{})
	for key, group := range s.byKey {
		if key.node == node {
			for _, fragment := range group.published.fragments {
				names[fragment.owner.name] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func (s *aggregateStore) nodeFailures(fragments map[aggregateKey]*frrtypes.FRRConfiguration) []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	failures := make(map[string]string)
	for key := range fragments {
		if failure := s.runtime[key.node]; failure != "" {
			failures[key.node] = failure
		}
	}
	var errs []error
	for _, node := range slices.Sorted(maps.Keys(failures)) {
		errs = append(errs, fmt.Errorf("%w: FRR %s failed for the admitted configuration on node %s", errConfig, failures[node], node))
	}
	return errs
}
