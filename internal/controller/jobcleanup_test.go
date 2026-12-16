package controller

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
)

func TestReconcileCleansUpSettledTaskRunJobs(t *testing.T) {
	tests := []struct {
		name      string
		state     taskrun.State
		condition batchv1.JobConditionType
		wantTTL   bool
	}{
		{"completed", taskrun.StateSucceeded, batchv1.JobComplete, true},
		{"failed", taskrun.StateFailed, batchv1.JobFailed, true},
		{"outcome awaiting recovery", taskrun.StateRunning, batchv1.JobComplete, false},
		{"outcome awaiting approval", taskrun.StateNeedsHuman, batchv1.JobComplete, false},
		{"active job", taskrun.StateSucceeded, "", false},
		{"unknown task run", "", batchv1.JobComplete, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			job := finishedJob(tt.condition, "", "")
			job.Name = "osmia-tr-1"
			job.UID = "job-uid"
			job.Labels = map[string]string{
				jobbuilder.LabelTaskRunID: "tr-1",
				"app":                     "osmia-agent",
			}
			kube := fake.NewSimpleClientset(job)
			store := taskrun.NewMemoryStore()
			if tt.state != "" {
				require.NoError(t, store.Save(ctx, &taskrun.TaskRun{ID: "tr-1", JobName: job.Name, State: tt.state}))
			}
			r := NewReconciler(&config.Config{}, slog.Default(), WithK8sClient(kube),
				WithNamespace(job.Namespace), WithTaskRunStore(store), WithTicketing(newMockTicketing(nil)))

			require.NoError(t, r.reconcileOnce(ctx))

			got, err := kube.BatchV1().Jobs(job.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantTTL {
				require.NotNil(t, got.Spec.TTLSecondsAfterFinished)
				require.EqualValues(t, 3600, *got.Spec.TTLSecondsAfterFinished)
			} else {
				require.Nil(t, got.Spec.TTLSecondsAfterFinished)
			}
		})
	}
}
