/*
Copyright 2026 Red Hat, Inc..

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/controller"
	"github.com/openshift/lightspeed-hub/internal/credential"
)

// Model the OLS writer using the same status protocol as the hub.
func reportControllerAvailable(ctx context.Context, c client.Client, hc *hubv1alpha1.HubConfig) error {
	base := hc.DeepCopy()
	if !meta.SetStatusCondition(&hc.Status.Conditions, metav1.Condition{Type: hubv1alpha1.ConditionControllerAvailable, Status: metav1.ConditionTrue, Reason: "Available", Message: "Deployment available", ObservedGeneration: hc.Generation}) {
		return nil
	}
	return c.Status().Patch(ctx, hc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func discoveryScheme() *runtime.Scheme {
	s := newTestScheme()
	engine := schema.GroupVersion{Group: "multicluster.openshift.io", Version: "v1"}
	s.AddKnownTypeWithName(engine.WithKind("MultiClusterEngine"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(engine.WithKind("MultiClusterEngineList"), &unstructured.UnstructuredList{})
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "cluster.open-cluster-management.io", Version: "v1", Kind: "ManagedClusterList"},
		&unstructured.UnstructuredList{},
	)
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "cluster.open-cluster-management.io", Version: "v1", Kind: "ManagedCluster"},
		&unstructured.Unstructured{},
	)
	// ManagedServiceAccount CRD for MSA creation/deletion tests
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "authentication.open-cluster-management.io", Version: "v1beta1", Kind: "ManagedServiceAccount"},
		&unstructured.Unstructured{},
	)
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "authentication.open-cluster-management.io", Version: "v1beta1", Kind: "ManagedServiceAccountList"},
		&unstructured.UnstructuredList{},
	)
	// ManifestWork CRD for RBAC push tests
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "work.open-cluster-management.io", Version: "v1", Kind: "ManifestWork"},
		&unstructured.Unstructured{},
	)
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "work.open-cluster-management.io", Version: "v1", Kind: "ManifestWorkList"},
		&unstructured.UnstructuredList{},
	)
	return s
}

func managedCluster(name, apiURL string, labels map[string]string) *unstructured.Unstructured {
	mc := &unstructured.Unstructured{}
	mc.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "cluster.open-cluster-management.io",
		Version: "v1",
		Kind:    "ManagedCluster",
	})
	mc.SetName(name)
	if labels != nil {
		mc.SetLabels(labels)
	}
	_ = unstructured.SetNestedSlice(mc.Object, []interface{}{
		map[string]interface{}{
			"url": apiURL,
		},
	}, "spec", "managedClusterClientConfigs")
	return mc
}

func mceHubConfigWithSelector(matchLabels map[string]string) *hubv1alpha1.HubConfig {
	hc := &hubv1alpha1.HubConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec:       hubv1alpha1.HubConfigSpec{},
	}
	if matchLabels != nil {
		hc.Spec.MCE = &hubv1alpha1.MCEConfig{
			Selector: &hubv1alpha1.MCESelector{
				MatchLabels: matchLabels,
			},
		}
	}
	return hc
}

func discoverySpoke(name, apiServer string) *hubv1alpha1.SpokeCluster {
	return &hubv1alpha1.SpokeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				credential.MCEManagedByLabel: credential.MCEManagedByValue,
			},
		},
		Spec: hubv1alpha1.SpokeClusterSpec{
			APIServer: apiServer,
		},
	}
}

var msaGVK = schema.GroupVersionKind{
	Group:   "authentication.open-cluster-management.io",
	Version: "v1beta1",
	Kind:    "ManagedServiceAccount",
}

// getMSA retrieves a ManagedServiceAccount by name/namespace using unstructured.
func getMSA(c client.Client, namespace, name string) (*unstructured.Unstructured, error) {
	msa := &unstructured.Unstructured{}
	msa.SetGroupVersionKind(msaGVK)
	err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, msa)
	return msa, err
}

var mwGVK = schema.GroupVersionKind{
	Group:   "work.open-cluster-management.io",
	Version: "v1",
	Kind:    "ManifestWork",
}

// existingMSA creates a ManagedServiceAccount fixture for tests that start
// with an existing MSA (e.g. deletion tests).
func existingMSA(namespace string) *unstructured.Unstructured {
	msa := &unstructured.Unstructured{}
	msa.SetGroupVersionKind(msaGVK)
	msa.SetName(credential.MSAName)
	msa.SetNamespace(namespace)
	msa.SetLabels(map[string]string{
		credential.MCEManagedByLabel: credential.MCEManagedByValue,
	})
	return msa
}

func newDiscoveryReconciler(hubClient client.Client, apiReader client.Reader) *controller.MCEDiscoveryReconciler {
	return controller.NewMCEDiscoveryReconciler(hubClient, apiReader)
}

var _ = Describe("MCEDiscoveryReconciler", func() {
	DescribeTable("recovers from a missing prerequisite without recreating HubConfig", func(kind string) {
		hc := mceHubConfigWithSelector(nil)
		hc.UID = "original"
		scheme := discoveryScheme()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).WithStatusSubresource(hc).Build()
		missing := true
		reader := interceptor.NewClient(c, interceptor.Funcs{List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			gvk := list.GetObjectKind().GroupVersionKind()
			if missing && gvk.Kind == kind+"List" {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: gvk.Group, Kind: kind}}
			}
			return base.List(ctx, list, opts...)
		}})
		r := newDiscoveryReconciler(c, reader)
		for range 2 {
			result, err := r.Reconcile(ctx, ctrl.Request{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		condition := meta.FindStatusCondition(hc.Status.Conditions, hubv1alpha1.ConditionDiscoveryReady)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Reason).To(Equal(hubv1alpha1.ReasonConfigurationBlocked))
		Expect(condition.Message).To(ContainSubstring(kind))
		missing = false
		result, err := r.Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		Expect(hc.UID).To(Equal(types.UID("original")))
		Expect(meta.IsStatusConditionTrue(hc.Status.Conditions, hubv1alpha1.ConditionDiscoveryReady)).To(BeTrue())
	}, Entry("MultiClusterEngine", "MultiClusterEngine"), Entry("ManagedCluster", "ManagedCluster"), Entry("ManifestWork", "ManifestWork"), Entry("ManagedServiceAccount", "ManagedServiceAccount"))

	It("retries a stale discovery status write without overwriting OLS status", func() {
		hc := mceHubConfigWithSelector(nil)
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, hc)).To(Succeed()) })
		operatorClient, err := client.New(testEnv.Config, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		inventory := fake.NewClientBuilder().WithScheme(discoveryScheme()).Build()
		first := true
		reader := interceptor.NewClient(inventory, interceptor.Funcs{List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if first {
				first = false
				if err := reportControllerAvailable(ctx, operatorClient, hc); err != nil {
					return err
				}
			}
			return base.List(ctx, list, opts...)
		}})
		r := newDiscoveryReconciler(k8sClient, reader)
		_, err = r.Reconcile(ctx, ctrl.Request{})
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		_, err = r.Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(operatorClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		for _, typ := range []string{hubv1alpha1.ConditionDiscoveryReady, hubv1alpha1.ConditionControllerAvailable} {
			Expect(meta.IsStatusConditionTrue(hc.Status.Conditions, typ)).To(BeTrue())
		}
	})

	It("rejects a discovery observation when the singleton is deleted and recreated mid-reconcile", func() {
		old := mceHubConfigWithSelector(nil)
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		key := client.ObjectKeyFromObject(old)
		inventory := fake.NewClientBuilder().WithScheme(discoveryScheme()).Build()
		replacement := mceHubConfigWithSelector(nil)
		swap := true
		reader := interceptor.NewClient(inventory, interceptor.Funcs{List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if swap {
				swap = false
				Expect(k8sClient.Delete(ctx, old)).To(Succeed())
				Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, replacement)).To(Succeed()) })
				Expect(replacement.UID).NotTo(Equal(old.UID))
			}
			return base.List(ctx, list, opts...)
		}})
		r := newDiscoveryReconciler(k8sClient, reader)
		_, err := r.Reconcile(ctx, ctrl.Request{})
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, key, replacement)).To(Succeed())
		Expect(replacement.Status.Conditions).To(BeEmpty())
		_, err = r.Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, replacement)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(replacement.Status.Conditions, hubv1alpha1.ConditionDiscoveryReady)).To(BeTrue())
	})

	It("preserves fleet completion when the availability writer retries a conflicting update", func() {
		hc := mceHubConfigWithSelector(nil)
		hc.Finalizers = []string{"ols.openshift.io/hub-controller-cleanup"}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		key := client.ObjectKeyFromObject(hc)
		DeferCleanup(func() {
			Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
			hc.Finalizers = nil
			Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		})
		Expect(k8sClient.Delete(ctx, hc)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		operatorClient, err := client.New(testEnv.Config, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		observed := &hubv1alpha1.HubConfig{}
		Expect(operatorClient.Get(ctx, key, observed)).To(Succeed())
		base := hc.DeepCopy()
		ack := hubv1alpha1.ShutdownCompletion{UID: hc.UID, DeletionTimestamp: *hc.DeletionTimestamp}
		hc.Status.ShutdownCompletion = &ack
		Expect(k8sClient.Status().Patch(ctx, hc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
		Expect(apierrors.IsConflict(reportControllerAvailable(ctx, operatorClient, observed))).To(BeTrue())
		Expect(operatorClient.Get(ctx, key, observed)).To(Succeed())
		Expect(reportControllerAvailable(ctx, operatorClient, observed)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		Expect(hc.Status.ShutdownCompletion).To(Equal(&ack))
		Expect(hc.HasCurrentShutdownCompletion()).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(hc.Status.Conditions, hubv1alpha1.ConditionControllerAvailable)).To(BeTrue())
	})

	DescribeTable("retries inventory failures without revoking access and discovers later matches", func(readErr error) {
		hc := mceHubConfigWithSelector(map[string]string{"fleet": "on"})
		prior := discoverySpoke("prior", "https://api.prior.example.com:6443")
		msa := existingMSA("prior")
		c := fake.NewClientBuilder().WithScheme(discoveryScheme()).WithObjects(hc, prior, msa).WithStatusSubresource(hc, prior).Build()
		fail := true
		reader := interceptor.NewClient(c, interceptor.Funcs{List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if fail && list.GetObjectKind().GroupVersionKind().Kind == "ManagedClusterList" {
				return readErr
			}
			return base.List(ctx, list, opts...)
		}})
		r := newDiscoveryReconciler(c, reader)
		for range 2 {
			result, err := r.Reconcile(ctx, ctrl.Request{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		condition := meta.FindStatusCondition(hc.Status.Conditions, hubv1alpha1.ConditionDiscoveryReady)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Reason).To(Equal(hubv1alpha1.ReasonInventoryReadFailed))
		Expect(condition.Message).To(ContainSubstring(readErr.Error()))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(prior), prior)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(msa), msa)).To(Succeed())
		fail = false
		result, err := r.Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(hc.Status.Conditions, hubv1alpha1.ConditionDiscoveryReady)).To(BeTrue())
		Expect(c.Create(ctx, managedCluster("future", "https://api.future.example.com:6443", map[string]string{"fleet": "on"}))).To(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKey{Name: "future"}, &hubv1alpha1.SpokeCluster{})).To(Succeed())
	}, Entry("unavailable", apierrors.NewServiceUnavailable("inventory unavailable")),
		Entry("forbidden", apierrors.NewForbidden(schema.GroupResource{Group: "cluster.open-cluster-management.io", Resource: "managedclusters"}, "", nil)))

	It("reports an empty inventory as ready while preserving operator availability", func() {
		scheme := discoveryScheme()
		hc := mceHubConfigWithSelector(nil)
		hc.Status.Conditions = []metav1.Condition{{Type: hubv1alpha1.ConditionControllerAvailable, Status: metav1.ConditionTrue}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).WithStatusSubresource(hc).Build()
		_, err := newDiscoveryReconciler(c, c).Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		Expect(hc.Status.Conditions).To(HaveLen(2))
		Expect(hc.Status.Conditions[1].Type).To(Equal(hubv1alpha1.ConditionDiscoveryReady))
		Expect(hc.Status.Conditions[1].Reason).To(Equal(hubv1alpha1.ReasonInventoryAvailable))
		Expect(hc.Status.Conditions[1].Status).To(Equal(metav1.ConditionTrue))
	})

	It("should create SpokeCluster CRs for matching ManagedClusters", func() {
		mc1 := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443",
			map[string]string{"lightspeed-enabled": "true"})
		mc2 := managedCluster("spoke-2", "https://api.spoke-2.example.com:6443",
			map[string]string{"lightspeed-enabled": "true"})
		hc := mceHubConfigWithSelector(map[string]string{"lightspeed-enabled": "true"})

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc1, mc2).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		result, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))

		// Verify SpokeClusters were created
		var sc1 hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc1)).To(Succeed())
		Expect(sc1.Spec.APIServer).To(Equal("https://api.spoke-1.example.com:6443"))

		Expect(sc1.Labels[credential.MCEManagedByLabel]).To(Equal(credential.MCEManagedByValue))

		var sc2 hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-2"}, &sc2)).To(Succeed())
		Expect(sc2.Spec.APIServer).To(Equal("https://api.spoke-2.example.com:6443"))

		// Verify ManagedServiceAccounts were created in each spoke's namespace
		msa1, err := getMSA(hubClient, "spoke-1", credential.MSAName)
		Expect(err).NotTo(HaveOccurred(), "MSA should be created for spoke-1")
		Expect(msa1.GetLabels()[credential.MCEManagedByLabel]).To(Equal(credential.MCEManagedByValue))

		_, err = getMSA(hubClient, "spoke-2", credential.MSAName)
		Expect(err).NotTo(HaveOccurred(), "MSA should be created for spoke-2")

		// Verify ManifestWorks were created for spoke RBAC
		var mw1 unstructured.Unstructured
		mw1.SetGroupVersionKind(mwGVK)
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "lightspeed-hub-msa-rbac", Namespace: "spoke-1"}, &mw1)).To(Succeed(),
			"RBAC ManifestWork should be created for spoke-1")
	})

	It("should exclude hub self-import (local-cluster=true)", func() {
		localCluster := managedCluster("local-cluster", "https://api.hub.example.com:6443",
			map[string]string{"local-cluster": "true", "lightspeed-enabled": "true"})
		spoke := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443",
			map[string]string{"lightspeed-enabled": "true"})
		hc := mceHubConfigWithSelector(map[string]string{"lightspeed-enabled": "true"})

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(localCluster, spoke).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// spoke-1 should be created
		var sc1 hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc1)).To(Succeed())

		// local-cluster should NOT be created
		var scLocal hubv1alpha1.SpokeCluster
		err = hubClient.Get(ctx, types.NamespacedName{Name: "local-cluster"}, &scLocal)
		Expect(err).To(HaveOccurred())
		Expect(client.IgnoreNotFound(err)).To(Succeed())
	})

	It("should include all non-hub clusters when selector is nil", func() {
		spoke1 := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443", nil)
		spoke2 := managedCluster("spoke-2", "https://api.spoke-2.example.com:6443",
			map[string]string{"env": "prod"})
		localCluster := managedCluster("local-cluster", "https://api.hub.example.com:6443",
			map[string]string{"local-cluster": "true"})
		// HubConfig with no selector
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(spoke1, spoke2, localCluster).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// Both spokes created, hub excluded
		var sc1, sc2 hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc1)).To(Succeed())
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-2"}, &sc2)).To(Succeed())

		var scLocal hubv1alpha1.SpokeCluster
		err = hubClient.Get(ctx, types.NamespacedName{Name: "local-cluster"}, &scLocal)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).To(HaveOccurred())
	})

	It("should filter by selector matchLabels", func() {
		matching := managedCluster("spoke-match", "https://api.spoke-match.example.com:6443",
			map[string]string{"lightspeed-enabled": "true", "env": "prod"})
		nonMatching := managedCluster("spoke-nomatch", "https://api.spoke-nomatch.example.com:6443",
			map[string]string{"env": "staging"})
		hc := mceHubConfigWithSelector(map[string]string{"lightspeed-enabled": "true"})

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(matching, nonMatching).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// Matching spoke created
		var sc hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-match"}, &sc)).To(Succeed())

		// Non-matching spoke NOT created
		err = hubClient.Get(ctx, types.NamespacedName{Name: "spoke-nomatch"}, &sc)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).To(HaveOccurred())
	})

	It("should retain SpokeCluster and MSA when ManagedCluster is removed", func() {
		// Start with a discovery-owned SpokeCluster, its MSA, and RBAC ManifestWork
		existingSpoke := discoverySpoke("spoke-1", "https://api.spoke-1.example.com:6443")
		msa := existingMSA("spoke-1")
		rbacMW := &unstructured.Unstructured{}
		rbacMW.SetGroupVersionKind(mwGVK)
		rbacMW.SetName("lightspeed-hub-msa-rbac")
		rbacMW.SetNamespace("spoke-1")
		rbacMW.SetLabels(map[string]string{
			credential.MCEManagedByLabel: credential.MCEManagedByValue,
		})
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, existingSpoke, msa, rbacMW).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		// No ManagedClusters — spoke-1 must survive for drain
		apiReader := fake.NewClientBuilder().WithScheme(scheme).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// SpokeCluster must survive for drain
		var sc hubv1alpha1.SpokeCluster
		err = hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).NotTo(HaveOccurred())

		// MSA must survive for drain
		_, err = getMSA(hubClient, "spoke-1", credential.MSAName)
		Expect(err).NotTo(HaveOccurred(), "MSA must survive for drain when SpokeCluster is removed")

		// RBAC ManifestWork must survive for drain
		var mw unstructured.Unstructured
		mw.SetGroupVersionKind(mwGVK)
		err = hubClient.Get(ctx, types.NamespacedName{Name: "lightspeed-hub-msa-rbac", Namespace: "spoke-1"}, &mw)
		Expect(err).NotTo(HaveOccurred(), "RBAC ManifestWork must survive for drain")
	})

	It("should retain SpokeCluster when labels no longer match", func() {
		existingSpoke := discoverySpoke("spoke-1", "https://api.spoke-1.example.com:6443")
		// ManagedCluster no longer has the matching label
		mc := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443",
			map[string]string{"env": "staging"})
		hc := mceHubConfigWithSelector(map[string]string{"lightspeed-enabled": "true"})

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, existingSpoke).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		var sc hubv1alpha1.SpokeCluster
		err = hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).NotTo(HaveOccurred())
	})

	It("should update SpokeCluster API server when ManagedCluster URL changes", func() {
		existingSpoke := discoverySpoke("spoke-1", "https://old-api.spoke-1.example.com:6443")
		existingSpoke.Spec.AgentRBAC = &hubv1alpha1.SpokeAgentRBAC{AdditionalClusterRoles: []hubv1alpha1.ClusterRoleName{"custom-reader"}}
		mc := managedCluster("spoke-1", "https://new-api.spoke-1.example.com:6443", nil)
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, existingSpoke).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		var sc hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc)).To(Succeed())
		Expect(sc.Spec.APIServer).To(Equal("https://new-api.spoke-1.example.com:6443"))
		Expect(sc.Spec.AgentRBAC).To(Equal(existingSpoke.Spec.AgentRBAC))
	})

	It("should not create SpokeCluster when name collides with manual CR", func() {
		// Manual SpokeCluster without discovery label
		manualSpoke := &hubv1alpha1.SpokeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "spoke-1",
				UID:  types.UID("manual-uid"),
			},
			Spec: hubv1alpha1.SpokeClusterSpec{
				APIServer: "https://manual-api.example.com:6443",
			},
		}
		mc := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443", nil)
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, manualSpoke).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// Manual SpokeCluster should be untouched
		var sc hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc)).To(Succeed())
		Expect(sc.Spec.APIServer).To(Equal("https://manual-api.example.com:6443"))
		// Should NOT have the discovery label
		Expect(sc.Labels).NotTo(HaveKey(credential.MCEManagedByLabel))
	})

	It("should not revoke spoke credentials when HubConfig is absent", func() {
		existingSpoke := discoverySpoke("spoke-1", "https://api.spoke-1.example.com:6443")
		msa := existingMSA("spoke-1")
		rbacMW := &unstructured.Unstructured{}
		rbacMW.SetGroupVersionKind(mwGVK)
		rbacMW.SetName("lightspeed-hub-msa-rbac")
		rbacMW.SetNamespace("spoke-1")
		rbacMW.SetLabels(map[string]string{
			credential.MCEManagedByLabel: credential.MCEManagedByValue,
		})
		// No HubConfig

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(existingSpoke, msa, rbacMW).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		var sc hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc)).To(Succeed())
		_, err = getMSA(hubClient, "spoke-1", credential.MSAName)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should skip ManagedClusters with no HTTPS URL", func() {
		mc := managedCluster("spoke-nourl", "", nil)
		// Override to have no client configs
		_ = unstructured.SetNestedSlice(mc.Object, []interface{}{}, "spec", "managedClusterClientConfigs")
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// No SpokeCluster for the broken ManagedCluster
		var scList hubv1alpha1.SpokeClusterList
		Expect(hubClient.List(ctx, &scList)).To(Succeed())
		Expect(scList.Items).To(BeEmpty())
	})

	It("should be idempotent — second reconcile does not duplicate CRs", func() {
		mc := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443", nil)
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		// First reconcile
		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// Second reconcile — should not error or create duplicates
		_, err = reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		var scList hubv1alpha1.SpokeClusterList
		Expect(hubClient.List(ctx, &scList)).To(Succeed())
		Expect(scList.Items).To(HaveLen(1))
		Expect(scList.Items[0].Name).To(Equal("spoke-1"))
	})

	It("should handle selector change without revoking non-matching spokes", func() {
		mc1 := managedCluster("spoke-1", "https://api.spoke-1.example.com:6443",
			map[string]string{"lightspeed-enabled": "true"})
		mc2 := managedCluster("spoke-2", "https://api.spoke-2.example.com:6443",
			map[string]string{"env": "staging"})
		// Start with both discovered (nil selector)
		existingSpoke1 := discoverySpoke("spoke-1", "https://api.spoke-1.example.com:6443")
		existingSpoke2 := discoverySpoke("spoke-2", "https://api.spoke-2.example.com:6443")
		// Now selector requires lightspeed-enabled=true
		hc := mceHubConfigWithSelector(map[string]string{"lightspeed-enabled": "true"})

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, existingSpoke1, existingSpoke2).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(mc1, mc2).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// spoke-1 should remain, spoke-2 remains until drain completes
		var sc1 hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "spoke-1"}, &sc1)).To(Succeed())

		var sc2 hubv1alpha1.SpokeCluster
		err = hubClient.Get(ctx, types.NamespacedName{Name: "spoke-2"}, &sc2)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).NotTo(HaveOccurred())
	})

	It("should not delete manual SpokeClusters when not in desired set", func() {
		// A manually created SpokeCluster (no discovery label) should not be touched
		manualSpoke := &hubv1alpha1.SpokeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "manual-spoke",
				UID:  types.UID("manual-uid"),
			},
			Spec: hubv1alpha1.SpokeClusterSpec{
				APIServer: "https://manual.example.com:6443",
			},
		}
		hc := mceHubConfigWithSelector(nil)

		scheme := discoveryScheme()
		hubClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(hc, manualSpoke).
			WithStatusSubresource(&hubv1alpha1.SpokeCluster{}, &hubv1alpha1.HubConfig{}).
			Build()
		apiReader := fake.NewClientBuilder().WithScheme(scheme).Build()

		reconciler := newDiscoveryReconciler(hubClient, apiReader)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "cluster"},
		})
		Expect(err).NotTo(HaveOccurred())

		// Manual SpokeCluster should still exist
		var sc hubv1alpha1.SpokeCluster
		Expect(hubClient.Get(ctx, types.NamespacedName{Name: "manual-spoke"}, &sc)).To(Succeed())
	})
})
