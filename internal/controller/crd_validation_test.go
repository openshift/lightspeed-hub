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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
)

var _ = Describe("HubConfig CEL Validation", func() {
	AfterEach(func() {
		hc := &hubv1alpha1.HubConfig{}
		_ = k8sClient.DeleteAllOf(ctx, hc)
	})

	It("should accept HubConfig named 'cluster' without a selector", func() {
		hc := &hubv1alpha1.HubConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		var stored hubv1alpha1.HubConfig
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &stored)).To(Succeed())
		Expect(stored.Spec.MCE).To(Equal(hc.Spec.MCE))
	})

	It("should accept HubConfig named 'cluster' with a label selector", func() {
		hc := &hubv1alpha1.HubConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: hubv1alpha1.HubConfigSpec{

				MCE: &hubv1alpha1.MCEConfig{
					Selector: &hubv1alpha1.MCESelector{
						MatchLabels: map[string]string{"lightspeed-enabled": "true"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		var stored hubv1alpha1.HubConfig
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &stored)).To(Succeed())
		Expect(stored.Spec.MCE).To(Equal(hc.Spec.MCE))
	})

	DescribeTable("rejects removed registration fields under strict API validation", func(kind, name, field string, value interface{}) {
		spec := map[string]interface{}{field: value}
		if kind == "SpokeCluster" {
			spec["apiServer"] = "https://example.com:6443"
		}
		u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
		u.SetGroupVersionKind(hubv1alpha1.GroupVersion.WithKind(kind))
		u.SetName(name)
		err := k8sClient.Create(ctx, u, client.FieldValidation(metav1.FieldValidationStrict))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unknown field \"spec." + field + "\""))
	}, Entry("HubConfig registry mode", "HubConfig", "cluster", "clusterRegistryMode", "mce"), Entry("SpokeCluster credential source", "SpokeCluster", "retired-field", "credentialSource", map[string]interface{}{}))

	It("round trips status independently of spec and rejects incomplete acknowledgements", func() {
		hc := &hubv1alpha1.HubConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(hubv1alpha1.GroupVersion.WithKind("HubConfig"))
		key := client.ObjectKeyFromObject(hc)
		for _, record := range []map[string]interface{}{{"uid": string(hc.UID)}, {"deletionTimestamp": "2026-12-16T00:00:00Z"}} {
			Expect(k8sClient.Get(ctx, key, u)).To(Succeed())
			Expect(unstructured.SetNestedMap(u.Object, record, "status", "shutdownCompletion")).To(Succeed())
			Expect(apierrors.IsInvalid(k8sClient.Status().Update(ctx, u))).To(BeTrue())
		}
		hc.Status.Conditions = []metav1.Condition{{Type: hubv1alpha1.ConditionControllerAvailable, Status: metav1.ConditionFalse, Reason: "Starting", Message: "Starting controller", LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		persisted := &hubv1alpha1.HubConfig{}
		Expect(k8sClient.Get(ctx, key, persisted)).To(Succeed())
		Expect(persisted.Status.Conditions).To(HaveLen(1))
		Expect(persisted.Spec).To(Equal(hc.Spec))
	})

	It("should reject HubConfig with name other than 'cluster'", func() {
		hc := &hubv1alpha1.HubConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "not-cluster"},
		}
		err := k8sClient.Create(ctx, hc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("HubConfig name must be 'cluster'"))
	})

})

var _ = Describe("SpokeCluster CEL Validation", func() {
	AfterEach(func() {
		sc := &hubv1alpha1.SpokeCluster{}
		_ = k8sClient.DeleteAllOf(ctx, sc)
	})

	It("should accept SpokeCluster without a credential source", func() {
		sc := &hubv1alpha1.SpokeCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke-1"},
			Spec: hubv1alpha1.SpokeClusterSpec{
				APIServer: "https://api.spoke-1.example.com:6443",
			},
		}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
	})

	It("should reject SpokeCluster with empty apiServer", func() {
		sc := &hubv1alpha1.SpokeCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke-5"},
			Spec: hubv1alpha1.SpokeClusterSpec{
				APIServer: "",
			},
		}
		err := k8sClient.Create(ctx, sc)
		Expect(err).To(HaveOccurred())
	})
})
