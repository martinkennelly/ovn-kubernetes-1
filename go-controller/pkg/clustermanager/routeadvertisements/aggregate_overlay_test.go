// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"sync"
	"testing"

	"github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type overlayTestNodeManager struct {
	networkmanager.FakeControllerManager
	defaultNetwork *overlayTestNodeController
}

func (m overlayTestNodeManager) GetDefaultNetworkController() networkmanager.ReconcilableNetworkController {
	return m.defaultNetwork
}

type overlayTestNodeController struct {
	*networkmanager.FakeNetworkController
	mu   sync.Mutex
	vrfs map[string][]string
}

func (c *overlayTestNodeController) Reconcile(_ context.Context, info util.NetInfo) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vrfs = info.GetPodNetworkAdvertisedVRFs()
	return nil
}

func (c *overlayTestNodeController) GetPodNetworkAdvertisedVRFs() map[string][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vrfs
}

func TestAggregatePublisherKeepsOverlayReadinessOwnerScoped(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = ""
	tt.useTypedPeeringTemplate()
	ctx, c := t.Context(), tt.c

	ras := c.raClient.K8sV1().RouteAdvertisements()
	ra, err := ras.Get(ctx, "ra", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	ra.UID, ra.Generation = "overlay-ra", 1
	_, err = ras.Update(ctx, ra, metav1.UpdateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() bool {
		current, err := c.raLister.Get(ra.Name)
		return err == nil && current.UID == ra.UID
	}).Should(gomega.BeTrue())

	c.aggregate = c.newAggregateController()
	g.Expect(c.bootstrapAggregatePublisher(ctx)).To(gomega.Succeed())
	g.Expect(c.aggregate.store.keys()).To(gomega.BeEmpty())
	g.Expect(c.reconcile(ctx, ra.Name)).To(gomega.Succeed())
	output := tt.generatedConfigs(ra.Name)
	g.Expect(output).To(gomega.HaveLen(1))
	g.Expect(util.RouteAdvertisementsConfigurationExportsPrefix(output["ra/frrConfig/node"], "", "1.1.0.0/24")).To(gomega.BeTrue())

	other := (&testRA{Name: "other", AdvertisePods: true, SelectsDefault: true}).RouteAdvertisements()
	generated := c.generateFRRConfigurations(ctx, other)
	g.Expect(generated.failureError()).To(gomega.Succeed())
	_, err = c.updateFRRConfigurations(ctx, other.Name, &generated)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	otherOutput := tt.generatedConfigs(other.Name)
	g.Expect(otherOutput).To(gomega.HaveLen(1))
	g.Expect(util.RouteAdvertisementsConfigurationExportsPrefix(otherOutput["other/frrConfig/node"], "", "1.1.0.0/24")).To(gomega.BeTrue())

	cluster := tt.fakeClientset
	nodeClients := &util.OVNNodeClientset{
		KubeClient: cluster.KubeClient, NetworkAttchDefClient: cluster.NetworkAttchDefClient,
		EgressIPClient: cluster.EgressIPClient, EgressServiceClient: cluster.EgressServiceClient,
		AdminPolicyRouteClient: cluster.AdminPolicyRouteClient, UserDefinedNetworkClient: cluster.UserDefinedNetworkClient,
		UplinkClient: cluster.UplinkClient, VTEPClient: cluster.VTEPClient,
		RouteAdvertisementsClient: cluster.RouteAdvertisementsClient, FRRClient: cluster.FRRClient,
	}
	wf, err := factory.NewNodeWatchFactory(nodeClients, "node")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(wf.Shutdown)
	node := &overlayTestNodeController{FakeNetworkController: &networkmanager.FakeNetworkController{NetInfo: &util.DefaultNetInfo{}}}
	nm, err := networkmanager.NewForNode("node", &overlayTestNodeManager{defaultNetwork: node}, wf)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(wf.Start()).To(gomega.Succeed())
	g.Expect(nm.Start()).To(gomega.Succeed())
	t.Cleanup(nm.Stop)

	nad := config.Default.ClusterDefaultNetworkNAD
	current, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nad.Namespace).Get(ctx, nad.Name, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, intents, err := parseNADAdvertisements(current.Annotations)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(intents).To(gomega.HaveKeyWithValue(ra.Name, *util.NewRouteAdvertisementsIntent(ra)))
	g.Expect(intents).NotTo(gomega.HaveKey(other.Name))
	g.Eventually(node.GetPodNetworkAdvertisedVRFs).Should(gomega.Equal(map[string][]string{"node": {types.DefaultNetworkName}}))

	frr := c.frrClient.ApiV1beta1().FRRConfigurations(output["ra/frrConfig/node"].Namespace)
	g.Expect(frr.Delete(ctx, output["ra/frrConfig/node"].Name, metav1.DeleteOptions{})).To(gomega.Succeed())
	g.Eventually(node.GetPodNetworkAdvertisedVRFs).Should(gomega.BeEmpty())
}
