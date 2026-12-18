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

package controller

import (
	"bytes"
	"context"
	"fmt"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
	"github.com/openshift/lightspeed-hub/internal/credential"
	"github.com/openshift/lightspeed-hub/internal/provisioner"
)

const (
	spokeClusterFinalizer = "hub.openshift.io/spoke-cleanup"
	spokeDialTimeout      = 10 * time.Second

	adapterTokenLifetime         = 24 * time.Hour
	adapterTokenRefreshThreshold = 0.2 // rotate when <20% lifetime remains

	conditionTypeReady         = "Ready"
	conditionTypeConnected     = "Connected"
	conditionTypeProvisioned   = "Provisioned"
	conditionTypeAdaptersReady = "AdaptersReady"

	reasonManaged          = "Managed"
	reasonHubConfigMissing = "HubConfigMissing"

	reasonConnectionSucceeded   = "ConnectionSucceeded"
	reasonConnectionFailed      = "ConnectionFailed"
	reasonCredentialError       = "CredentialError"
	reasonProvisioningSucceeded = "ProvisioningSucceeded"
	reasonProvisioningFailed    = "ProvisioningFailed"
	reasonAdaptersReady         = "AdaptersReady"
	reasonAdaptersFailed        = "AdaptersFailed"
)

type SpokeClusterReconciler struct {
	client            client.Client
	inventory         client.Reader
	scheme            *runtime.Scheme
	credentialSource  credential.CredentialSource
	operatorNamespace string
	recorder          record.EventRecorder

	NewSpokeClient          func(cfg *rest.Config) (client.Client, error)
	CheckConnectivity       func(cfg *rest.Config) error
	DiscoverAlertmanagerURL func(ctx context.Context, spokeClient client.Client) (string, error)
	RequestSAToken          func(ctx context.Context, cfg *rest.Config, saName, namespace string) (token string, expiry time.Time, err error)
}

func NewSpokeClusterReconciler(hubClient client.Client, scheme *runtime.Scheme, credSource credential.CredentialSource, operatorNamespace string) *SpokeClusterReconciler {
	return &SpokeClusterReconciler{
		client:                  hubClient,
		inventory:               hubClient,
		scheme:                  scheme,
		credentialSource:        credSource,
		operatorNamespace:       operatorNamespace,
		NewSpokeClient:          defaultNewSpokeClient,
		CheckConnectivity:       defaultCheckConnectivity,
		DiscoverAlertmanagerURL: defaultDiscoverAlertmanagerURL,
		RequestSAToken:          defaultRequestSAToken,
	}
}

// SetEventRecorder is for testing — SetupWithManager overwrites the recorder
// from the manager, so this only takes effect when SetupWithManager is not called.
func (r *SpokeClusterReconciler) SetEventRecorder(recorder record.EventRecorder) {
	r.recorder = recorder
}

func defaultNewSpokeClient(cfg *rest.Config) (client.Client, error) {
	return client.New(cfg, client.Options{})
}

func defaultCheckConnectivity(cfg *rest.Config) error {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCreatingDiscoveryClient, err)
	}
	_, err = discoveryClient.ServerVersion()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCheckingServerVersion, err)
	}
	return nil
}

func defaultRequestSAToken(ctx context.Context, cfg *rest.Config, saName, namespace string) (string, time.Time, error) {
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("creating kubernetes client: %w", err)
	}
	tr, err := clientset.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, saName, &authv1.TokenRequest{
		Spec: authv1.TokenRequestSpec{
			ExpirationSeconds: ptr.To(int64(adapterTokenLifetime.Seconds())),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", time.Time{}, err
	}
	return tr.Status.Token, tr.Status.ExpirationTimestamp.Time, nil
}

// +kubebuilder:rbac:groups=hub.openshift.io,resources=hubconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=hub.openshift.io,resources=spokeclusters,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=hub.openshift.io,resources=spokeclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=hub.openshift.io,resources=spokeclusters/finalizers,verbs=update
// MCE stores a Secret with this fixed name in each managed cluster's namespace.
// List/watch must select metadata.name=lightspeed-hub-agent. Current reads use a named GET.
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=lightspeed-hub-agent,verbs=get;list;watch
// Generated standing and adapter credentials are managed only in the hub controller's namespace.
// +kubebuilder:rbac:groups="",namespace=system,resources=secrets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=configmaps;serviceaccounts,verbs=create;delete;get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *SpokeClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	var sc hubv1alpha1.SpokeCluster
	if err := r.client.Get(ctx, req.NamespacedName, &sc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !sc.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &sc)
	}

	if !controllerutil.ContainsFinalizer(&sc, spokeClusterFinalizer) {
		controllerutil.AddFinalizer(&sc, spokeClusterFinalizer)
		if err := r.client.Update(ctx, &sc); err != nil {
			return ctrl.Result{}, fmt.Errorf("%w: %w", ErrAddingFinalizer, err)
		}
		log.Info("Added finalizer", "spoke", sc.Name)
		return ctrl.Result{Requeue: true}, nil
	}

	// Check HubConfig exists and is not being deleted
	var hubConfig hubv1alpha1.HubConfig
	if err := r.inventory.Get(ctx, client.ObjectKey{Name: "cluster"}, &hubConfig); err != nil {
		if apierrors.IsNotFound(err) {
			return r.unmanageSpoke(ctx, &sc, reasonHubConfigMissing, "HubConfig 'cluster' not found")
		}
		return ctrl.Result{}, fmt.Errorf("%w: %w", ErrGettingHubConfig, err)
	}
	if !hubConfig.DeletionTimestamp.IsZero() {
		return r.unmanageSpoke(ctx, &sc, reasonHubConfigMissing, "HubConfig is being deleted")
	}

	if sc.Labels[credential.MCEManagedByLabel] != credential.MCEManagedByValue {
		return r.unmanageSpoke(ctx, &sc, "NotDiscoveryOwned", "Registration is not discovery-owned; delete it to allow discovery to retry")
	}
	eligible, err := eligibleRegistration(ctx, r.inventory, &sc, &hubConfig)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !eligible {
		_, err := r.unmanageSpoke(ctx, &sc, "NotEligible", "Registration has no eligible same-name ManagedCluster")
		// A later inventory label change need not change the registration spec.
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}

	// Get credentials
	cfg, err := r.credentialSource.GetRESTConfig(ctx, &sc)
	if err != nil {
		log.Error(err, "Failed to get credentials", "spoke", sc.Name)
		return r.failWithCondition(ctx, &sc, conditionTypeConnected, reasonCredentialError, err)
	}
	cfg.Timeout = spokeDialTimeout

	// Create or update standing kubeconfig (skip update if data and owner unchanged)
	if err := r.ensureStandingKubeconfig(ctx, cfg, &sc); err != nil {
		return r.failWithCondition(ctx, &sc, conditionTypeConnected, reasonCredentialError, err)
	}

	// Parse the standing kubeconfig to use for connectivity and provisioning.
	// This validates with the stored credentials and apiServer URL, not the
	// admin kubeconfig's host which may differ.
	standingCfg, err := r.loadStandingKubeconfig(ctx, &sc)
	if err != nil {
		return r.failWithCondition(ctx, &sc, conditionTypeConnected, reasonCredentialError, err)
	}

	// Check connectivity using the standing kubeconfig
	if err := r.CheckConnectivity(standingCfg); err != nil {
		log.Error(err, "Connectivity check failed", "spoke", sc.Name)
		return r.handleConnectivityFailure(ctx, &sc, err)
	}
	r.setCondition(&sc, conditionTypeConnected, metav1.ConditionTrue, reasonConnectionSucceeded, "spoke API server is reachable")

	// Provision spoke-side resources using standing kubeconfig
	spokeClient, err := r.NewSpokeClient(standingCfg)
	if err != nil {
		return r.failWithCondition(ctx, &sc, conditionTypeProvisioned, reasonProvisioningFailed, fmt.Errorf("%w: %w", ErrCreatingSpokeClient, err))
	}
	roles, err := provisioner.ResolveReaderRoles(&hubConfig, &sc)
	if err != nil {
		return r.failWithCondition(ctx, &sc, conditionTypeProvisioned, reasonProvisioningFailed, err)
	}
	if err := provisioner.Provision(ctx, spokeClient, sc.UID, roles); err != nil {
		log.Error(err, "Failed to provision spoke", "spoke", sc.Name)
		return r.failWithCondition(ctx, &sc, conditionTypeProvisioned, reasonProvisioningFailed, err)
	}
	r.setCondition(&sc, conditionTypeProvisioned, metav1.ConditionTrue, reasonProvisioningSucceeded, "spoke-side resources provisioned")

	// Adapter orchestration: provision spoke-side adapter resources, create hub-side credential Secret
	if err := r.reconcileAdapters(ctx, &sc, spokeClient, standingCfg); err != nil {
		log.Error(err, "Failed to provision adapters", "spoke", sc.Name)
		return r.failWithCondition(ctx, &sc, conditionTypeAdaptersReady, reasonAdaptersFailed, err)
	}
	r.setCondition(&sc, conditionTypeAdaptersReady, metav1.ConditionTrue, reasonAdaptersReady, "adapter credential Secrets provisioned")

	// Set Ready=True only after all checks pass
	r.setCondition(&sc, conditionTypeReady, metav1.ConditionTrue, reasonManaged, "spoke is managed by hub")
	if err := r.patchStatus(ctx, &sc); err != nil {
		return ctrl.Result{}, fmt.Errorf("%w: %w", ErrUpdatingStatus, err)
	}

	log.Info("Successfully reconciled spoke", "spoke", sc.Name)
	return ctrl.Result{}, nil
}

func (r *SpokeClusterReconciler) reconcileDelete(ctx context.Context, sc *hubv1alpha1.SpokeCluster) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(sc, spokeClusterFinalizer) {
		return ctrl.Result{}, nil
	}

	if sc.Labels[credential.MCEManagedByLabel] == credential.MCEManagedByValue {
		r.cleanupSpokeResources(ctx, sc)
	}

	controllerutil.RemoveFinalizer(sc, spokeClusterFinalizer)
	if err := r.client.Update(ctx, sc); err != nil {
		return ctrl.Result{}, fmt.Errorf("%w: %w", ErrRemovingFinalizer, err)
	}

	log.Info("Removed finalizer, spoke cleanup complete", "spoke", sc.Name)
	return ctrl.Result{}, nil
}

// ensureStandingKubeconfig creates or updates the standing kubeconfig Secret,
// skipping the update if the content is unchanged.
func (r *SpokeClusterReconciler) ensureStandingKubeconfig(ctx context.Context, cfg *rest.Config, sc *hubv1alpha1.SpokeCluster) error {
	log := log.FromContext(ctx)

	// Always use the verified MCE proxy, never the registration's endpoint.
	standingSecret, err := credential.BuildStandingKubeconfig(cfg, sc, "", r.operatorNamespace, r.scheme)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBuildingStandingKubeconfig, err)
	}

	err = r.client.Create(ctx, standingSecret)
	if err == nil {
		log.Info("Created standing kubeconfig", "spoke", sc.Name, "secret", standingSecret.Name)
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%w: %w", ErrCreatingStandingKubeconfig, err)
	}

	var existingSecret corev1.Secret
	secretKey := client.ObjectKey{Name: standingSecret.Name, Namespace: standingSecret.Namespace}
	if err := r.client.Get(ctx, secretKey, &existingSecret); err != nil {
		return fmt.Errorf("%w: %w", ErrGettingStandingKubeconfig, err)
	}
	if !metav1.IsControlledBy(&existingSecret, sc) {
		return fmt.Errorf("standing credential %s is not owned by registration %q", secretKey, sc.Name)
	}
	dataChanged := !bytes.Equal(existingSecret.Data[credential.KubeconfigKey], standingSecret.Data[credential.KubeconfigKey])
	ownerChanged := !ownerRefsEqual(existingSecret.OwnerReferences, standingSecret.OwnerReferences)
	if dataChanged || ownerChanged {
		existingSecret.Data = standingSecret.Data
		existingSecret.OwnerReferences = standingSecret.OwnerReferences
		if err := r.client.Update(ctx, &existingSecret); err != nil {
			return fmt.Errorf("%w: %w", ErrUpdatingStandingKubeconfig, err)
		}
		log.Info("Updated standing kubeconfig", "spoke", sc.Name, "secret", standingSecret.Name)
	}
	return nil
}

// cleanupSpokeResources deprovisions spoke-side resources and deletes the
// standing kubeconfig Secret. Best-effort — errors are logged but do not block.
// Does not early-return on missing Secret so spoke-side cleanup is always attempted.
func (r *SpokeClusterReconciler) cleanupSpokeResources(ctx context.Context, sc *hubv1alpha1.SpokeCluster) {
	logger := log.FromContext(ctx).WithValues("spoke", sc.Name)
	secretKey := client.ObjectKey{
		Name:      credential.StandingKubeconfigName(sc.Name),
		Namespace: r.operatorNamespace,
	}

	var spokeCleanupFailed bool

	// Try to deprovision spoke-side resources using standing kubeconfig
	var standingSecret corev1.Secret
	if err := r.client.Get(ctx, secretKey, &standingSecret); err == nil {
		kubeconfigBytes, ok := standingSecret.Data[credential.KubeconfigKey]
		if ok && metav1.IsControlledBy(&standingSecret, sc) {
			cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
			if err != nil {
				logger.Error(err, "Failed to parse standing kubeconfig during cleanup")
				spokeCleanupFailed = true
			} else {
				cfg.Timeout = spokeDialTimeout
				spokeClient, err := r.NewSpokeClient(cfg)
				if err != nil {
					logger.Error(err, "Failed to create spoke client during cleanup")
					spokeCleanupFailed = true
				} else {
					logger.Info("Deprovisioning spoke resources")
					if err := provisioner.DeprovisionAdapter(ctx, spokeClient, logger); err != nil {
						logger.Error(err, "Failed to deprovision adapter resources")
						spokeCleanupFailed = true
					}
					if err := provisioner.Deprovision(ctx, spokeClient, logger, sc.UID); err != nil {
						logger.Error(err, "Failed to deprovision spoke resources")
						spokeCleanupFailed = true
					}
				}
			}
		}
	} else if !apierrors.IsNotFound(err) {
		logger.Error(err, "Failed to read standing kubeconfig during cleanup")
		spokeCleanupFailed = true
	}

	if spokeCleanupFailed && r.recorder != nil {
		r.recorder.Eventf(sc, corev1.EventTypeWarning, "SpokeCleanupFailed",
			"Spoke-side cleanup failed (check operator logs for details); hub-side cleanup proceeded")
	}

	// Never delete a same-name foreign Secret or its replacement after a read.
	for _, name := range []string{secretKey.Name, credential.AdapterCredentialName(sc.Name)} {
		key := client.ObjectKey{Name: name, Namespace: r.operatorNamespace}
		var secret corev1.Secret
		if err := r.client.Get(ctx, key, &secret); err != nil {
			if !apierrors.IsNotFound(err) {
				logger.Error(err, "Reading credential during cleanup", "secret", name)
			}
			continue
		}
		if !metav1.IsControlledBy(&secret, sc) {
			continue
		}
		if err := r.client.Delete(ctx, &secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "Deleting credential during cleanup", "secret", name)
		}
	}

	// Restart adapter to pick up the target set change
	if err := restartAdapterDeployment(ctx, r.client, r.operatorNamespace); err != nil {
		logger.Error(err, "failed to restart adapter after spoke cleanup")
	}
}

func (r *SpokeClusterReconciler) unmanageSpoke(ctx context.Context, sc *hubv1alpha1.SpokeCluster, reason, message string) (ctrl.Result, error) {
	log := log.FromContext(ctx)
	log.Info("Unmanaging spoke", "spoke", sc.Name, "reason", reason)

	// Gate new provisioning without revoking credentials needed by admitted work.
	r.setCondition(sc, conditionTypeReady, metav1.ConditionFalse, reason, message)
	meta.RemoveStatusCondition(&sc.Status.Conditions, conditionTypeConnected)
	meta.RemoveStatusCondition(&sc.Status.Conditions, conditionTypeProvisioned)
	meta.RemoveStatusCondition(&sc.Status.Conditions, conditionTypeAdaptersReady)

	if err := r.patchStatus(ctx, sc); err != nil {
		return ctrl.Result{}, fmt.Errorf("%w after unmanaging spoke: %w", ErrUpdatingStatus, err)
	}
	return ctrl.Result{}, nil
}

// failWithCondition sets a failure condition, clears Ready (since the spoke is
// no longer fully managed), updates status, and returns the error for workqueue backoff.
func (r *SpokeClusterReconciler) failWithCondition(ctx context.Context, sc *hubv1alpha1.SpokeCluster, condType, reason string, err error) (ctrl.Result, error) {
	r.setCondition(sc, condType, metav1.ConditionFalse, reason, err.Error())
	r.setCondition(sc, conditionTypeReady, metav1.ConditionFalse, reason, err.Error())
	if updateErr := r.patchStatus(ctx, sc); updateErr != nil {
		log.FromContext(ctx).Error(updateErr, "Failed to update status")
	}
	return ctrl.Result{}, err
}

func (r *SpokeClusterReconciler) handleConnectivityFailure(ctx context.Context, sc *hubv1alpha1.SpokeCluster, err error) (ctrl.Result, error) {
	r.setCondition(sc, conditionTypeConnected, metav1.ConditionFalse, reasonConnectionFailed, err.Error())
	r.setCondition(sc, conditionTypeReady, metav1.ConditionFalse, reasonConnectionFailed, err.Error())
	if updateErr := r.patchStatus(ctx, sc); updateErr != nil {
		return ctrl.Result{}, fmt.Errorf("%w: %w", ErrUpdatingStatus, updateErr)
	}
	return ctrl.Result{}, nil
}

// loadStandingKubeconfig reads the standing kubeconfig Secret and parses it
// into a rest.Config for connectivity checks and provisioning.
func (r *SpokeClusterReconciler) loadStandingKubeconfig(ctx context.Context, sc *hubv1alpha1.SpokeCluster) (*rest.Config, error) {
	secretKey := client.ObjectKey{
		Name:      credential.StandingKubeconfigName(sc.Name),
		Namespace: r.operatorNamespace,
	}
	var secret corev1.Secret
	if err := r.client.Get(ctx, secretKey, &secret); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReadingStandingKubeconfig, err)
	}
	if !metav1.IsControlledBy(&secret, sc) {
		return nil, fmt.Errorf("standing credential %s is not owned by registration %q", secretKey, sc.Name)
	}
	kubeconfigBytes, ok := secret.Data[credential.KubeconfigKey]
	if !ok {
		return nil, fmt.Errorf("%w: secret %s key %q", ErrMissingStandingKubeconfigKey, secretKey.Name, credential.KubeconfigKey)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrParsingStandingKubeconfig, err)
	}
	cfg.Timeout = spokeDialTimeout
	return cfg, nil
}

func ownerRefsEqual(a, b []metav1.OwnerReference) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].UID != b[i].UID || a[i].Name != b[i].Name {
			return false
		}
	}
	return true
}

func (r *SpokeClusterReconciler) setCondition(sc *hubv1alpha1.SpokeCluster, condType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: sc.Generation,
	})
}

// patchStatus re-fetches the SpokeCluster to get the latest resourceVersion,
// applies each condition from the local copy onto the fresh object, and uses
// Status().Patch() instead of Status().Update(). This avoids conflicts with
// the concurrent health handler and preserves conditions the reconciler
// did not touch (e.g. Connected set by the health handler).
func (r *SpokeClusterReconciler) patchStatus(ctx context.Context, sc *hubv1alpha1.SpokeCluster) error {
	var fresh hubv1alpha1.SpokeCluster
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sc), &fresh); err != nil {
		return fmt.Errorf("re-fetching SpokeCluster for status patch: %w", err)
	}
	base := fresh.DeepCopy()
	for _, c := range sc.Status.Conditions {
		meta.SetStatusCondition(&fresh.Status.Conditions, c)
	}
	// Remove conditions that the reconciler explicitly removed (e.g. unmanageSpoke).
	for _, fc := range fresh.Status.Conditions {
		if meta.FindStatusCondition(sc.Status.Conditions, fc.Type) == nil {
			meta.RemoveStatusCondition(&fresh.Status.Conditions, fc.Type)
		}
	}
	// Skip the patch if conditions are unchanged to avoid a resourceVersion
	// bump that would re-trigger watches and cause a reconcile loop.
	if conditionsEqual(base.Status.Conditions, fresh.Status.Conditions) {
		return nil
	}
	return r.client.Status().Patch(ctx, &fresh, client.MergeFrom(base))
}

// conditionsEqual returns true if two condition slices have the same types,
// statuses, reasons, and messages (ignoring lastTransitionTime).
func conditionsEqual(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for _, ac := range a {
		bc := meta.FindStatusCondition(b, ac.Type)
		if bc == nil || ac.Status != bc.Status || ac.Reason != bc.Reason || ac.Message != bc.Message || ac.ObservedGeneration != bc.ObservedGeneration {
			return false
		}
	}
	return true
}

// reconcileAdapters provisions spoke-side adapter resources, obtains a time-bound SA
// token (rotating if near expiry), discovers the AlertManager Route URL and ingress CA,
// creates the hub-side credential Secret, and labels the SpokeCluster CR.
func (r *SpokeClusterReconciler) reconcileAdapters(ctx context.Context, sc *hubv1alpha1.SpokeCluster, spokeClient client.Client, standingCfg *rest.Config) error {
	log := log.FromContext(ctx)

	// Provision spoke-side adapter resources (SA and RoleBinding)
	if err := provisioner.ProvisionAdapter(ctx, spokeClient); err != nil {
		return fmt.Errorf("%w: %w", ErrProvisioningAdapterResources, err)
	}

	// Obtain a token — reuse the existing one if fresh, otherwise request a new one
	token, tokenExpiry, err := r.resolveAdapterToken(ctx, sc, standingCfg)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRequestingAdapterToken, err)
	}

	// Discover the AlertManager Route URL from the spoke
	alertmanagerURL, err := r.DiscoverAlertmanagerURL(ctx, spokeClient)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDiscoveringAlertmanagerURL, err)
	}

	// Read the ingress CA from the spoke for Route TLS verification
	caBundle := r.readIngressCA(ctx, spokeClient)

	tokenExpiryStr := tokenExpiry.UTC().Format(time.RFC3339)

	// Create or update the hub-side adapter credential Secret
	if err := r.ensureAdapterCredentialSecret(ctx, sc, alertmanagerURL, token, tokenExpiryStr, caBundle); err != nil {
		return fmt.Errorf("%w: %w", ErrEnsuringAdapterCredential, err)
	}

	// Label the SpokeCluster CR for adapter discovery
	changed, err := r.ensureAdapterLabel(ctx, sc)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLabelingSpokeCluster, err)
	}
	if changed {
		if err := restartAdapterDeployment(ctx, r.client, r.operatorNamespace); err != nil {
			return fmt.Errorf("%w: %w", ErrRestartingAdapter, err)
		}
	}

	log.Info("Adapter orchestration complete", "spoke", sc.Name)
	return nil
}

// resolveAdapterToken returns the existing token if it has more than 20% of its
// lifetime remaining, otherwise requests a fresh 24h token via the TokenRequest API.
func (r *SpokeClusterReconciler) resolveAdapterToken(ctx context.Context, sc *hubv1alpha1.SpokeCluster, standingCfg *rest.Config) (string, time.Time, error) {
	rotationBuffer := time.Duration(float64(adapterTokenLifetime) * adapterTokenRefreshThreshold)

	existingToken, existingExpiry, hasExisting := r.readExistingTokenAndExpiry(ctx, sc)
	if hasExisting && time.Until(existingExpiry) > rotationBuffer {
		return existingToken, existingExpiry, nil
	}

	token, expiry, err := r.RequestSAToken(ctx, standingCfg, provisioner.AlertAdapterServiceAccount, provisioner.ManagedNamespace)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiry, nil
}

// readExistingTokenAndExpiry reads the token and expiry from the existing hub-side
// adapter credential Secret. Returns (token, expiry, true) when both are present and
// parseable, or ("", zero, false) otherwise.
func (r *SpokeClusterReconciler) readExistingTokenAndExpiry(ctx context.Context, sc *hubv1alpha1.SpokeCluster) (string, time.Time, bool) {
	var existing corev1.Secret
	secretKey := client.ObjectKey{
		Name:      credential.AdapterCredentialName(sc.Name),
		Namespace: r.operatorNamespace,
	}
	if err := r.client.Get(ctx, secretKey, &existing); err != nil {
		return "", time.Time{}, false
	}
	if !metav1.IsControlledBy(&existing, sc) {
		return "", time.Time{}, false
	}
	tokenBytes := existing.Data[credential.TokenKey]
	if len(tokenBytes) == 0 {
		return "", time.Time{}, false
	}
	expiryBytes := existing.Data[credential.TokenExpiryKey]
	if len(expiryBytes) == 0 {
		return "", time.Time{}, false
	}
	expiry, err := time.Parse(time.RFC3339, string(expiryBytes))
	if err != nil {
		return "", time.Time{}, false
	}
	return string(tokenBytes), expiry, true
}

// readIngressCA reads the ingress CA bundle from the spoke's default-ingress-cert
// ConfigMap in openshift-config-managed. Returns empty string if unavailable —
// the adapter falls back to the system trust store.
func (r *SpokeClusterReconciler) readIngressCA(ctx context.Context, spokeClient client.Client) string {
	var cm corev1.ConfigMap
	cmKey := client.ObjectKey{
		Name:      "default-ingress-cert",
		Namespace: "openshift-config-managed",
	}
	if err := spokeClient.Get(ctx, cmKey, &cm); err != nil {
		log.FromContext(ctx).Info("Could not read ingress CA from spoke (adapter will use system trust store)", "error", err)
		return ""
	}
	caBundle, ok := cm.Data["ca-bundle.crt"]
	if !ok || caBundle == "" {
		log.FromContext(ctx).Info("Ingress CA ConfigMap missing ca-bundle.crt key")
		return ""
	}
	return caBundle
}

// ensureAdapterCredentialSecret creates or updates the hub-side adapter credential
// Secret. Skips the update if the data and owner references are unchanged.
func (r *SpokeClusterReconciler) ensureAdapterCredentialSecret(ctx context.Context, sc *hubv1alpha1.SpokeCluster, alertmanagerURL, token, tokenExpiry, caBundle string) error {
	log := log.FromContext(ctx)

	adapterSecret, err := credential.BuildAdapterCredentialSecret(sc, alertmanagerURL, token, tokenExpiry, caBundle, r.operatorNamespace, r.scheme)
	if err != nil {
		return err
	}

	err = r.client.Create(ctx, adapterSecret)
	if err == nil {
		log.Info("Created adapter credential Secret", "spoke", sc.Name, "secret", adapterSecret.Name)
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%w: %w", ErrCreatingAdapterCredential, err)
	}

	var existing corev1.Secret
	secretKey := client.ObjectKey{Name: adapterSecret.Name, Namespace: adapterSecret.Namespace}
	if err := r.client.Get(ctx, secretKey, &existing); err != nil {
		return fmt.Errorf("%w: %w", ErrGettingAdapterCredential, err)
	}
	if !metav1.IsControlledBy(&existing, sc) {
		return fmt.Errorf("adapter credential %s is not owned by registration %q", secretKey, sc.Name)
	}
	dataChanged := !bytes.Equal(existing.Data[credential.AlertmanagerURLKey], adapterSecret.Data[credential.AlertmanagerURLKey]) ||
		!bytes.Equal(existing.Data[credential.TokenKey], adapterSecret.Data[credential.TokenKey]) ||
		!bytes.Equal(existing.Data[credential.TokenExpiryKey], adapterSecret.Data[credential.TokenExpiryKey]) ||
		!bytes.Equal(existing.Data[credential.CABundleKey], adapterSecret.Data[credential.CABundleKey])
	ownerChanged := !ownerRefsEqual(existing.OwnerReferences, adapterSecret.OwnerReferences)
	if dataChanged || ownerChanged {
		existing.Data = adapterSecret.Data
		existing.OwnerReferences = adapterSecret.OwnerReferences
		if err := r.client.Update(ctx, &existing); err != nil {
			return fmt.Errorf("%w: %w", ErrUpdatingAdapterCredential, err)
		}
		log.Info("Updated adapter credential Secret", "spoke", sc.Name, "secret", adapterSecret.Name)
	}
	return nil
}

// ensureAdapterLabel sets the hub.openshift.io/alert-credential-secret label on the
// SpokeCluster CR so adapters can discover the credential Secret. Uses a fresh Get
// to avoid resetting in-memory status conditions during the metadata Update.
// Returns true if the label was added or changed, false if it was already present.
func (r *SpokeClusterReconciler) ensureAdapterLabel(ctx context.Context, sc *hubv1alpha1.SpokeCluster) (bool, error) {
	secretName := credential.AdapterCredentialName(sc.Name)
	if sc.Labels != nil && sc.Labels[credential.AdapterCredentialLabel] == secretName {
		return false, nil
	}
	// Fetch a fresh copy so the Update call doesn't reset in-memory status conditions
	var fresh hubv1alpha1.SpokeCluster
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sc), &fresh); err != nil {
		return false, fmt.Errorf("%w: %w", ErrGettingSpokeCluster, err)
	}
	if fresh.Labels == nil {
		fresh.Labels = make(map[string]string)
	}
	fresh.Labels[credential.AdapterCredentialLabel] = secretName
	if err := r.client.Update(ctx, &fresh); err != nil {
		return false, fmt.Errorf("%w: %w", ErrUpdatingSpokeCluster, err)
	}
	sc.Labels = fresh.Labels
	sc.ResourceVersion = fresh.ResourceVersion
	return true, nil
}

// defaultDiscoverAlertmanagerURL reads the alertmanager-main Route from the spoke's
// openshift-monitoring namespace and returns its HTTPS URL. Uses unstructured access
// to avoid a dependency on the OpenShift Route API types.
func defaultDiscoverAlertmanagerURL(ctx context.Context, spokeClient client.Client) (string, error) {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "route.openshift.io",
		Version: "v1",
		Kind:    "Route",
	})
	routeKey := client.ObjectKey{
		Name:      "alertmanager-main",
		Namespace: provisioner.MonitoringNamespace,
	}
	if err := spokeClient.Get(ctx, routeKey, route); err != nil {
		return "", fmt.Errorf("%w: %w", ErrGettingAlertmanagerRoute, err)
	}
	host, found, err := unstructured.NestedString(route.Object, "spec", "host")
	if err != nil || !found || host == "" {
		return "", ErrMissingAlertmanagerHost
	}
	return "https://" + host, nil
}

// HubConfig status and finalizer patches do not change spoke configuration. Leave
// create/delete events enabled and admit deletion intent even at the same generation.
func hubConfigSpokeWatchPredicate() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			!e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
	}}
}

func (r *SpokeClusterReconciler) mapHubConfigToSpokeClusters(ctx context.Context, _ client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)
	var spokeList hubv1alpha1.SpokeClusterList
	if err := r.client.List(ctx, &spokeList); err != nil {
		logger.Error(err, "Failed to list SpokeCluster CRs for HubConfig event mapping")
		return nil
	}
	requests := make([]reconcile.Request, len(spokeList.Items))
	for i, sc := range spokeList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: sc.Name}}
	}
	return requests
}

func (r *SpokeClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.inventory = mgr.GetAPIReader()
	r.recorder = mgr.GetEventRecorderFor("spokecluster-controller") //nolint:staticcheck // Using old events API for consistency
	return ctrl.NewControllerManagedBy(mgr).
		// Filter status-only updates to avoid a reconcile loop, but allow
		// through Connected status changes from the health handler so the
		// reconciler re-provisions when a spoke recovers connectivity.
		For(&hubv1alpha1.SpokeCluster{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				oldSC, ok1 := e.ObjectOld.(*hubv1alpha1.SpokeCluster)
				newSC, ok2 := e.ObjectNew.(*hubv1alpha1.SpokeCluster)
				if !ok1 || !ok2 {
					return false
				}
				// Allow deletion through so the finalizer can run immediately
				// rather than waiting for an unrelated reconcile trigger.
				if oldSC.DeletionTimestamp.IsZero() && !newSC.DeletionTimestamp.IsZero() {
					return true
				}
				oc := meta.FindStatusCondition(oldSC.Status.Conditions, conditionTypeConnected)
				nc := meta.FindStatusCondition(newSC.Status.Conditions, conditionTypeConnected)
				return (oc == nil) != (nc == nil) || (oc != nil && nc != nil && oc.Status != nc.Status)
			}},
		))).
		Watches(&hubv1alpha1.HubConfig{}, handler.EnqueueRequestsFromMapFunc(r.mapHubConfigToSpokeClusters),
			builder.WithPredicates(hubConfigSpokeWatchPredicate())).
		Complete(r)
}
