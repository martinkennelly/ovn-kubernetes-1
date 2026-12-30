// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	frrclient "github.com/metallb/frr-k8s/pkg/client/clientset/versioned"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	frrapi "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/typed/api/v1beta1"
	"github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

// deleteInterceptor observes deletes before the fake clientset's global lock,
// which would otherwise serialize the controller's concurrent requests.
type deleteInterceptor struct {
	mu                sync.Mutex
	inFlight          int
	maxInFlight       int
	deleted           []string
	preconditionsOK   bool
	wantPreconditions map[string]metav1.Preconditions
	delay             time.Duration
	intercept         func(name string) error
}

func (d *deleteInterceptor) enter(name string, options metav1.DeleteOptions) error {
	d.mu.Lock()
	d.inFlight++
	d.maxInFlight = max(d.maxInFlight, d.inFlight)
	d.mu.Unlock()

	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	if d.wantPreconditions != nil {
		want := d.wantPreconditions[name]
		if options.Preconditions == nil || options.Preconditions.UID == nil || options.Preconditions.ResourceVersion == nil ||
			*options.Preconditions.UID != *want.UID || *options.Preconditions.ResourceVersion != *want.ResourceVersion {
			d.mu.Lock()
			d.preconditionsOK = false
			d.mu.Unlock()
		}
	}

	d.mu.Lock()
	d.deleted = append(d.deleted, name)
	d.inFlight--
	d.mu.Unlock()
	if d.intercept != nil {
		return d.intercept(name)
	}
	return nil
}

type trackedFRRClient struct {
	frrclient.Interface
	interceptor *deleteInterceptor
}

func (c trackedFRRClient) ApiV1beta1() frrapi.ApiV1beta1Interface {
	return trackedFRRAPI{ApiV1beta1Interface: c.Interface.ApiV1beta1(), interceptor: c.interceptor}
}

type trackedFRRAPI struct {
	frrapi.ApiV1beta1Interface
	interceptor *deleteInterceptor
}

func (api trackedFRRAPI) FRRConfigurations(namespace string) frrapi.FRRConfigurationInterface {
	return trackedFRRConfigurations{
		FRRConfigurationInterface: api.ApiV1beta1Interface.FRRConfigurations(namespace),
		interceptor:               api.interceptor,
	}
}

type trackedFRRConfigurations struct {
	frrapi.FRRConfigurationInterface
	interceptor *deleteInterceptor
}

func (c trackedFRRConfigurations) Delete(ctx context.Context, name string, options metav1.DeleteOptions) error {
	if err := c.interceptor.enter(name, options); err != nil {
		return err
	}
	return c.FRRConfigurationInterface.Delete(ctx, name, options)
}

func createLegacyFRRConfigurations(t *testing.T, c *Controller, g *gomega.WithT, count int, prefix string) []*frrtypes.FRRConfiguration {
	t.Helper()
	configs := make([]*frrtypes.FRRConfiguration, 0, count)
	for i := 0; i < count; i++ {
		cfg := &frrtypes.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "frrNamespace",
				Name:            fmt.Sprintf("%s-%02d", prefix, i),
				UID:             k8stypes.UID(fmt.Sprintf("%s-uid-%02d", prefix, i)),
				ResourceVersion: fmt.Sprintf("%d", i+1),
				Labels:          map[string]string{types.OvnRouteAdvertisementsKey: "ra"},
			},
		}
		created, err := c.frrClient.ApiV1beta1().FRRConfigurations(cfg.Namespace).Create(t.Context(), cfg, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		configs = append(configs, created)
	}
	return configs
}

func TestWithdrawLegacyAggregateInputsBoundedParallelism(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	ctx, c := t.Context(), tt.c
	configs := createLegacyFRRConfigurations(t, c, g, 24, "ovnk-generated-legacy")
	wantPreconditions := make(map[string]metav1.Preconditions, len(configs))
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		wantPreconditions[cfg.Name] = metav1.Preconditions{UID: ptr.To(cfg.UID), ResourceVersion: ptr.To(cfg.ResourceVersion)}
		names = append(names, cfg.Name)
	}

	interceptor := &deleteInterceptor{
		preconditionsOK:   true,
		wantPreconditions: wantPreconditions,
		delay:             20 * time.Millisecond,
	}
	c.frrClient = trackedFRRClient{Interface: c.frrClient, interceptor: interceptor}

	g.Expect(c.withdrawLegacyAggregateInputs(ctx, configs, c.aggregateInputs.Load())).To(gomega.Succeed())
	interceptor.mu.Lock()
	defer interceptor.mu.Unlock()
	g.Expect(interceptor.maxInFlight).To(gomega.BeNumerically(">", 1))
	g.Expect(interceptor.maxInFlight).To(gomega.BeNumerically("<=", legacyDeleteWorkers))
	g.Expect(interceptor.preconditionsOK).To(gomega.BeTrue())
	g.Expect(interceptor.deleted).To(gomega.ConsistOf(names))
}

func TestWithdrawLegacyAggregateInputsInjectedErrors(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	ctx, c := t.Context(), tt.c
	configs := createLegacyFRRConfigurations(t, c, g, 12, "ovnk-generated-legacy")
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		names = append(names, cfg.Name)
	}
	failName := configs[3].Name
	notFoundName := configs[5].Name

	interceptor := &deleteInterceptor{
		preconditionsOK: true,
		intercept: func(name string) error {
			switch name {
			case failName:
				return errors.New("injected delete failure")
			case notFoundName:
				return apierrors.NewNotFound(frrtypes.GroupVersion.WithResource("frrconfigurations").GroupResource(), name)
			}
			return nil
		},
	}
	c.frrClient = trackedFRRClient{Interface: c.frrClient, interceptor: interceptor}

	err := c.withdrawLegacyAggregateInputs(ctx, configs, c.aggregateInputs.Load())
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("injected delete failure"))
	g.Expect(err.Error()).To(gomega.ContainSubstring(failName))
	g.Expect(err.Error()).NotTo(gomega.ContainSubstring(notFoundName))
	interceptor.mu.Lock()
	defer interceptor.mu.Unlock()
	g.Expect(interceptor.deleted).To(gomega.ConsistOf(names))
}

func TestAggregateMigrationRetriesFailedLegacyDelete(t *testing.T) {
	g := gomega.NewWithT(t)
	tt := newFRRReconcileTest(t, g, "eth0")
	config.OVNKubernetesFeature.EnableEVPN = false
	config.Default.Transport = types.NetworkTransportNoOverlay
	tt.useTypedPeeringTemplate()
	ctx, c := t.Context(), tt.c
	g.Expect(c.reconcile(ctx, "ra")).To(gomega.Succeed())
	generated := tt.generatedConfigs("ra")
	g.Expect(generated).To(gomega.HaveLen(1))
	var template *frrtypes.FRRConfiguration
	for _, cfg := range generated {
		template = cfg
	}
	g.Expect(template).NotTo(gomega.BeNil())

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
	acknowledge()

	// Give the group many legacy objects so retirement exercises the bounded
	// worker pool and a single failed delete cannot advance the group.
	const copies = 12
	legacyNames := make([]string, 0, copies+1)
	legacyNames = append(legacyNames, template.Name)
	for i := 0; i < copies; i++ {
		cfg := template.DeepCopy()
		cfg.Name = fmt.Sprintf("ovnk-generated-legacy-%02d", i)
		cfg.GenerateName = ""
		cfg.ResourceVersion = ""
		cfg.UID = k8stypes.UID(fmt.Sprintf("legacy-copy-%02d", i))
		_, err := c.frrClient.ApiV1beta1().FRRConfigurations(cfg.Namespace).Create(ctx, cfg, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		legacyNames = append(legacyNames, cfg.Name)
	}
	acknowledge()

	target := fmt.Sprintf("ovnk-generated-legacy-%02d", 3)
	var failDelete atomic.Bool
	failDelete.Store(true)
	var mu sync.Mutex
	var attempted []string
	tt.fakeClientset.FRRClient.(*frrfake.Clientset).PrependReactor("delete", "frrconfigurations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.DeleteAction).GetName()
		mu.Lock()
		attempted = append(attempted, name)
		mu.Unlock()
		if failDelete.Load() && name == target {
			return true, nil, errors.New("injected delete failure")
		}
		return false, nil, nil
	})

	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("injected delete failure")))
	state, err := c.migrationState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	key := aggregateKey{namespace: template.Namespace, template: "frrConfig", node: "node"}
	g.Expect(state.Data[migrationGroupPrefix+key.group()]).To(gomega.Equal(migrationRetiring))
	g.Expect(state.Data[migrationPhaseKey]).To(gomega.Equal(migrationFrozen))
	mu.Lock()
	attemptedCopy := append([]string(nil), attempted...)
	mu.Unlock()
	g.Expect(attemptedCopy).To(gomega.ConsistOf(legacyNames))

	// Once the failed object is retried successfully, the group waits for the
	// post-cleanup FRR acknowledgement before reaching migrationDone.
	acknowledge()
	failDelete.Store(false)
	g.Expect(restart()).To(gomega.MatchError(gomega.ContainSubstring("awaiting FRR reload after legacy cleanup")))
	acknowledge()
	g.Expect(restart()).To(gomega.Succeed())
	state, err = c.migrationState(ctx)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(state.Data[migrationPhaseKey]).To(gomega.Equal(migrationDone))
}
