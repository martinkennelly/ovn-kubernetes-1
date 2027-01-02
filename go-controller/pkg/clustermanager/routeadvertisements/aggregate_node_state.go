// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type frrInputStatus struct {
	LastConversionResult   string `json:"lastConversionResult"`
	LastConversionRevision string `json:"lastConversionRevision"`
	LastReloadResult       string `json:"lastReloadResult"`
	LastReloadRevision     string `json:"lastReloadRevision"`
}

const (
	conversionRevisionAnnotation = "frrk8s.metallb.io/last-conversion-revision"
	reloadRevisionAnnotation     = "frrk8s.metallb.io/last-reload-revision"
)

// frrNodeState keeps the status result authoritative. FRR-K8s mirrors the
// revision digests into annotations when an older FRRNodeState CRD prunes the
// status revision fields, but status and annotations are not written
// atomically, so annotations are only a fallback for acknowledgement.
type frrNodeState struct {
	Status      frrInputStatus
	Annotations map[string]string
}

// matchingFRRRevision uses the same input identity as the FRR-K8s daemon.
func matchingFRRRevision(node *corev1.Node, configs []*frrtypes.FRRConfiguration) (string, error) {
	var versions []string
	hasAggregate := false
	for _, cfg := range configs {
		selector, err := metav1.LabelSelectorAsSelector(&cfg.Spec.NodeSelector)
		if err != nil {
			return "", err
		}
		if selector.Matches(labels.Set(node.Labels)) {
			hasAggregate = hasAggregate || cfg.Labels[aggregateLabel] == "true"
			versions = append(versions, fmt.Sprintf("%s/%s %s %d", cfg.Namespace, cfg.Name, cfg.UID, cfg.Generation))
		}
	}
	if !hasAggregate {
		return "", nil
	}
	slices.Sort(versions)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(versions, "\n")))), nil
}

func (c *Controller) readFRRNodeState(ctx context.Context, node string) (frrNodeState, error) {
	var state struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Status frrInputStatus `json:"status"`
	}
	data, err := c.frrClient.ApiV1beta1().RESTClient().Get().Resource("frrnodestates").Name(node).DoRaw(ctx)
	if err != nil {
		return frrNodeState{Status: state.Status}, err
	}
	err = json.Unmarshal(data, &state)
	return frrNodeState{Status: state.Status, Annotations: state.Metadata.Annotations}, err
}

// readFRRNodeStatus deliberately returns only status so failure observation
// cannot consume annotation fallback values during a status/annotation update
// gap. Revision acknowledgement uses readFRRNodeState instead.
func (c *Controller) readFRRNodeStatus(ctx context.Context, node string) (frrInputStatus, error) {
	state, err := c.readFRRNodeState(ctx, node)
	return state.Status, err
}

func (status frrInputStatus) failure(revision string) string {
	if revision == "" {
		return ""
	}
	if status.LastConversionRevision == revision && status.LastConversionResult != "success" {
		return "conversion"
	}
	if status.LastReloadRevision == revision && status.LastReloadResult != "success" {
		return "reload"
	}
	return ""
}

func (c *Controller) observeAggregateNode(ctx context.Context, name string) error {
	node, err := c.nodeLister.Get(name)
	if apierrors.IsNotFound(err) || (err == nil && node.Labels[kwokNodeLabel] == "fake") {
		c.aggregate.store.recordNodeFailure(name, "")
		return nil
	}
	if err != nil {
		return err
	}
	configs, err := c.frrLister.List(labels.Everything())
	if err != nil {
		return err
	}
	revision, err := matchingFRRRevision(node, configs)
	if err != nil {
		return err
	}
	var failure string
	if revision != "" {
		status, err := c.readFRRNodeStatus(ctx, name)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		failure = status.failure(revision)
		c.aggregate.queue.ReconcileAfter(aggregateStatePrefix+name, aggregateStateInterval)
	}
	for _, ra := range c.aggregate.store.recordNodeFailure(name, failure) {
		c.raController.Reconcile(ra)
	}
	return nil
}
