package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func TestReleaseTrainWaitsForPodsOfMissingJob(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("job name reused %t", replaced), func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			next := f.watchTrainOrigin(r, poller, 43, 12, "main")
			f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
			job := f.waitForTrainJob(store, first, taskrun.StateRunning)
			f.mergeTrainRequest(poller, &next, releaseAttemptFinish.Add(time.Minute))
			stop()

			id := job.Labels[jobbuilder.LabelTaskRunID]
			pods := f.kube.CoreV1().Pods(job.Namespace)
			pod, err := pods.Create(f.ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "still-running", Labels: job.Spec.Template.Labels},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			if replaced {
				job.Labels[jobbuilder.LabelTaskRunID] = "different-run"
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				_, err = f.jobs().Update(f.ctx, &job, metav1.UpdateOptions{})
				require.NoError(t, err)
				r.checkRunningJobs(f.ctx)
				run, err := store.Get(f.ctx, id)
				require.NoError(t, err)
				require.Equal(t, taskrun.StateRunning, run.State)
			} else {
				require.NoError(t, f.jobs().Delete(f.ctx, job.Name, metav1.DeleteOptions{}))
			}

			store = f.openStore()
			f.start(store)
			run, err := store.Get(f.ctx, id)
			require.NoError(t, err)
			require.Equal(t, taskrun.StateRunning, run.State)
			require.Equal(t, 1, f.releaseCreateCount())

			pod.Status.Phase = corev1.PodFailed
			_, err = pods.UpdateStatus(f.ctx, pod, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.waitForRun(store, id, taskrun.StateFailed)
			f.waitForTrainJob(store, next, taskrun.StateRunning)
			assert.Equal(t, 2, f.releaseCreateCount())
		})
	}
}

func TestReleaseRecoveryLeavesSQLiteAvailableDuringKubernetesLookup(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	f.watchOrigin(r, poller)
	f.scm.merge()
	poller.Poll(f.ctx)
	job := f.releaseJob()
	id := job.Labels[jobbuilder.LabelTaskRunID]
	f.waitForRun(store, id, taskrun.StateRunning)
	stop()
	require.NoError(t, f.jobs().Delete(f.ctx, job.Name, metav1.DeleteOptions{}))

	kube := f.kube.Interface.(*fake.Clientset)
	for _, tt := range []struct{ verb, resource string }{{"get", "jobs"}, {"list", "pods"}} {
		kube.PrependReactor(tt.verb, tt.resource, func(ktesting.Action) (bool, runtime.Object, error) {
			ctx, cancel := context.WithTimeout(f.ctx, 100*time.Millisecond)
			defer cancel()
			_, err := store.Get(ctx, id)
			assert.NoError(t, err, "reading SQLite during Kubernetes %s %s", tt.verb, tt.resource)
			return false, nil, nil
		})
	}
	run, err := store.Get(f.ctx, id)
	require.NoError(t, err)
	require.NoError(t, r.restoreMergeRelease(f.ctx, run))
	run, err = store.Get(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateFailed, run.State)
}

func TestReleaseTrainRejectsClaimWithoutMergeTime(t *testing.T) {
	f := newReleaseFixture(t)
	f.resultLog = `{"type":"result","success":true,"summary":"released"}`
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	first := f.watchTrainOrigin(r, poller, 42, 12, "main")
	next := f.watchTrainOrigin(r, poller, 43, 12, "main")
	f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
	job := f.waitForTrainJob(store, first, taskrun.StateRunning)
	completeReleaseTestJob(t, f.kube, job, "release-pod", releaseAttemptFinish)
	id := job.Labels[jobbuilder.LabelTaskRunID]
	f.waitForRun(store, id, taskrun.StateSucceeded)
	stop()
	f.mutateTrainRow("UPDATE task_runs SET content_json = json_remove(content_json, '$.merge_release.merged_at') WHERE id = ?", id)

	f.mergeTrainRequest(poller, &next, releaseAttemptFinish.Add(time.Minute))
	assert.Equal(t, 1, f.releaseCreateCount())
	_, err := store.Get(f.ctx, id)
	assert.Error(t, err)
}

func TestReleaseTrainIgnoresUnscopedClaim(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	first := f.watchTrainOrigin(r, poller, 42, 12, "main")
	other := f.watchTrainOrigin(r, poller, 43, 13, "main")
	f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
	job := f.waitForTrainJob(store, first, taskrun.StateRunning)
	stop()
	f.mutateTrainRow("UPDATE task_runs SET content_json = json_remove(content_json, '$.merge_release.request.target_branch') WHERE id = ?", job.Labels[jobbuilder.LabelTaskRunID])

	f.mergeTrainRequest(poller, &other, releaseAttemptFinish)
	f.waitForTrainJob(store, other, taskrun.StateRunning)
	assert.Equal(t, 2, f.releaseCreateCount())
}

func TestReleaseNoteRequiresOsmiaAuthor(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, _, _, stop := f.start(store)
	stop()
	run := pendingReleaseNote()
	require.NoError(t, store.Save(f.ctx, run))
	f.scm.otherNotes = []scm.ReviewComment{{
		Author: "another-user",
		Body:   fmt.Sprintf("<!-- osmia-release:%x -->", sha256.Sum256([]byte(run.CommentReleaseKey))),
	}}

	r.pollMergeReleaseWork(f.ctx)

	require.Len(t, f.scm.comments[releaseRequest], 1)
	f.waitForComment(store, run.ID, 1, false)
}

func TestReleaseNoteSkipsMissingVerifiedRequest(t *testing.T) {
	f := newReleaseFixture(t)
	var logs bytes.Buffer
	f.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	store := f.openStore()
	r, _, _, stop := f.start(store)
	stop()
	run := pendingReleaseNote()
	run.VerifiedMergeRequest = nil
	require.NoError(t, store.Save(f.ctx, run))

	require.NotPanics(t, func() { r.pollMergeReleaseWork(f.ctx) })
	f.waitForComment(store, run.ID, 0, true)
	assert.Contains(t, logs.String(), run.ID)
	assert.Empty(t, f.scm.comments)
}

func TestReleaseNoteListAndPostHaveSeparateDeadlines(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, _, _, stop := f.start(store)
	stop()
	run := pendingReleaseNote()
	require.NoError(t, store.Save(f.ctx, run))
	var listDeadline, postDeadline time.Time
	f.scm.beforeListNotes = func(ctx context.Context) { listDeadline, _ = ctx.Deadline() }
	f.scm.beforePostNote = func(ctx context.Context) { postDeadline, _ = ctx.Deadline() }

	r.pollMergeReleaseWork(f.ctx)

	require.False(t, listDeadline.IsZero())
	assert.True(t, postDeadline.After(listDeadline), "posting must receive its own deadline")
	f.waitForComment(store, run.ID, 1, false)
}

func pendingReleaseNote() *taskrun.TaskRun {
	run := taskrun.New("origin-note", "note", "T-1", command.Name)
	run.State = taskrun.StateSucceeded
	run.VerifiedMergeRequest = &taskrun.VerifiedMergeRequest{
		URL: releaseRequest, Backend: "gitlab", Instance: "https://scm.example/api/v4", ProjectID: 12, Number: 42, TargetBranch: "main",
	}
	run.CommentOnMergeRequest = true
	queueMergeReleaseComment(run, releaseTestKey, "included in newer release")
	return run
}
