// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"testing"

	nadtypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestNADCleanupFindsDuplicateReferencesAndIntentOnlyOwners(t *testing.T) {
	for _, refs := range []string{`["B","B"]`, `["B"]`} {
		t.Run(refs, func(t *testing.T) {
			g := gomega.NewWithT(t)
			tt := newFRRReconcileTest(t, g, "eth0")
			c, ctx := tt.c, t.Context()
			nadName := config.Default.ClusterDefaultNetworkNAD
			nads := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadName.Namespace)
			nad, err := nads.Get(ctx, nadName.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			nad.Annotations[types.OvnRouteAdvertisementsKey] = refs
			nad.Annotations[types.OvnRouteAdvertisementsIntentKey] = `{"B":{"targetVRF":"blue"}}`
			if refs == `["B"]` {
				nad.Annotations[types.OvnRouteAdvertisementsIntentKey] = `{"A":{"targetVRF":"red"},"B":{"targetVRF":"blue"}}`
			}
			_, err = nads.Update(ctx, nad, metav1.UpdateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())

			waitFor := func(refs, intents string) *nadtypes.NetworkAttachmentDefinition {
				t.Helper()
				var cached *nadtypes.NetworkAttachmentDefinition
				g.Eventually(func() bool {
					cached, err = c.nadLister.NetworkAttachmentDefinitions(nadName.Namespace).Get(nadName.Name)
					return err == nil && cached.Annotations[types.OvnRouteAdvertisementsKey] == refs &&
						cached.Annotations[types.OvnRouteAdvertisementsIntentKey] == intents
				}).Should(gomega.BeTrue())
				return cached
			}
			nad = waitFor(refs, nad.Annotations[types.OvnRouteAdvertisementsIntentKey])
			if refs == `["B","B"]` {
				updates, err := c.getNADUpdates("A", &util.RouteAdvertisementsIntent{TargetVRF: "red"}, []*nadtypes.NetworkAttachmentDefinition{nad})
				g.Expect(err).NotTo(gomega.HaveOccurred())
				_, err = c.applyNADUpdates(ctx, "A", updates)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				waitFor(`["A","B"]`, `{"A":{"targetVRF":"red"},"B":{"targetVRF":"blue"}}`)
			}

			g.Expect(c.reconcile(ctx, "A")).To(gomega.Succeed())
			waitFor(`["B"]`, `{"B":{"targetVRF":"blue"}}`)
		})
	}
}
