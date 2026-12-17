//go:build mc_e2e || mc_product_e2e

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

package e2e_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hub "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/credential"
)

// The installed MCE inventory, not a test kubeconfig provider, supplies the spoke.
var _ = Describe("MCE-discovered registration", func() {
	It("generates credentials owned by the eligible registration", func() {
		name := requireEnv("MC_SPOKE_NAME")
		var sc hub.SpokeCluster
		Eventually(func() bool {
			if err := hubClient.Get(ctx, client.ObjectKey{Name: name}, &sc); err != nil {
				return false
			}
			return sc.Labels[credential.MCEManagedByLabel] == credential.MCEManagedByValue &&
				meta.IsStatusConditionTrue(sc.Status.Conditions, "AdaptersReady")
		}, 5*time.Minute, 5*time.Second).Should(BeTrue())
		for key, dataKey := range map[string]string{
			credential.StandingKubeconfigName(name): credential.KubeconfigKey,
			credential.AdapterCredentialName(name):  credential.TokenKey,
		} {
			var secret corev1.Secret
			Expect(hubClient.Get(ctx, client.ObjectKey{Name: key, Namespace: operatorNamespace}, &secret)).To(Succeed())
			Expect(metav1.IsControlledBy(&secret, &sc)).To(BeTrue())
			Expect(len(secret.Data[dataKey])).To(BeNumerically(">", 0))
		}
	})
})
