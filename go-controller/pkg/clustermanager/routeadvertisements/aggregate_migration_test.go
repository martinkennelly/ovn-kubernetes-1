// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	frrclient "github.com/metallb/frr-k8s/pkg/client/clientset/versioned"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	frrscheme "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/scheme"
	frrapi "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/typed/api/v1beta1"
	"github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestMatchingFRRRevisionSkipsManagedTemplate(t *testing.T) {
	g := gomega.NewWithT(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node", Labels: map[string]string{corev1.LabelHostname: "node"},
	}}
	template := &frrtypes.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "frr-k8s-system", Name: types.ManagedBGPConfigurationName,
			UID: "template", Generation: 1,
		},
		Spec: frrtypes.FRRConfigurationSpec{NodeSelector: metav1.LabelSelector{
			MatchLabels: map[string]string{types.ManagedBGPTemplateLabel: "true"},
		}},
	}
	shard := &frrtypes.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "frr-k8s-system", Name: "aggregate",
			UID: "shard", Generation: 1,
			Labels: map[string]string{aggregateLabel: "true"},
		},
		Spec: frrtypes.FRRConfigurationSpec{NodeSelector: metav1.LabelSelector{}},
	}
	withTemplate, err := matchingFRRRevision(node, []*frrtypes.FRRConfiguration{template, shard})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	withoutTemplate, err := matchingFRRRevision(node, []*frrtypes.FRRConfiguration{shard})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(withTemplate).To(gomega.Equal(withoutTemplate),
		"the no-match managed template must not contribute to the FRR input revision")
}

type migrationFRRClient struct {
	frrclient.Interface
	status rest.Interface
}

func (c migrationFRRClient) ApiV1beta1() frrapi.ApiV1beta1Interface {
	return migrationFRRAPI{c.Interface.ApiV1beta1(), c.status}
}

type migrationFRRAPI struct {
	frrapi.ApiV1beta1Interface
	status rest.Interface
}

func (api migrationFRRAPI) RESTClient() rest.Interface { return api.status }

func TestAggregateMigrationResumesWithFreshReloads(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	ctx, c := t.Context(), tt.c
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs("ra")).To(gomega.HaveLen(1))

	var revision string
	tt.prepareFrozenMigration(&revision)
	node, err := c.nodeLister.Get("node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	restart := func() error {
		c.aggregate = c.newAggregateController()
		return c.bootstrapAggregatePublisher(ctx)
	}
	acknowledge := func() {
		configs, err := c.listFRRConfigurations(ctx)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		revision, err = matchingFRRRevision(node, configs)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(revision).NotTo(gomega.BeEmpty())
	}

	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("awaiting the published aggregate revision")))
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("waiting for FRR to reload the current inputs")))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.HaveLen(1))
	acknowledge()
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("awaiting FRR reload after legacy cleanup")))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("waiting for FRR to reload the current inputs")))
	acknowledge()
	g.Expect(restart()).To(gomega.Succeed())
	state, err := c.migrationState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(state.Data[migrationPhaseKey]).To(gomega.Equal(migrationDone))
	_, err = c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, migrationName, metav1.GetOptions{})
	g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue())
}

func TestReloadAcknowledgedRevisionFallback(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	ctx, c := t.Context(), tt.c
	node, err := c.nodeLister.Get("node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	configs := []*frrtypes.FRRConfiguration{{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "frrNamespace",
			Name:       "aggregate",
			UID:        "aggregate-uid",
			Generation: 1,
			Labels:     map[string]string{aggregateLabel: "true"},
		},
		Spec: frrtypes.FRRConfigurationSpec{NodeSelector: metav1.LabelSelector{}},
	}}
	want, err := matchingFRRRevision(node, configs)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(want).NotTo(gomega.BeEmpty())

	success := func(conversionRevision, reloadRevision string) frrInputStatus {
		return frrInputStatus{
			LastConversionResult:   "success",
			LastConversionRevision: conversionRevision,
			LastReloadResult:       "success",
			LastReloadRevision:     reloadRevision,
		}
	}
	bothAnnotations := func(revision string) map[string]string {
		return map[string]string{
			conversionRevisionAnnotation: revision,
			reloadRevisionAnnotation:     revision,
		}
	}
	tests := []struct {
		name        string
		status      frrInputStatus
		annotations map[string]string
		configs     []*frrtypes.FRRConfiguration
		want        bool
	}{
		{
			name:    "status only success",
			status:  success(want, want),
			configs: configs,
			want:    true,
		},
		{
			name:        "pruned status with both annotations",
			status:      success("", ""),
			annotations: bothAnnotations(want),
			configs:     configs,
			want:        true,
		},
		{
			name:        "conversion revision falls back independently",
			status:      success("", want),
			annotations: map[string]string{conversionRevisionAnnotation: want},
			configs:     configs,
			want:        true,
		},
		{
			name:        "reload revision falls back independently",
			status:      success(want, ""),
			annotations: map[string]string{reloadRevisionAnnotation: want},
			configs:     configs,
			want:        true,
		},
		{
			name:        "stale annotations do not override valid status",
			status:      success(want, want),
			annotations: bothAnnotations("stale"),
			configs:     configs,
			want:        true,
		},
		{
			name:        "matching annotation does not override wrong non-empty status",
			status:      success("wrong", want),
			annotations: bothAnnotations(want),
			configs:     configs,
			want:        false,
		},
		{
			name:    "missing annotations fail closed",
			status:  success("", ""),
			configs: configs,
			want:    false,
		},
		{
			name:        "partial annotations fail closed",
			status:      success("", ""),
			annotations: map[string]string{conversionRevisionAnnotation: want},
			configs:     configs,
			want:        false,
		},
		{
			name: "non-success conversion result fails closed",
			status: frrInputStatus{
				LastConversionResult: "failed",
				LastReloadResult:     "success",
			},
			annotations: bothAnnotations(want),
			configs:     configs,
			want:        false,
		},
		{
			name: "non-success reload result fails closed",
			status: frrInputStatus{
				LastConversionResult: "success",
				LastReloadResult:     "failed",
			},
			annotations: bothAnnotations(want),
			configs:     configs,
			want:        false,
		},
		{
			name: "annotation updated before status result fails closed",
			status: frrInputStatus{
				LastReloadResult:   "success",
				LastReloadRevision: want,
			},
			annotations: bothAnnotations(want),
			configs:     configs,
			want:        false,
		},
		{
			name:        "empty want fails closed even with matching empty revisions",
			status:      success("", ""),
			annotations: bothAnnotations(""),
			configs:     nil,
			want:        false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			tt.serveFRRNodeState(tc.status, tc.annotations)
			got, err := c.reloadAcknowledged(ctx, "node", tc.configs)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(got).To(gomega.Equal(tc.want))
		})
	}
}

func TestReadFRRNodeStatusDoesNotConsumeRevisionAnnotations(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	// Emulate a status/annotation update gap: the annotation is current while
	// the status result and revision are still empty. Failure observation must
	// not treat the annotation as an authoritative failed conversion.
	tt.serveFRRNodeState(frrInputStatus{}, map[string]string{
		conversionRevisionAnnotation: "current-revision",
		reloadRevisionAnnotation:     "current-revision",
	})
	status, err := tt.c.readFRRNodeStatus(t.Context(), "node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(status.LastConversionRevision).To(gomega.BeEmpty())
	g.Expect(status.LastReloadRevision).To(gomega.BeEmpty())
	g.Expect(status.failure("current-revision")).To(gomega.BeEmpty())
}

func TestAggregateMigrationResumesWithPrunedRevisionStatus(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	ctx, c := t.Context(), tt.c
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs("ra")).To(gomega.HaveLen(1))

	var revision string
	tt.prepareFrozenMigrationWithPrunedRevisions(&revision)
	node, err := c.nodeLister.Get("node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	restart := func() error {
		c.aggregate = c.newAggregateController()
		return c.bootstrapAggregatePublisher(ctx)
	}
	acknowledge := func() {
		configs, err := c.listFRRConfigurations(ctx)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		revision, err = matchingFRRRevision(node, configs)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(revision).NotTo(gomega.BeEmpty())
	}

	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("awaiting the published aggregate revision")))
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("waiting for FRR to reload the current inputs")))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.HaveLen(1))
	acknowledge()
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("awaiting FRR reload after legacy cleanup")))
	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("waiting for FRR to reload the current inputs")))
	acknowledge()
	g.Expect(restart()).To(gomega.Succeed())
	state, err := c.migrationState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(state.Data[migrationPhaseKey]).To(gomega.Equal(migrationDone))
	_, err = c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, migrationName, metav1.GetOptions{})
	g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue())
}

func TestAggregateMigrationRemembersAnEmptyLegacyGroup(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	ctx, c := t.Context(), tt.c
	ras := tt.fakeClientset.RouteAdvertisementsClient.K8sV1().RouteAdvertisements()
	g.Expect(ras.Delete(ctx, "ra", metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(func() bool {
		_, err := c.raLister.Get("ra")
		return apierrors.IsNotFound(err)
	}).Should(gomega.BeTrue())

	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	tt.setMigrationState(map[string]string{migrationPhaseKey: migrationDone, "group-" + key.group(): migrationLegacyGroup})
	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())

	ra := (&testRA{Name: "ra", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	_, err := ras.Create(ctx, ra, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(ra.Name); return err }).Should(gomega.Succeed())
	g.Expect(c.reconcile(ctx, ra.Name)).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs(ra.Name)).To(gomega.HaveLen(1))
	tt.expectRAStatus(true, false)
}

func TestAggregateMigrationRestartsWithASeparateLegacyOwner(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	tt.setMigrationState(map[string]string{migrationPhaseKey: migrationDone})
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())

	legacy := (&testRA{Name: "legacy", AdvertisePods: true, AdvertiseEgressIPs: true, SelectsDefault: true}).RouteAdvertisements()
	_, err := tt.fakeClientset.RouteAdvertisementsClient.K8sV1().RouteAdvertisements().Create(ctx, legacy, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(legacy.Name); return err }).Should(gomega.Succeed())
	g.Expect(c.reconcile(ctx, legacy.Name)).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs(legacy.Name)).To(gomega.HaveLen(1))

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	shards, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards).To(gomega.HaveLen(1))
	g.Expect(tt.generatedConfigs(legacy.Name)).To(gomega.HaveLen(1))
}

func TestAggregateRestartRetainsRoutesUntilInputsReturn(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	before, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(before).To(gomega.HaveLen(1))

	templates := c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace)
	template, err := templates.Get(ctx, key.template, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(templates.Delete(ctx, key.template, metav1.DeleteOptions{})).To(gomega.Succeed())
	tt.waitForFRRCache()
	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.aggregate.store.groupHold(key)).To(gomega.MatchError(gomega.ContainSubstring("no FRRConfigurations selected")))
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	tt.expectRAStatus(false, true)
	whileMissing, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(whileMissing).To(gomega.Equal(before))

	ras := c.raClient.K8sV1().RouteAdvertisements()
	g.Expect(ras.Delete(ctx, "ra", metav1.DeleteOptions{})).To(gomega.Succeed())
	recreated := (&testRA{Name: "ra", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	recreated.UID = "recreated"
	_, err = ras.Create(ctx, recreated, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() bool {
		cached, err := c.raLister.Get("ra")
		return err == nil && cached.UID == recreated.UID
	}).Should(gomega.BeTrue())
	template.ResourceVersion = ""
	_, err = templates.Create(ctx, template, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	tt.waitForFRRCache()
	tt.updateNodeSubnets("node", `{"default":"1.1.9.0/24"}`)
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(c.aggregate.store.groupHold(key)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	tt.expectRAStatus(true, false)
	after, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(after[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.9.0/24"}))
}

func TestAggregateRestartWithPendingLegacyRA(t *testing.T) {
	for _, acceptedBase := range []bool{false, true} {
		name := "tracked shards"
		if acceptedBase {
			name = "accepted-base shards"
		}
		t.Run(name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			tt := newFRRReconcileTest(t, g, "eth0")
			config.OVNKubernetesFeature.EnableEVPN = false
			config.Default.Transport = types.NetworkTransportNoOverlay
			tt.useTypedPeeringTemplate()
			tt.allowFRRDryRunWrites()
			ctx, c := t.Context(), tt.c
			key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}
			c.aggregate = c.newAggregateController()
			g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())

			before, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(before).To(gomega.HaveLen(1))
			if acceptedBase {
				for _, shard := range before {
					delete(shard.Annotations, aggregateOwnersKey)
					_, err = c.frrClient.ApiV1beta1().FRRConfigurations(key.namespace).Update(ctx, shard, metav1.UpdateOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())
				}
			}

			pending := (&testRA{Name: "pending", SelectsDefault: true, AdvertiseEgressIPs: true,
				NodeSelector: map[string]string{"unmatched": "true"}}).RouteAdvertisements()
			pending.Generation = 1
			ras := c.raClient.K8sV1().RouteAdvertisements()
			_, err = ras.Create(ctx, pending, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Eventually(func() error { _, err := c.raLister.Get(pending.Name); return err }).Should(gomega.Succeed())

			c.aggregate = c.newAggregateController()
			g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
			g.Expect(c.reconcile(ctx, pending.Name)).To(gomega.Succeed())
			current, err := ras.Get(ctx, pending.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			condition := meta.FindStatusCondition(current.Status.Conditions, conditionTypeAccepted)
			g.Expect(condition).NotTo(gomega.BeNil())
			g.Expect(condition.Reason).To(gomega.Equal("ConfigurationPending"))
			g.Expect(condition.Message).To(gomega.ContainSubstring("no nodes selected"))

			tt.updateNodeSubnets("node", `{"default":"1.1.9.0/24"}`)
			g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
			g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
			shards, err := c.readAggregateShards(ctx, key)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.9.0/24"}))
			g.Expect(shards[0].Annotations[aggregateOwnersKey]).To(gomega.Equal("ra"))
			g.Expect(tt.generatedConfigs(pending.Name)).To(gomega.BeEmpty())
		})
	}
}

func TestAggregateRestartWithPendingPerOwnerOutput(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	config.Gateway.Mode = config.GatewayModeShared
	tt.useTypedPeeringTemplate()
	tt.setMigrationState(map[string]string{migrationPhaseKey: migrationDone})
	tt.allowFRRDryRunWrites()
	ctx, c := t.Context(), tt.c
	key := aggregateKey{namespace: "frrNamespace", template: "frrConfig", node: "node"}

	nm := &networkmanager.FakeNetworkManager{PrimaryNetworks: map[string]util.NetInfo{}}
	c.nm = nm
	network := util.GenerateCUDNNetworkName("blue")
	tt.addNetwork(nm, &testNAD{Name: "blue", Namespace: "blue", Network: network,
		Topology: types.Layer3Topology, Subnet: "1.3.0.0/16/24", Labels: map[string]string{"color": "blue"}})
	tt.updateNodeSubnets("node", fmt.Sprintf(`{"default":"1.1.0.0/24",%q:"1.3.0.0/24"}`, network))

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())

	overlay := (&testRA{Name: "overlay", AdvertisePods: true, NetworkSelector: map[string]string{"color": "blue"}}).RouteAdvertisements()
	ras := c.raClient.K8sV1().RouteAdvertisements()
	_, err := ras.Create(ctx, overlay, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(overlay.Name); return err }).Should(gomega.Succeed())
	g.Expect(c.reconcile(ctx, overlay.Name)).To(gomega.Succeed())
	oldOutput := tt.generatedConfigs(overlay.Name)
	g.Expect(oldOutput).To(gomega.HaveLen(1))
	g.Expect(oldOutput["overlay/frrConfig/node"]).NotTo(gomega.BeNil())
	tt.waitForFRRCache()

	nads := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("blue")
	g.Expect(nads.Delete(ctx, "blue", metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(func() bool {
		_, err := c.nadLister.NetworkAttachmentDefinitions("blue").Get("blue")
		return apierrors.IsNotFound(err)
	}).Should(gomega.BeTrue())

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs(overlay.Name)).To(gomega.Equal(oldOutput))

	tt.updateNodeSubnets("node", `{"default":"1.1.9.0/24"}`)
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	tt.expectRAStatus(true, false)
	shards, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(shards[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.9.0/24"}))

	g.Expect(c.reconcile(ctx, overlay.Name)).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs(overlay.Name)).To(gomega.BeEmpty())
	current, err := ras.Get(ctx, overlay.Name, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	condition := meta.FindStatusCondition(current.Status.Conditions, conditionTypeAccepted)
	g.Expect(condition).NotTo(gomega.BeNil())
	g.Expect(condition.Reason).To(gomega.Equal("ConfigurationPending"))
	g.Expect(condition.Message).To(gomega.ContainSubstring("no networks selected"))
}

func (tt *frrReconcileTest) setMigrationState(data map[string]string) {
	tt.t.Helper()
	ns := config.Kubernetes.OVNConfigNamespace
	_, err := tt.c.kubeClient.CoreV1().ConfigMaps(ns).Create(tt.t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: migrationName},
		Data:       data,
	}, metav1.CreateOptions{})
	tt.g.Expect(err).NotTo(gomega.HaveOccurred())
}

func (tt *frrReconcileTest) allowFRRDryRunWrites() {
	tt.t.Helper()
	client := tt.c.frrClient.(*frrfake.Clientset)
	client.PrependReactor("create", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create := action.(clienttesting.CreateActionImpl)
		return len(create.GetCreateOptions().DryRun) != 0, create.GetObject(), nil
	})
	client.PrependReactor("update", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateActionImpl)
		return len(update.GetUpdateOptions().DryRun) != 0, update.GetObject(), nil
	})
}

func (tt *frrReconcileTest) prepareFrozenMigration(revision *string) {
	tt.prepareFrozenMigrationWithRevisionSource(revision, false)
}

func (tt *frrReconcileTest) prepareFrozenMigrationWithPrunedRevisions(revision *string) {
	tt.prepareFrozenMigrationWithRevisionSource(revision, true)
}

func (tt *frrReconcileTest) prepareFrozenMigrationWithRevisionSource(revision *string, pruned bool) {
	tt.t.Helper()
	ctx, c, g := tt.t.Context(), tt.c, tt.g
	ns := config.Kubernetes.OVNConfigNamespace
	tt.setMigrationState(map[string]string{migrationPhaseKey: migrationFrozen, "probeRA": "ra"})
	_, err := c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: migrationName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: migrationName, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
			ParamRef: &admissionv1.ParamRef{Name: migrationName, Namespace: ns, ParameterNotFoundAction: ptr.To(admissionv1.DenyAction)},
		},
	}, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	denyDryRun := func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateActionImpl)
		if len(update.GetUpdateOptions().DryRun) == 0 {
			return false, nil, nil
		}
		obj := update.GetObject().(metav1.Object)
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), obj.GetName(), errors.New(migrationDenied))
	}
	tt.allowFRRDryRunWrites()
	frr := c.frrClient.(*frrfake.Clientset)
	frr.PrependReactor("update", "frrconfigurations", denyDryRun)
	tt.fakeClientset.RouteAdvertisementsClient.(Fake).PrependReactor("update", "routeadvertisements", denyDryRun)
	c.frrClient = migrationFRRClient{frr, &restfake.RESTClient{
		GroupVersion: frrtypes.GroupVersion, NegotiatedSerializer: frrscheme.Codecs.WithoutConversion(),
		Client: restfake.CreateHTTPClient(func(_ *http.Request) (*http.Response, error) {
			status := frrInputStatus{
				LastConversionResult: "success",
				LastReloadResult:     "success",
			}
			// Status-populated responses carry stale annotations to prove
			// status precedence. Pruned responses emulate an old CRD that
			// only publishes the revision digests as annotations.
			annotations := map[string]string{
				conversionRevisionAnnotation: "stale-conversion-revision",
				reloadRevisionAnnotation:     "stale-reload-revision",
			}
			if pruned {
				annotations[conversionRevisionAnnotation] = *revision
				annotations[reloadRevisionAnnotation] = *revision
			} else {
				status.LastConversionRevision = *revision
				status.LastReloadRevision = *revision
			}
			body, err := json.Marshal(map[string]interface{}{
				"metadata": map[string]interface{}{"annotations": annotations},
				"status":   status,
			})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, err
		}),
	}}
}

func (tt *frrReconcileTest) serveFRRNodeState(status frrInputStatus, annotations map[string]string) {
	tt.t.Helper()
	tt.c.frrClient = migrationFRRClient{tt.fakeClientset.FRRClient, &restfake.RESTClient{
		GroupVersion: frrtypes.GroupVersion, NegotiatedSerializer: frrscheme.Codecs.WithoutConversion(),
		Client: restfake.CreateHTTPClient(func(_ *http.Request) (*http.Response, error) {
			body, err := json.Marshal(map[string]interface{}{
				"metadata": map[string]interface{}{"annotations": annotations},
				"status":   status,
			})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, err
		}),
	}}
}
