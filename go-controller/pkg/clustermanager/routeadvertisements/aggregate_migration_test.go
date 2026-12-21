// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"encoding/json"
	"errors"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
)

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

func TestReadFRRNodeStatusRevisionFallback(t *testing.T) {
	g := gomega.NewWithT(t)
	response := func(body string) *restfake.RESTClient {
		return &restfake.RESTClient{
			GroupVersion:         frrtypes.GroupVersion,
			NegotiatedSerializer: frrscheme.Codecs.WithoutConversion(),
			Client: restfake.CreateHTTPClient(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		}
	}
	c := &Controller{frrClient: migrationFRRClient{
		Interface: frrfake.NewSimpleClientset(),
		status: response(`{"metadata":{"annotations":{"frrk8s.metallb.io/last-conversion-revision":"conversion",` +
			`"frrk8s.metallb.io/last-reload-revision":"reload"}},` +
			`"status":{"lastConversionResult":"success","lastReloadResult":"success"}}`),
	}}

	status, err := c.readFRRNodeStatus(t.Context(), "node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(status.LastConversionRevision).To(gomega.Equal("conversion"))
	g.Expect(status.LastReloadRevision).To(gomega.Equal("reload"))

	c.frrClient = migrationFRRClient{
		Interface: frrfake.NewSimpleClientset(),
		status: response(`{"metadata":{"annotations":{"frrk8s.metallb.io/last-conversion-revision":"stale",` +
			`"frrk8s.metallb.io/last-reload-revision":"stale"}},` +
			`"status":{"lastConversionResult":"success","lastConversionRevision":"status",` +
			`"lastReloadResult":"success","lastReloadRevision":"status"}}`),
	}
	status, err = c.readFRRNodeStatus(t.Context(), "node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(status.LastConversionRevision).To(gomega.Equal("status"))
	g.Expect(status.LastReloadRevision).To(gomega.Equal("status"))
}

func TestAggregateMigrationStartIgnoresForbiddenState(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableFRRConfigurationAggregation = false
	tt.c.aggregate = nil
	tt.c.kubeClient.(*kubefake.Clientset).PrependReactor("get", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get := action.(clienttesting.GetAction)
		if get.GetName() != migrationName {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), get.GetName(), errors.New("ConfigMap access denied"))
	})

	g.Expect(tt.c.Start()).To(gomega.Succeed())
	defer tt.c.Stop()
	g.Expect(tt.c.aggregate).To(gomega.BeNil())
}

func TestAggregateMigrationRemembersAnEmptyLegacyGroup(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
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
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.MatchError(gomega.ContainSubstring("no FRRConfigurations selected")))
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.MatchError(errAggregateInProgress))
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
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.reconcileAggregate(ctx, key.String())).To(gomega.Succeed())
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	tt.expectRAStatus(true, false)
	after, err := c.readAggregateShards(ctx, key)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(after[0].Spec.BGP.Routers[0].Prefixes).To(gomega.Equal([]string{"1.1.9.0/24"}))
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
			status := frrInputStatus{"success", *revision, "success", *revision}
			body, err := json.Marshal(map[string]frrInputStatus{"status": status})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, err
		}),
	}}
}
