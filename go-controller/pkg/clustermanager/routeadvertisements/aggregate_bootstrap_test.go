// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"testing"

	"github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	controllerutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	ratypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1"
	ralisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/listers/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

type pausedRAList struct {
	ralisters.RouteAdvertisementsLister
	listed chan struct{}
	resume chan struct{}
}

func (l pausedRAList) List(selector labels.Selector) ([]*ratypes.RouteAdvertisements, error) {
	ras, err := l.RouteAdvertisementsLister.List(selector)
	close(l.listed)
	<-l.resume
	return ras, err
}

type bootstrapRAQueue struct {
	controllerutil.Controller
	keys []string
}

func (q *bootstrapRAQueue) Reconcile(key string) { q.keys = append(q.keys, key) }
func (q *bootstrapRAQueue) ReconcileAll()        {}

func TestAggregateBootstrapReplaysDeletedOwner(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0", generatedFRRConfig("old", "old-node", true))
	config.OVNKubernetesFeature.EnableEVPN = false
	tt.useTypedPeeringTemplate()
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	c.aggregate = c.newAggregateController()
	ras := c.raClient.K8sV1().RouteAdvertisements()
	other := (&testRA{Name: "other", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	_, err := ras.Create(ctx, other, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(other.Name); return err }).Should(gomega.Succeed())

	queue := &bootstrapRAQueue{Controller: c.raController}
	c.raController = queue
	lister := pausedRAList{c.raLister, make(chan struct{}), make(chan struct{})}
	c.raLister = lister
	finished := make(chan error, 1)
	go func() { finished <- c.bootstrapAggregatePublisher(ctx) }()
	t.Cleanup(func() {
		select {
		case <-lister.resume:
		default:
			close(lister.resume)
		}
	})
	<-lister.listed
	g.Expect(ras.Delete(ctx, "ra", metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(func() bool {
		_, err := lister.Get("ra")
		return apierrors.IsNotFound(err)
	}).Should(gomega.BeTrue())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	close(lister.resume)
	g.Expect(<-finished).To(gomega.Succeed())
	c.raLister = lister.RouteAdvertisementsLister
	g.Expect(queue.keys).To(gomega.Equal([]string{"ra"}))

	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	g.Expect(c.reconcile(ctx, queue.keys[0])).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "other")).To(gomega.Succeed())
	g.Expect(c.aggregate.store.snapshot(key).fragments).To(gomega.HaveLen(1))
	g.Expect(c.aggregate.store.snapshot(key).fragments[0].owner.name).To(gomega.Equal("other"))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
	nad := config.Default.ClusterDefaultNetworkNAD
	g.Eventually(func() string {
		current, err := c.nadLister.NetworkAttachmentDefinitions(nad.Namespace).Get(nad.Name)
		if err != nil {
			return err.Error()
		}
		return current.Annotations[types.OvnRouteAdvertisementsKey]
	}).Should(gomega.Equal(`["other"]`))
}
