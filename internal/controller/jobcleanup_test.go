package controller

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
)

func TestReconcileCleansUpSettledTaskRunJobs(t *testing.T) {
	tests := []struct {
		name      string
		run       taskrun.TaskRun
		condition batchv1.JobConditionType
		wantTTL   bool
	}{
		{"completed", taskrun.TaskRun{State: taskrun.StateSucceeded}, batchv1.JobComplete, true},
		{"failed", taskrun.TaskRun{State: taskrun.StateFailed}, batchv1.JobFailed, true},
		{"outcome awaiting recovery", taskrun.TaskRun{State: taskrun.StateRunning}, batchv1.JobComplete, false},
		{"outcome awaiting approval", taskrun.TaskRun{State: taskrun.StateNeedsHuman}, batchv1.JobComplete, false},
		{"active job", taskrun.TaskRun{State: taskrun.StateSucceeded}, "", false},
		{"unknown task run", taskrun.TaskRun{}, batchv1.JobComplete, false},
		{
			name:      "pending job",
			run:       taskrun.TaskRun{State: taskrun.StateSucceeded, PendingJobName: "osmia-tr-1-retry"},
			condition: batchv1.JobComplete,
		},
		{
			name:      "pending merge verification",
			run:       taskrun.TaskRun{State: taskrun.StateSucceeded, MergeVerificationURL: "https://example.com/merge-requests/1"},
			condition: batchv1.JobComplete,
		},
		{
			name: "pending release job finaliser",
			run: taskrun.TaskRun{
				State:        taskrun.StateSucceeded,
				MergeRelease: &taskrun.MergeRelease{JobFinalizerPending: true},
			},
			condition: batchv1.JobComplete,
		},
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
			if tt.wantTTL {
				kube.PrependReactor("list", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
					tracker := kube.Tracker()
					resource := action.GetResource()
					snapshot, err := tracker.List(resource, batchv1.SchemeGroupVersion.WithKind("Job"), job.Namespace)
					require.NoError(t, err)

					// Simulate a label added after cleanup has read the Job.
					updated := job.DeepCopy()
					updated.Labels["updated-after-list"] = "true"
					require.NoError(t, tracker.Update(resource, updated, job.Namespace))
					return true, snapshot, nil
				})
			}
			store := taskrun.NewMemoryStore()
			if tt.run.State != "" {
				run := tt.run
				run.ID = "tr-1"
				run.JobName = job.Name
				require.NoError(t, store.Save(ctx, &run))
			}
			r := NewReconciler(&config.Config{}, slog.Default(), WithK8sClient(kube),
				WithNamespace(job.Namespace), WithTaskRunStore(store), WithTicketing(newMockTicketing(nil)))

			require.NoError(t, r.reconcileOnce(ctx))
			for _, action := range kube.Actions() {
				require.False(t, action.Matches("list", "jobs"), "normal reconciliation scanned Jobs for cleanup")
			}

			r.cleanupFinishedJobs(ctx)

			got, err := kube.BatchV1().Jobs(job.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantTTL {
				require.NotNil(t, got.Spec.TTLSecondsAfterFinished)
				require.EqualValues(t, 3600, *got.Spec.TTLSecondsAfterFinished)
				require.Equal(t, "true", got.Labels["updated-after-list"])
			} else {
				require.Nil(t, got.Spec.TTLSecondsAfterFinished)
			}
		})
	}
}
