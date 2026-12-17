package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestHasCurrentShutdownCompletion(t *testing.T) {
	stamp := metav1.NewTime(time.Unix(100, 0))
	old := metav1.NewTime(time.Unix(90, 0))
	for _, tc := range []struct {
		name     string
		deleting *metav1.Time
		uid      types.UID
		record   *ShutdownCompletion
		want     bool
	}{
		{"absent", &stamp, "current", nil, false},
		{"active", nil, "current", &ShutdownCompletion{"current", stamp}, false},
		{"previous object", &stamp, "current", &ShutdownCompletion{"old", stamp}, false},
		{"wrong deletion", &stamp, "current", &ShutdownCompletion{"current", old}, false},
		{"missing identity", &stamp, "", &ShutdownCompletion{"", stamp}, false},
		{"current", &stamp, "current", &ShutdownCompletion{"current", stamp}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := &HubConfig{ObjectMeta: metav1.ObjectMeta{UID: tc.uid, DeletionTimestamp: tc.deleting}, Status: HubConfigStatus{ShutdownCompletion: tc.record}}
			if got := hc.HasCurrentShutdownCompletion(); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}
