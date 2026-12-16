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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/controller"
	"github.com/openshift/lightspeed-hub/internal/credential"
)

const (
	spokeClusterFinalizer      = "hub.openshift.io/spoke-cleanup"
	conditionTypeReady         = "Ready"
	conditionTypeConnected     = "Connected"
	conditionTypeProvisioned   = "Provisioned"
	conditionTypeAdaptersReady = "AdaptersReady"

	reasonHubConfigMissing = "HubConfigMissing"

	reasonConnectionSucceeded   = "ConnectionSucceeded"
	reasonConnectionFailed      = "ConnectionFailed"
	reasonProvisioningSucceeded = "ProvisioningSucceeded"
	reasonCredentialError       = "CredentialError"
	reasonAdaptersReady         = "AdaptersReady"
)

// fakeCredentialSource is a mock CredentialSource for testing
type fakeCredentialSource struct {
	cfg *rest.Config
	err error
}

func (f *fakeCredentialSource) GetRESTConfig(ctx context.Context, sc *hubv1alpha1.SpokeCluster) (*rest.Config, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.cfg, nil
}

// Test helpers
func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = hubv1alpha1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	return scheme
}

func fakeAlertmanagerURL(_ context.Context, _ client.Client) (string, error) {
	return "https://alertmanager-main-openshift-monitoring.apps.spoke.example.com", nil
}

func fakeSAToken(_ context.Context, _ *rest.Config, _, _ string) (string, time.Time, error) {
	return "spoke-sa-token", time.Now().Add(20 * time.Hour), nil
}

func spokeIngressCAConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-ingress-cert",
			Namespace: "openshift-config-managed",
		},
		Data: map[string]string{
			"ca-bundle.crt": "-----BEGIN CERTIFICATE-----\nfake-ingress-ca\n-----END CERTIFICATE-----\n",
		},
	}
}

func newReconcilerWithAdapterSupport(hubClient client.Client, credSource credential.CredentialSource, spokeClient client.Client, ns string) *controller.SpokeClusterReconciler {
	if spokeClient != nil {
		for _, name := range []string{"cluster-reader", "cluster-monitoring-view"} {
			role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list", "watch"}}}}
			if err := spokeClient.Create(context.Background(), role); err != nil && !apierrors.IsAlreadyExists(err) {
				panic(err)
			}
		}
	}
	reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, ns)
	reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
		return spokeClient, nil
	}
	reconciler.CheckConnectivity = func(cfg *rest.Config) error {
		return nil
	}
	reconciler.DiscoverAlertmanagerURL = fakeAlertmanagerURL
	reconciler.RequestSAToken = fakeSAToken
	return reconciler
}

func defaultHubConfig() *hubv1alpha1.HubConfig {
	return &hubv1alpha1.HubConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
	}
}

func newSpokeCluster(name string) *hubv1alpha1.SpokeCluster {
	return &hubv1alpha1.SpokeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{credential.MCEManagedByLabel: credential.MCEManagedByValue},
			UID:    types.UID("test-uid-" + name),
		},
		Spec: hubv1alpha1.SpokeClusterSpec{
			APIServer: "https://api.spoke.example.com:6443",
		},
	}
}

func newSpokeClusterWithFinalizer(name string) *hubv1alpha1.SpokeCluster {
	sc := newSpokeCluster(name)
	sc.Finalizers = []string{spokeClusterFinalizer}
	return sc
}

func newSpokeClusterDeleting(name string) *hubv1alpha1.SpokeCluster {
	sc := newSpokeClusterWithFinalizer(name)
	now := metav1.Now()
	sc.DeletionTimestamp = &now
	return sc
}

var _ = Describe("SpokeClusterReconciler", func() {
	const (
		testNamespace = "test-operator-ns"
	)

	var (
		ctx context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	Describe("Reconcile", func() {
		It("should add finalizer on first reconcile", func() {
			sc := newSpokeCluster("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443"},
			}

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			// Should requeue to continue reconciliation
			Expect(result.RequeueAfter > 0 || result.Requeue).To(BeTrue()) //nolint:staticcheck // Checking legacy field

			// Check finalizer was added
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Finalizers).To(ContainElement(spokeClusterFinalizer))
		})

		It("should reconcile happy path to Connected=True with adapter orchestration", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{
					Host: "https://api.spoke.example.com:6443",
					TLSClientConfig: rest.TLSClientConfig{
						CAData: []byte("fake-ca"),
					},
					BearerToken: "fake-token",
				},
			}

			reconciler := newReconcilerWithAdapterSupport(hubClient, credSource, spokeClient, testNamespace)
			reconciler.DiscoverAlertmanagerURL = func(ctx context.Context, spokeClient client.Client) (string, error) {
				return "https://alertmanager-main-openshift-monitoring.apps.spoke.example.com", nil
			}
			reconciler.RequestSAToken = fakeSAToken

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check status
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			Expect(err).NotTo(HaveOccurred())

			connCondition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeConnected)
			Expect(connCondition).NotTo(BeNil())
			Expect(connCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(connCondition.Reason).To(Equal(reasonConnectionSucceeded))

			provCondition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeProvisioned)
			Expect(provCondition).NotTo(BeNil())
			Expect(provCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(provCondition.Reason).To(Equal(reasonProvisioningSucceeded))

			// Check AdaptersReady condition
			adaptersCondition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeAdaptersReady)
			Expect(adaptersCondition).NotTo(BeNil())
			Expect(adaptersCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(adaptersCondition.Reason).To(Equal(reasonAdaptersReady))

			// Check standing kubeconfig was created
			secretKey := types.NamespacedName{
				Name:      credential.StandingKubeconfigName(sc.Name),
				Namespace: testNamespace,
			}
			var secret corev1.Secret
			err = hubClient.Get(ctx, secretKey, &secret)
			Expect(err).NotTo(HaveOccurred())
			Expect(secret.Data).To(HaveKey(credential.KubeconfigKey))
			Expect(secret.OwnerReferences).To(HaveLen(1))
			Expect(secret.OwnerReferences[0].Name).To(Equal(sc.Name))

			// Check adapter credential Secret was created
			adapterSecretKey := types.NamespacedName{
				Name:      credential.AdapterCredentialName(sc.Name),
				Namespace: testNamespace,
			}
			var adapterSecret corev1.Secret
			err = hubClient.Get(ctx, adapterSecretKey, &adapterSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(adapterSecret.Data[credential.AlertmanagerURLKey])).To(Equal("https://alertmanager-main-openshift-monitoring.apps.spoke.example.com"))
			Expect(string(adapterSecret.Data[credential.TokenKey])).To(Equal("spoke-sa-token"))
			Expect(adapterSecret.Data).To(HaveKey(credential.TokenExpiryKey))
			Expect(string(adapterSecret.Data[credential.CABundleKey])).To(Equal("-----BEGIN CERTIFICATE-----\nfake-ingress-ca\n-----END CERTIFICATE-----\n"))
			Expect(adapterSecret.OwnerReferences).To(HaveLen(1))
			Expect(adapterSecret.OwnerReferences[0].Name).To(Equal(sc.Name))

			// Check SpokeCluster label
			Expect(updated.Labels).To(HaveKeyWithValue(credential.AdapterCredentialLabel, credential.AdapterCredentialName(sc.Name)))
		})

		It("should set Connected=False on credential error", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				err: fmt.Errorf("secret not found"),
			}

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).To(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Check status
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			Expect(err).NotTo(HaveOccurred())

			condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeConnected)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(reasonCredentialError))
		})

		It("should set Connected=False on connectivity failure", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{
					Host: "https://api.spoke.example.com:6443",
					TLSClientConfig: rest.TLSClientConfig{
						CAData: []byte("fake-ca"),
					},
					BearerToken: "fake-token",
				},
			}

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)
			reconciler.CheckConnectivity = func(cfg *rest.Config) error {
				return fmt.Errorf("connection refused")
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check status
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			Expect(err).NotTo(HaveOccurred())

			condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeConnected)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(reasonConnectionFailed))
		})

		It("should delete with finalizer and deprovision spoke", func() {
			sc := newSpokeClusterDeleting("test-spoke")

			// Create standing kubeconfig Secret
			standingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.StandingKubeconfigName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.KubeconfigKey: []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    certificate-authority-data: ZmFrZS1jYQ==
  name: spoke
users:
- user:
    token: fake-token
  name: spoke-user
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
`),
				},
			}

			spokeScheme := newTestScheme()
			spokeClient := fake.NewClientBuilder().
				WithScheme(spokeScheme).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, standingSecret, defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)
			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return spokeClient, nil
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Check finalizer was removed or CR was deleted
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			// Either the CR is gone (deleted) or the finalizer is removed
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(spokeClusterFinalizer))
			}
		})

		It("should delete when spoke is unreachable", func() {
			sc := newSpokeClusterDeleting("test-spoke")

			// Create standing kubeconfig Secret
			standingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.StandingKubeconfigName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.KubeconfigKey: []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    certificate-authority-data: ZmFrZS1jYQ==
  name: spoke
users:
- user:
    token: fake-token
  name: spoke-user
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
`),
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, standingSecret, defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)
			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return nil, fmt.Errorf("spoke unreachable")
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			// Should still succeed and remove finalizer
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Check finalizer was removed or CR was deleted
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			// Either the CR is gone (deleted) or the finalizer is removed
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(spokeClusterFinalizer))
			}
		})

		It("should delete without standing kubeconfig", func() {
			sc := newSpokeClusterDeleting("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Check finalizer was removed or CR was deleted
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			// Either the CR is gone (deleted) or the finalizer is removed
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(spokeClusterFinalizer))
			}
		})

		It("should handle SpokeCluster not found", func() {
			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				Build()

			credSource := &fakeCredentialSource{}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "nonexistent"},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should be idempotent - reconcile twice converges", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{
					Host: "https://api.spoke.example.com:6443",
					TLSClientConfig: rest.TLSClientConfig{
						CAData: []byte("fake-ca"),
					},
					BearerToken: "fake-token",
				},
			}

			reconciler := newReconcilerWithAdapterSupport(hubClient, credSource, spokeClient, testNamespace)

			// First reconcile
			result1, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result1).To(Equal(ctrl.Result{}))

			var firstUpdate hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &firstUpdate)
			Expect(err).NotTo(HaveOccurred())

			condition1 := meta.FindStatusCondition(firstUpdate.Status.Conditions, conditionTypeConnected)
			Expect(condition1).NotTo(BeNil())
			Expect(condition1.Status).To(Equal(metav1.ConditionTrue))

			// Second reconcile
			result2, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result2).To(Equal(ctrl.Result{}))

			var secondUpdate hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &secondUpdate)
			Expect(err).NotTo(HaveOccurred())

			condition2 := meta.FindStatusCondition(secondUpdate.Status.Conditions, conditionTypeConnected)
			Expect(condition2).NotTo(BeNil())
			Expect(condition2.Status).To(Equal(metav1.ConditionTrue))

			// Check standing kubeconfig still exists
			secretKey := types.NamespacedName{
				Name:      credential.StandingKubeconfigName(sc.Name),
				Namespace: testNamespace,
			}
			var secret corev1.Secret
			err = hubClient.Get(ctx, secretKey, &secret)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle spoke client creation failure", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{
					Host: "https://api.spoke.example.com:6443",
					TLSClientConfig: rest.TLSClientConfig{
						CAData: []byte("fake-ca"),
					},
					BearerToken: "fake-token",
				},
			}

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)
			reconciler.CheckConnectivity = func(cfg *rest.Config) error {
				return nil
			}
			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return nil, fmt.Errorf("failed to create client")
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).To(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			var updated hubv1alpha1.SpokeCluster
			Expect(hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)).To(Succeed())

			connCond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeConnected)
			Expect(connCond).NotTo(BeNil())
			Expect(connCond.Status).To(Equal(metav1.ConditionTrue))

			provCond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeProvisioned)
			Expect(provCond).NotTo(BeNil())
			Expect(provCond.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	Context("HubConfig lifecycle", func() {
		It("should set Ready=False when HubConfig is missing", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), &fakeCredentialSource{}, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			var updated hubv1alpha1.SpokeCluster
			Expect(hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)).To(Succeed())

			readyCond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(reasonHubConfigMissing))
		})

		It("should set Ready=False on an unowned registration", func() {
			// A manual registration must not be adopted.
			sc := newSpokeClusterWithFinalizer("test-spoke")
			sc.Labels = nil

			mceHubConfig := &hubv1alpha1.HubConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, mceHubConfig).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), &fakeCredentialSource{}, testNamespace)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			var updated hubv1alpha1.SpokeCluster
			Expect(hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)).To(Succeed())

			readyCond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeReady)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal("NotDiscoveryOwned"))
		})

		It("should retain resources when HubConfig is removed", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")
			standingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            "spoke-kubeconfig-test-spoke",
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					"kubeconfig": []byte(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
  name: spoke
users:
- user:
    token: test-token
  name: spoke-user
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
`),
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, standingSecret).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), &fakeCredentialSource{}, testNamespace)
			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return fake.NewClientBuilder().WithScheme(newTestScheme()).Build(), nil
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Preserve credentials for pending drain.
			var secret corev1.Secret
			err = hubClient.Get(ctx, types.NamespacedName{
				Name: "spoke-kubeconfig-test-spoke", Namespace: testNamespace,
			}, &secret)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Event recording", func() {
		It("should emit warning event when spoke is unreachable during deletion", func() {
			sc := newSpokeClusterDeleting("test-spoke")

			standingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.StandingKubeconfigName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.KubeconfigKey: []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    certificate-authority-data: ZmFrZS1jYQ==
  name: spoke
users:
- user:
    token: fake-token
  name: spoke-user
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
`),
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, standingSecret, defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)

			fakeRecorder := record.NewFakeRecorder(10)
			reconciler.SetEventRecorder(fakeRecorder)

			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return nil, fmt.Errorf("spoke unreachable")
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Finalizer should still be removed
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(spokeClusterFinalizer))
			} else {
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound, got unexpected error")
			}

			// Should have emitted a warning event
			Expect(fakeRecorder.Events).ToNot(BeEmpty())
			event := <-fakeRecorder.Events
			Expect(event).To(ContainSubstring("Warning"))
			Expect(event).To(ContainSubstring("SpokeCleanupFailed"))
		})

		It("should emit warning event when Deprovision delete calls fail", func() {
			sc := newSpokeClusterDeleting("test-spoke")

			standingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.StandingKubeconfigName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.KubeconfigKey: []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    certificate-authority-data: ZmFrZS1jYQ==
  name: spoke
users:
- user:
    token: fake-token
  name: spoke-user
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
`),
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(sc, standingSecret, defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), &fakeCredentialSource{}, testNamespace)

			fakeRecorder := record.NewFakeRecorder(10)
			reconciler.SetEventRecorder(fakeRecorder)

			// Spoke client is reachable but all Delete calls fail (e.g. RBAC denial)
			injectErr := fmt.Errorf("forbidden")
			reconciler.NewSpokeClient = func(cfg *rest.Config) (client.Client, error) {
				return fake.NewClientBuilder().
					WithScheme(newTestScheme()).
					WithInterceptorFuncs(interceptor.Funcs{
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							return injectErr
						},
					}).
					Build(), nil
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Finalizer should still be removed
			var updated hubv1alpha1.SpokeCluster
			err = hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(spokeClusterFinalizer))
			} else {
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound, got unexpected error")
			}

			// Should have emitted a warning event for the delete failures
			Expect(fakeRecorder.Events).ToNot(BeEmpty())
			event := <-fakeRecorder.Events
			Expect(event).To(ContainSubstring("Warning"))
			Expect(event).To(ContainSubstring("SpokeCleanupFailed"))
		})
	})

	Context("Adapter restart", func() {
		It("should restart adapter deployment after adapter orchestration", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			adapterDep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "lightspeed-hub-alerts-adapter",
					Namespace: testNamespace,
				},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "lightspeed-hub-alerts-adapter"},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"app": "lightspeed-hub-alerts-adapter"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "adapter", Image: "test"}},
						},
					},
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig(), adapterDep).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := newReconcilerWithAdapterSupport(hubClient, &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
			}, spokeClient, testNamespace)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			Expect(err).NotTo(HaveOccurred())

			var dep appsv1.Deployment
			err = hubClient.Get(ctx, types.NamespacedName{Name: "lightspeed-hub-alerts-adapter", Namespace: testNamespace}, &dep)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Annotations).To(HaveKey("hub.openshift.io/restart-timestamp"))
		})

		It("should not restart adapter when spoke label is already present", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")
			// Pre-set the adapter label so ensureAdapterLabel returns false
			sc.Labels[credential.AdapterCredentialLabel] = credential.AdapterCredentialName(sc.Name)

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			adapterDep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "lightspeed-hub-alerts-adapter",
					Namespace: testNamespace,
				},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "lightspeed-hub-alerts-adapter"},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"app": "lightspeed-hub-alerts-adapter"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "adapter", Image: "test"}},
						},
					},
				},
			}

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig(), adapterDep).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := newReconcilerWithAdapterSupport(hubClient, &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
			}, spokeClient, testNamespace)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			Expect(err).NotTo(HaveOccurred())

			var dep appsv1.Deployment
			err = hubClient.Get(ctx, types.NamespacedName{Name: "lightspeed-hub-alerts-adapter", Namespace: testNamespace}, &dep)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Annotations).NotTo(HaveKey("hub.openshift.io/restart-timestamp"))
		})
	})

	Context("Token rotation", func() {
		It("should request new token when no existing credential Secret exists", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")
			tokenRequestCalled := false

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := newReconcilerWithAdapterSupport(hubClient, &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
			}, spokeClient, testNamespace)
			reconciler.RequestSAToken = func(_ context.Context, _ *rest.Config, _, _ string) (string, time.Time, error) {
				tokenRequestCalled = true
				return "new-token", time.Now().Add(24 * time.Hour), nil
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			Expect(err).NotTo(HaveOccurred())
			Expect(tokenRequestCalled).To(BeTrue())

			var adapterSecret corev1.Secret
			err = hubClient.Get(ctx, types.NamespacedName{
				Name:      credential.AdapterCredentialName(sc.Name),
				Namespace: testNamespace,
			}, &adapterSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(adapterSecret.Data[credential.TokenKey])).To(Equal("new-token"))
			Expect(adapterSecret.Data).To(HaveKey(credential.TokenExpiryKey))
		})

		It("should reuse existing token when it has more than 20%% lifetime remaining", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")
			sc.Labels[credential.AdapterCredentialLabel] = credential.AdapterCredentialName(sc.Name)
			tokenRequestCalled := false

			freshExpiry := time.Now().Add(20 * time.Hour).UTC().Format(time.RFC3339)
			existingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.AdapterCredentialName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.TokenKey:           []byte("existing-token"),
					credential.TokenExpiryKey:     []byte(freshExpiry),
					credential.AlertmanagerURLKey: []byte("https://alertmanager-main-openshift-monitoring.apps.spoke.example.com"),
				},
			}

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig(), existingSecret).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := newReconcilerWithAdapterSupport(hubClient, &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
			}, spokeClient, testNamespace)
			reconciler.RequestSAToken = func(_ context.Context, _ *rest.Config, _, _ string) (string, time.Time, error) {
				tokenRequestCalled = true
				return "new-token", time.Now().Add(24 * time.Hour), nil
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			Expect(err).NotTo(HaveOccurred())
			Expect(tokenRequestCalled).To(BeFalse(), "RequestSAToken should not be called when token is fresh")

			var adapterSecret corev1.Secret
			err = hubClient.Get(ctx, types.NamespacedName{
				Name:      credential.AdapterCredentialName(sc.Name),
				Namespace: testNamespace,
			}, &adapterSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(adapterSecret.Data[credential.TokenKey])).To(Equal("existing-token"))
		})

		It("should rotate token when less than 20%% lifetime remains", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke")
			sc.Labels[credential.AdapterCredentialLabel] = credential.AdapterCredentialName(sc.Name)
			tokenRequestCalled := false

			nearExpiryTime := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
			existingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sc, hubv1alpha1.GroupVersion.WithKind("SpokeCluster"))},
					Name:            credential.AdapterCredentialName(sc.Name),
					Namespace:       testNamespace,
				},
				Data: map[string][]byte{
					credential.TokenKey:           []byte("old-token"),
					credential.TokenExpiryKey:     []byte(nearExpiryTime),
					credential.AlertmanagerURLKey: []byte("https://alertmanager-main-openshift-monitoring.apps.spoke.example.com"),
				},
			}

			spokeClient := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(spokeIngressCAConfigMap()).
				Build()

			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig(), existingSecret).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			reconciler := newReconcilerWithAdapterSupport(hubClient, &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
			}, spokeClient, testNamespace)
			reconciler.RequestSAToken = func(_ context.Context, _ *rest.Config, _, _ string) (string, time.Time, error) {
				tokenRequestCalled = true
				return "rotated-token", time.Now().Add(24 * time.Hour), nil
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			Expect(err).NotTo(HaveOccurred())
			Expect(tokenRequestCalled).To(BeTrue(), "RequestSAToken should be called when token is near expiry")

			var adapterSecret corev1.Secret
			err = hubClient.Get(ctx, types.NamespacedName{
				Name:      credential.AdapterCredentialName(sc.Name),
				Namespace: testNamespace,
			}, &adapterSecret)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(adapterSecret.Data[credential.TokenKey])).To(Equal("rotated-token"))
		})
	})

	Describe("Sentinel error wrapping", func() {
		It("surfaces ErrCheckingServerVersion text in Connected condition message", func() {
			sc := newSpokeClusterWithFinalizer("test-spoke-sentinel")
			hubClient := fake.NewClientBuilder().
				WithScheme(discoveryScheme()).
				WithObjects(sc, managedCluster(sc.Name, sc.Spec.APIServer, nil), defaultHubConfig()).
				WithStatusSubresource(&hubv1alpha1.SpokeCluster{}).
				Build()

			credSource := &fakeCredentialSource{
				cfg: &rest.Config{Host: "https://api.spoke.example.com:6443", BearerToken: "t"},
			}
			reconciler := controller.NewSpokeClusterReconciler(hubClient, newTestScheme(), credSource, testNamespace)
			// Inject a connectivity error that wraps the sentinel, as defaultCheckConnectivity does.
			reconciler.CheckConnectivity = func(_ *rest.Config) error {
				return fmt.Errorf("%w: %w", controller.ErrCheckingServerVersion, fmt.Errorf("dial tcp: refused"))
			}

			_, reconcileErr := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sc.Name},
			})
			// Connectivity failure → handleConnectivityFailure → nil return, condition only.
			Expect(reconcileErr).NotTo(HaveOccurred())

			// Verify the reconciler surfaces the sentinel text in the Connected condition message,
			// which is the observable behavior callers rely on.
			var updated hubv1alpha1.SpokeCluster
			Expect(hubClient.Get(ctx, types.NamespacedName{Name: sc.Name}, &updated)).To(Succeed())
			condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeConnected)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Message).To(ContainSubstring(controller.ErrCheckingServerVersion.Error()))
		})
	})
})
