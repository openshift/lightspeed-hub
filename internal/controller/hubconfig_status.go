package controller

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
)

// +kubebuilder:rbac:groups=hub.openshift.io,resources=hubconfigs/status,verbs=patch

// Installing a prerequisite CRD or restoring inventory RBAC does not enqueue HubConfig.
const inventoryRetryInterval = 30 * time.Second

func (r *MCEDiscoveryReconciler) handleInventoryError(ctx context.Context, hc *hubv1alpha1.HubConfig, gvk schema.GroupVersionKind, err error) (ctrl.Result, error) {
	reason := hubv1alpha1.ReasonInventoryReadFailed
	message := fmt.Sprintf("Cannot read %s: %v", gvk, err)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		reason = hubv1alpha1.ReasonConfigurationBlocked
		message = fmt.Sprintf("Install or restore the required MCE/ACM API %s; discovery will retry", gvk)
	}
	if patchErr := r.discoveryCondition(ctx, hc, metav1.ConditionFalse, reason, message); patchErr != nil {
		return ctrl.Result{}, patchErr
	}
	return ctrl.Result{RequeueAfter: inventoryRetryInterval}, nil
}

// Patch from the exact snapshot used to compute this observation. A resourceVersion
// conflict retries the entire reconcile so status from a stale UID/generation is never replayed.
func (r *MCEDiscoveryReconciler) discoveryCondition(ctx context.Context, hc *hubv1alpha1.HubConfig, status metav1.ConditionStatus, reason, message string) error {
	base := hc.DeepCopy()
	if !meta.SetStatusCondition(&hc.Status.Conditions, metav1.Condition{Type: hubv1alpha1.ConditionDiscoveryReady, Status: status, Reason: reason, Message: message, ObservedGeneration: hc.Generation}) {
		return nil
	}
	if err := r.client.Status().Patch(ctx, hc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patching discovery readiness: %w", err)
	}
	return nil
}
