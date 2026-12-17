package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	hubv1alpha1 "github.com/openshift/lightspeed-hub/api/v1alpha1"
)

func TestHubConfigSpokeWatchPredicate(t *testing.T) {
	p := hubConfigSpokeWatchPredicate()
	hc := &hubv1alpha1.HubConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Generation: 1}}
	if !p.Create(event.CreateEvent{Object: hc}) || !p.Delete(event.DeleteEvent{Object: hc}) {
		t.Fatal("HubConfig creation and deletion must enqueue spokes")
	}
	for _, typ := range []string{hubv1alpha1.ConditionDiscoveryReady, hubv1alpha1.ConditionControllerAvailable} {
		next := hc.DeepCopy()
		next.Status.Conditions = []metav1.Condition{{Type: typ, Status: metav1.ConditionTrue}}
		if p.Update(event.UpdateEvent{ObjectOld: hc, ObjectNew: next}) {
			t.Errorf("%s status-only update enqueued spokes", typ)
		}
	}
	next := hc.DeepCopy()
	next.Generation++
	if !p.Update(event.UpdateEvent{ObjectOld: hc, ObjectNew: next}) {
		t.Error("generation change did not enqueue spokes")
	}
	terminating := hc.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	if !p.Update(event.UpdateEvent{ObjectOld: hc, ObjectNew: terminating}) {
		t.Error("deletion timestamp change did not enqueue spokes")
	}
	next = terminating.DeepCopy()
	next.ResourceVersion = "42"
	if p.Update(event.UpdateEvent{ObjectOld: terminating, ObjectNew: next}) {
		t.Error("unchanged deletion timestamp enqueued spokes")
	}
}
