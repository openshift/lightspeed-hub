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

package main

import (
	"flag"
	"os"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/controller"
	"github.com/openshift/lightspeed-hub/internal/credential"
	// +kubebuilder:scaffold:imports
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(hubv1alpha1.AddToScheme(scheme))

	// +kubebuilder:scaffold:scheme
}

func main() {
	var (
		metricsAddr         string
		healthAddr          string
		namespace           string
		alertsAdapterImage  string
		healthCheckInterval time.Duration
		leaderElect         bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to.")
	flag.StringVar(&healthAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	flag.StringVar(&namespace, "namespace", "", "The namespace where the operator runs (required).")
	flag.StringVar(&alertsAdapterImage, "alerts-adapter-image", "", "Container image for the alerts-adapter Deployment.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election for controller manager.")
	flag.DurationVar(&healthCheckInterval, "health-check-interval", 5*time.Minute, "Interval between spoke connectivity health checks.")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	log := ctrl.Log.WithName("setup")

	checkFIPSMode(log.Info)

	if namespace == "" {
		ns := os.Getenv("POD_NAMESPACE")
		if ns == "" {
			log.Error(nil, "--namespace flag or POD_NAMESPACE env var is required")
			os.Exit(1)
		}
		namespace = ns
	}

	if healthCheckInterval <= 0 {
		log.Error(nil, "--health-check-interval must be greater than 0")
		os.Exit(1)
	}

	if alertsAdapterImage == "" {
		log.Error(nil, "--alerts-adapter-image flag is required")
		os.Exit(1)
	}

	// Kubernetes requires metadata.name on list/watch with resourceNames grants.
	adapterRBAC := cache.ByObject{
		Namespaces: map[string]cache.Config{namespace: {}},
		Field:      controller.AdapterRBACFieldSelector(),
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// Generated credentials and the adapter Deployment live only in the operator namespace.
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}:      {Namespaces: map[string]cache.Config{namespace: {}}},
			&appsv1.Deployment{}:  {Namespaces: map[string]cache.Config{namespace: {}}},
			&rbacv1.Role{}:        adapterRBAC,
			&rbacv1.RoleBinding{}: adapterRBAC,
		}},
		// Cluster-scoped adapter RBAC is only read by name, never watched.
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{
			&rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{},
		}}},
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: healthAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "lightspeed-hub.openshift.io",
	})
	if err != nil {
		log.Error(err, "unable to create manager")
		os.Exit(1)
	}

	// MCE rotates a named Secret in each ManagedCluster namespace. Read it
	// directly: do not start a Secret informer across managed clusters.
	credSource := credential.NewMCECredentialSource(mgr.GetAPIReader(), namespace)
	if err := controller.NewSpokeClusterReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
		credSource,
		namespace,
	).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to create controller", "controller", "SpokeCluster")
		os.Exit(1)
	}

	if err := controller.NewMCEDiscoveryReconciler(
		mgr.GetClient(),
		mgr.GetAPIReader(),
	).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to create controller", "controller", "MCEDiscovery")
		os.Exit(1)
	}

	if err := controller.NewHubConfigReconciler(
		mgr.GetClient(),
		namespace,
		alertsAdapterImage,
	).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to create controller", "controller", "HubConfig")
		os.Exit(1)
	}

	if err := mgr.Add(controller.NewSpokeHealthHandler(
		mgr.GetClient(),
		namespace,
		healthCheckInterval,
	)); err != nil {
		log.Error(err, "unable to create spoke health handler")
		os.Exit(1)
	}

	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	log.Info("starting manager", "namespace", namespace)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "problem running manager")
		os.Exit(1)
	}
}
