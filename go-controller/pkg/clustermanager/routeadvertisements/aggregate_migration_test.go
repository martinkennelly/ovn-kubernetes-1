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
	ns := config.Kubernetes.OVNConfigNamespace
	_, err := c.kubeClient.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: migrationName},
		Data:       map[string]string{migrationPhaseKey: migrationDone, "group-" + key.group(): migrationLegacyGroup},
	}, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())

	ra := (&testRA{Name: "ra", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	_, err = ras.Create(ctx, ra, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() error { _, err := c.raLister.Get(ra.Name); return err }).Should(gomega.Succeed())
	g.Expect(c.reconcile(ctx, ra.Name)).To(gomega.Succeed())
	g.Expect(tt.generatedConfigs(ra.Name)).To(gomega.HaveLen(1))
	tt.expectRAStatus(true, false)
}

func (tt *frrReconcileTest) prepareFrozenMigration(revision *string) {
	tt.t.Helper()
	ctx, c, g := tt.t.Context(), tt.c, tt.g
	ns := config.Kubernetes.OVNConfigNamespace
	_, err := c.kubeClient.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: migrationName},
		Data:       map[string]string{migrationPhaseKey: migrationFrozen, "probeRA": "ra"},
	}, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionv1.ValidatingAdmissionPolicyBinding{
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
	frr := c.frrClient.(*frrfake.Clientset)
	frr.PrependReactor("create", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create := action.(clienttesting.CreateActionImpl)
		return len(create.GetCreateOptions().DryRun) != 0, create.GetObject(), nil
	})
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
