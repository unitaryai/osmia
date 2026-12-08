package controller

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestReleaseTrainRecoversClaimBeforeCreate(t *testing.T) {
	for _, scenario := range []struct {
		name                       string
		newerQueued, alreadyExists bool
	}{
		{name: "newest missing job"},
		{name: "superseded claim", newerQueued: true},
		{name: "adopts job created between lookup and retry", alreadyExists: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := &pausedMergeReleaseClaimStore{TaskRunStore: f.openStore(), inserted: make(chan string, 1), resume: make(chan struct{})}
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			next := f.watchTrainOrigin(r, poller, 43, 12, "main")
			stop()
			f.setTrainMerge(&first, releaseAttemptFinish)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				poller.Poll(ctx)
			}()
			defer func() {
				cancel()
				close(store.resume)
				<-done
			}()
			var id string
			select {
			case id = <-store.inserted:
			case <-time.After(5 * time.Second):
				t.Fatal("release claim was not committed")
			}
			cancel()
			if scenario.newerQueued {
				f.mergeTrainRequest(poller, &next, releaseAttemptFinish.Add(time.Minute))
			}
			require.Zero(t, f.releaseCreateCount())
			f.clock.Step(10 * time.Minute)
			if scenario.alreadyExists {
				kube := f.kube.Interface.(*fake.Clientset)
				kube.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
					job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
					if err := kube.Tracker().Create(action.GetResource(), job, action.GetNamespace()); err != nil {
						return true, nil, err
					}
					return true, nil, apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
				})
			}

			reopened := f.openStore()
			f.start(reopened)
			if scenario.newerQueued {
				f.waitForRun(reopened, id, taskrun.StateFailed)
				f.waitForTrainJob(reopened, next, taskrun.StateRunning)
				f.assertTrainComment(first, next, "ships in the release")
			} else {
				job := f.waitForTrainJob(reopened, first, taskrun.StateRunning)
				assert.Equal(t, id, job.Labels[jobbuilder.LabelTaskRunID])
			}
			assert.Equal(t, 1, f.releaseCreateCount())
		})
	}
}

func TestReleaseTrainRecoversExpiredClaimWhenNewerLegacyStoryHasNoKey(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		deleted bool
		watch   taskrun.MergeReleaseWatch
	}{
		{name: "deleted story", deleted: true, watch: taskrun.MergeReleaseClosed},
		{name: "empty concurrency field", watch: taskrun.MergeReleasePending},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.cfg.GuardRails.MaxConcurrentJobs = 1
			f.cfg.Concurrency.KeyFrom = &config.ConcurrencyKeySource{CustomField: "Use Case"}
			store := f.openStore()
			newest := saveObservedReleaseOrigin(t, store)
			older := *newest
			older.ID, older.IdempotencyKey, older.TicketID = "older", "older", "41"
			older.ConcurrencyKey = "shared"
			older.ObservedMerge = &taskrun.ObservedMerge{SHA: "older-sha", MergedAt: releaseAttemptFinish.Add(-time.Minute)}
			require.NoError(t, store.Save(f.ctx, &older))

			reopened := f.openStore()
			var backend ticketing.Backend = fetchingShortcut{newMockTicketing(nil), ""}
			if scenario.deleted {
				backend = recoveryKeyLookup{newMockTicketing(nil), func(context.Context) error {
					return ticketing.HTTPStatusError(http.StatusNotFound)
				}}
			}
			r := NewReconciler(f.cfg, testLogger(), WithTaskRunStore(reopened), WithK8sClient(f.kube),
				WithNamespace(releaseNamespace), WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)),
				WithSCMBackend(f.scm), WithTicketing(backend))
			r.mergeReleaseClock = f.clock
			claim, err := r.newMergeReleaseClaim(&older, observedReleaseKey(&older))
			require.NoError(t, err)
			claimed, err := store.Claim(f.ctx, claim, 1)
			require.NoError(t, err)
			require.True(t, claimed)
			f.clock.Step(10 * time.Minute)

			require.True(t, r.recoverJobs(f.ctx))
			r.pollMergeReleaseWork(f.ctx)

			saved, err := reopened.Get(f.ctx, claim.ID)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateRunning, saved.State)
			assert.True(t, saved.MergeRelease.ClaimedAt.After(claim.MergeRelease.ClaimedAt))
			queued, err := reopened.Get(f.ctx, newest.ID)
			require.NoError(t, err)
			assert.Equal(t, scenario.watch, queued.MergeReleaseWatch)
			assert.Equal(t, 1, f.releaseCreateCount())
		})
	}
}

func TestReleaseTrainReadsIncompleteRows(t *testing.T) {
	for _, variant := range []string{"missing active origin", "missing terminal origin", "unreadable origin", "unreadable release"} {
		t.Run(variant, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.resultLog = `{"type":"result","success":true,"summary":"released"}`
			var log bytes.Buffer
			if variant == "unreadable release" {
				f.logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelError}))
			}
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			late := f.watchTrainOrigin(r, poller, 43, 12, "main")
			f.mergeTrainRequest(poller, &first, releaseAttemptFinish.Add(time.Minute))
			active := f.waitForTrainJob(store, first, taskrun.StateRunning)
			id := active.Labels[jobbuilder.LabelTaskRunID]
			run := f.waitForRun(store, id, taskrun.StateRunning)
			if variant == "missing terminal origin" {
				completeReleaseTestJob(t, f.kube, active, "release-pod", releaseAttemptFinish)
				f.waitForRun(store, id, taskrun.StateSucceeded)
			}
			stop()
			switch variant {
			case "unreadable origin":
				f.mutateTrainRow("UPDATE task_runs SET content_json = json_set(content_json, '$.observed_merge.merged_at', 'invalid') WHERE id = ?", run.MergeRelease.OriginID)
			case "unreadable release":
				f.mutateTrainRow("UPDATE task_runs SET content_json = json_set(content_json, '$.merge_release.claimed_at', 'invalid') WHERE id = ?", id)
			default:
				f.mutateTrainRow("DELETE FROM task_runs WHERE id = ?", run.MergeRelease.OriginID)
			}

			if variant == "unreadable origin" {
				assert.NotPanics(t, func() { f.mergeTrainRequest(poller, &late, releaseAttemptFinish) })
			} else {
				f.mergeTrainRequest(poller, &late, releaseAttemptFinish)
			}
			assert.Equal(t, 1, f.releaseCreateCount())
			if variant == "missing terminal origin" {
				f.assertTrainComment(late, first, "already contains")
			} else if variant == "unreadable release" {
				assert.Contains(t, log.String(), "unreadable release")
			}
		})
	}
}

func TestReleaseTrainRecoversLateRunningRows(t *testing.T) {
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprintf("job finished %t", finish), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.resultLog = `{"type":"result","success":true,"summary":"released"}`
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			first := f.watchTrainOrigin(r, poller, 42, 12, "main")
			next := f.watchTrainOrigin(r, poller, 43, 12, "main")
			stop()
			secondStore := f.openStore()
			_, _, _, _ = f.start(secondStore)
			f.mergeTrainRequest(poller, &first, releaseAttemptFinish)
			job := f.waitForTrainJob(store, first, taskrun.StateRunning)
			f.mergeTrainRequest(poller, &next, releaseAttemptFinish.Add(time.Minute))
			require.Equal(t, 1, f.releaseCreateCount())

			want := taskrun.StateFailed
			if finish {
				want = taskrun.StateSucceeded
				completeReleaseTestJob(t, f.kube, job, "release-pod", releaseAttemptFinish)
			} else {
				require.NoError(t, f.jobs().Delete(f.ctx, job.Name, metav1.DeleteOptions{}))
			}
			f.waitForRun(secondStore, job.Labels[jobbuilder.LabelTaskRunID], want)
			f.waitForTrainJob(secondStore, next, taskrun.StateRunning)
			assert.Equal(t, 2, f.releaseCreateCount())
		})
	}
}

func TestReleaseTrainPersistsValidMergeAlongsideRejectedObservation(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	active := f.watchTrainOrigin(r, poller, 42, 12, "main")
	valid := f.watchTrainOrigin(r, poller, 43, 12, "main")
	invalid := f.watchTrainOrigin(r, poller, 44, 12, "main")
	f.mergeTrainRequest(poller, &active, releaseAttemptFinish)
	f.setTrainMerge(&valid, releaseAttemptFinish.Add(time.Minute))
	f.setTrainMerge(&invalid, releaseAttemptFinish.Add(2*time.Minute))
	invalid.MergeSHA = ""
	f.scm.setRequest(invalid)
	origin, ok := r.GetTaskRun("T-43-1")
	require.True(t, ok)
	stop()

	poller.Poll(f.ctx)
	queued, err := store.Get(f.ctx, origin.ID)
	require.NoError(t, err)
	require.NotNil(t, queued.ObservedMerge)
	assert.Equal(t, valid.MergeSHA, queued.ObservedMerge.SHA)
	assert.True(t, poller.IsTracked(invalid.URL))
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestReleaseTrainRecoversMergeNote(t *testing.T) {
	for _, lostResponse := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost post response %t", lostResponse), func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			newer := f.watchTrainOrigin(r, poller, 42, 12, "main")
			older := f.watchTrainOrigin(r, poller, 43, 12, "main")
			origin, ok := r.GetTaskRun("T-43-1")
			require.True(t, ok)
			f.mergeTrainRequest(poller, &newer, releaseAttemptFinish.Add(time.Minute))
			stop()
			f.scm.mu.Lock()
			f.scm.noteError, f.scm.acceptNote = context.DeadlineExceeded, lostResponse
			f.scm.mu.Unlock()
			f.mergeTrainRequest(poller, &older, releaseAttemptFinish)
			for i := 1; i <= 6; i++ {
				pending := f.waitForComment(store, origin.ID, i, true)
				require.NotNil(t, pending.CommentNextAttemptAt)
				if lostResponse || i == 6 {
					break
				}
				f.clock.SetTime(*pending.CommentNextAttemptAt)
				r.pollMergeReleaseWork(f.ctx)
			}
			f.scm.mu.Lock()
			f.scm.noteError = nil
			f.scm.mu.Unlock()
			f.clock.Step(time.Hour)
			store = f.openStore()
			f.start(store)
			f.assertTrainComment(older, newer, "already contains")
			run, err := store.Get(f.ctx, origin.ID)
			require.NoError(t, err)
			assert.Empty(t, run.CommentPending)
		})
	}
}

func TestReleaseTrainDuplicateOriginsShareOneNote(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	newer := f.watchTrainOrigin(r, poller, 42, 12, "main")
	older := f.watchTrainOrigin(r, poller, 43, 12, "main")
	origin, ok := r.GetTaskRun("T-43-1")
	require.True(t, ok)
	f.mergeTrainRequest(poller, &newer, releaseAttemptFinish.Add(time.Minute))
	stop()
	duplicate := *f.waitForRun(store, origin.ID, taskrun.StateSucceeded)
	duplicate.ID += "-duplicate"
	require.NoError(t, store.Save(f.ctx, &duplicate))
	_, poller, _, stop = f.start(f.openStore())
	stop()

	f.mergeTrainRequest(poller, &older, releaseAttemptFinish)
	f.assertTrainComment(older, newer, "already contains")
	closed, err := store.Get(f.ctx, duplicate.ID)
	require.NoError(t, err)
	assert.Equal(t, taskrun.MergeReleaseClosed, closed.MergeReleaseWatch)
}

func (f *releaseFixture) mutateTrainRow(query, id string) {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.db)
	require.NoError(f.t, err)
	defer func() { _ = db.Close() }()
	result, err := db.ExecContext(f.ctx, query, id)
	require.NoError(f.t, err)
	count, err := result.RowsAffected()
	require.NoError(f.t, err)
	require.EqualValues(f.t, 1, count)
}
