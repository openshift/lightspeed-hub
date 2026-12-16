package controller_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hub "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/credential"
)

var _ = Describe("MCE registration", func() {
	It("uses discovery and the MSA token to generate credentials without a registration Secret", func() {
		const name, ns = "spoke-east", "openshift-lightspeed"
		scheme := discoveryScheme()
		gv := schema.GroupVersion{Group: "multicluster.openshift.io", Version: "v1"}
		scheme.AddKnownTypeWithName(gv.WithKind("MultiClusterEngineList"), &unstructured.UnstructuredList{})
		scheme.AddKnownTypeWithName(gv.WithKind("MultiClusterEngine"), &unstructured.Unstructured{})
		engine := &unstructured.Unstructured{}
		engine.SetGroupVersionKind(gv.WithKind("MultiClusterEngine"))
		engine.SetName("engine")
		mc := managedCluster(name, "https://api.spoke-east.example.com:6443", nil)
		token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: credential.MSAName, Namespace: name}, Data: map[string][]byte{"token": []byte("test-msa-token")}}
		ca := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: credential.ProxyCAConfigMapName, Namespace: ns}, Data: map[string]string{"service-ca.crt": "test CA"}}
		proxy := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "cluster-proxy-addon-user", Namespace: "multicluster-engine"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "user-port", Port: 9092}}}}
		foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: credential.StandingKubeconfigName(name), Namespace: ns}, Data: map[string][]byte{"unrelated": []byte("preserve")}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultHubConfig(), mc, engine, proxy, token, ca, foreign).WithStatusSubresource(&hub.SpokeCluster{}, &hub.HubConfig{}).Build()
		_, err := newDiscoveryReconciler(c, c).Reconcile(ctx, ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())
		key := client.ObjectKey{Name: name}
		var sc hub.SpokeCluster
		Expect(c.Get(ctx, key, &sc)).To(Succeed())
		// The fake API server does not assign UIDs.
		sc.UID = "test-registration"
		Expect(c.Update(ctx, &sc)).To(Succeed())
		spoke := fake.NewClientBuilder().WithScheme(scheme).WithObjects(spokeIngressCAConfigMap()).Build()
		r := newReconcilerWithAdapterSupport(c, credential.NewMCECredentialSource(c, ns), spoke, ns)
		req := ctrl.Request{NamespacedName: key}
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred()) // finalizer
		_, err = r.Reconcile(ctx, req)
		Expect(err).To(MatchError(ContainSubstring("not owned")))
		var preserved corev1.Secret
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreign), &preserved)).To(Succeed())
		Expect(preserved.Data).To(Equal(foreign.Data))
		Expect(c.Delete(ctx, foreign)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		for secretName, dataKey := range map[string]string{credential.StandingKubeconfigName(name): credential.KubeconfigKey, credential.AdapterCredentialName(name): credential.TokenKey} {
			var secret corev1.Secret
			Expect(c.Get(ctx, client.ObjectKey{Name: secretName, Namespace: ns}, &secret)).To(Succeed())
			Expect(metav1.IsControlledBy(&secret, &sc)).To(BeTrue())
			Expect(len(secret.Data[dataKey])).To(BeNumerically(">", 0))
		}
	})
})
