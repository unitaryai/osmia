package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func TestMergeReleaseOriginRetriesSCMFailures(t *testing.T) {
	for _, tt := range []struct {
		name          string
		err           error
		retry, merged bool
	}{
		{"not found", &scm.HTTPStatusError{StatusCode: http.StatusNotFound}, false, false},
		{"wrong backend", scm.ErrInvalidPullRequestURL, false, false},
		{"timeout", context.DeadlineExceeded, true, false},
		{"unavailable", &scm.HTTPStatusError{StatusCode: http.StatusServiceUnavailable}, true, false},
		{"rate limited", &scm.HTTPStatusError{StatusCode: http.StatusTooManyRequests}, true, false},
		{"merged during the outage", &scm.HTTPStatusError{StatusCode: http.StatusServiceUnavailable}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.scm.err = tt.err
			store := f.openStore()
			r, poller, tb, stop := f.start(store)
			id := f.finishOriginJob(r, false)
			if !tt.retry {
				run := f.waitForRun(store, id, taskrun.StateSucceeded)
				assert.Empty(t, run.MergeVerificationURL)
				assert.Nil(t, run.VerifiedMergeRequest)
				assert.False(t, poller.IsTracked(releaseRequest))
				return
			}
			require.Eventually(t, func() bool { return f.scm.lookups.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)
			stop()
			pending, err := store.Get(f.ctx, id)
			require.NoError(t, err)
			assert.Equal(t, taskrun.StateRunning, pending.State)
			assert.Equal(t, releaseRequest, pending.MergeVerificationURL)
			assert.False(t, poller.IsTracked(releaseRequest))
			assert.Empty(t, tb.markedComplete)
			require.NoError(t, f.jobs().Delete(f.ctx, pending.JobName, metav1.DeleteOptions{}))
			status := openReleaseRequest()
			if tt.merged {
				status.State, status.MergeSHA, status.MergedAt = "merged", releaseSHA, releaseAttemptFinish
			}
			f.scm.set(status)
			store = f.openStore()
			_, poller, tb, stop = f.start(store)
			run := f.waitForRun(store, id, taskrun.StateSucceeded)
			assert.Empty(t, run.MergeVerificationURL)
			if tt.merged {
				assert.Equal(t, 1, f.releaseCreateCount(), "release starts without another SCM poll")
				poller.Poll(f.ctx)
				poller.Poll(f.ctx)
				assert.Equal(t, 1, f.releaseCreateCount())
			}
			stop()
			assert.Equal(t, !tt.merged, poller.IsTracked(releaseRequest))
			assert.Equal(t, []string{"T-1"}, tb.markedComplete)
			if tt.merged {
				f.assertRestoredWatch(false)
				assert.Equal(t, 1, f.releaseCreateCount())
			}
		})
	}
}

func TestMergeReleaseOriginRejectsUnavailableAccess(t *testing.T) {
	for _, tt := range []struct {
		name, reason   string
		backendMissing bool
	}{
		{name: "no backend", reason: "no scm backend available", backendMissing: true},
		{name: "forbidden", reason: "the scm request lookup was rejected with http 403"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			var options []ReconcilerOption
			if tt.backendMissing {
				options = append(options, WithSCMBackend(nil))
			} else {
				f.scm.err = &scm.HTTPStatusError{StatusCode: http.StatusForbidden}
			}
			store := f.openStore()
			r, poller, tb, stop := f.start(store, options...)
			id := f.finishOriginJob(r, false)
			run := f.waitForRun(store, id, taskrun.StateSucceeded)
			f.waitForComment(store, id, 1, false)
			stop()

			assert.Empty(t, run.MergeVerificationURL)
			assert.Nil(t, run.VerifiedMergeRequest)
			assert.False(t, poller.IsTracked(releaseRequest))
			assert.Equal(t, []string{"T-1"}, tb.markedComplete)
			assert.Equal(t, []string{"release not armed: " + tt.reason}, tb.comments["T-1"])
		})
	}
}

func TestMergeReleaseOriginWaitsForTerminationTime(t *testing.T) {
	f := newReleaseFixture(t)
	f.originFinishedAt = time.Time{}
	store := f.openStore()
	r, poller, ticketing, stop := f.start(store)
	id := f.finishOriginJob(r, false)
	require.Eventually(t, func() bool {
		run, err := store.Get(f.ctx, id)
		return err == nil && run.MergeVerificationURL == releaseRequest
	}, 5*time.Second, 5*time.Millisecond)
	stop()
	assert.False(t, poller.IsTracked(releaseRequest))
	assert.Empty(t, ticketing.markedComplete)

	store = f.openStore()
	_, poller, _, stop = f.start(store)
	pending, err := store.Get(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, pending.State)
	assert.Equal(t, releaseRequest, pending.MergeVerificationURL)
	assert.Nil(t, pending.AttemptFinishedAt)
	assert.False(t, poller.IsTracked(releaseRequest))

	pods := f.kube.CoreV1().Pods(releaseNamespace)
	pod, err := pods.Get(f.ctx, "pod-"+id, metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(releaseAttemptFinish)
	_, err = pods.UpdateStatus(f.ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	run := f.waitForRun(store, id, taskrun.StateSucceeded)
	stop()
	require.NotNil(t, run.AttemptFinishedAt)
	assert.True(t, run.AttemptFinishedAt.Equal(releaseAttemptFinish))
	assert.True(t, poller.IsTracked(releaseRequest))
}

func TestMergeReleaseLaunchWithoutJob(t *testing.T) {
	for _, tt := range []struct {
		name        string
		createError error
		restart     bool
	}{
		{"definitive create rejection", apierrors.NewForbidden(batchv1.Resource("jobs"), "release", errors.New("rejected")), false},
		{"transient create error retries in live polling", apierrors.NewServiceUnavailable("unavailable"), false},
		{"transient create error retries on startup", apierrors.NewServiceUnavailable("unavailable"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			var rejected bool
			f.kube.Interface.(*fake.Clientset).PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
				job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
				if strings.HasPrefix(job.Name, "osmia-release-") && !rejected {
					rejected = true
					return true, nil, tt.createError
				}
				return false, nil, nil
			})
			r, poller, tb, stop := f.start(store)
			f.watchOrigin(r, poller)
			f.scm.merge()
			poller.Poll(f.ctx)
			digest := sha256.Sum256([]byte(releaseTestKey))
			id := fmt.Sprintf("release-%x", digest[:24])
			summary := "release job rejected by kubernetes (HTTP 403)"
			if !apierrors.IsForbidden(tt.createError) {
				pending := f.waitForRun(store, id, taskrun.StateLaunching)
				assert.True(t, f.clock.Now().Equal(pending.MergeRelease.ClaimedAt))
				f.clock.Step(10*time.Minute - time.Nanosecond)
				r.pollMergeReleaseWork(f.ctx)
				f.waitForRun(store, id, taskrun.StateLaunching)
				if tt.restart {
					stop()
				}
				f.clock.Step(time.Nanosecond)
				if tt.restart {
					store = f.openStore()
					_, _, _, stop = f.start(store)
				}
				resumed := f.waitForRun(store, id, taskrun.StateRunning)
				stop()
				assert.Equal(t, pending.JobName, resumed.JobName)
				assert.Equal(t, 2, f.releaseCreateCount())
				f.releaseJob()
				return
			}
			f.waitForRun(store, id, taskrun.StateFailed)
			f.waitForComment(store, id, 1, false)
			stop()
			f.assertTicketComment(tb, summary)
			assert.Equal(t, 1, f.releaseCreateCount())
			require.Len(t, f.listJobs(), 1)
		})
	}
}

func TestMergeReleaseRecoversAfterLostCreateResponse(t *testing.T) {
	f := newReleaseFixture(t)
	f.resultLog = `{"type":"result","success":true,"summary":"released"}`
	kube := f.kube.Interface.(*fake.Clientset)
	kube.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		if !strings.HasPrefix(job.Name, "osmia-release-") {
			return false, nil, nil
		}
		job.UID = "accepted-release-job"
		if err := kube.Tracker().Create(action.GetResource(), job, action.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, context.DeadlineExceeded
	})
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	f.watchOrigin(r, poller)
	stop()

	f.scm.merge()
	poller.Poll(f.ctx)
	job := f.releaseJob()
	id := job.Labels[jobbuilder.LabelTaskRunID]
	f.waitForRun(store, id, taskrun.StateLaunching)
	assert.Contains(t, job.Finalizers, mergeReleaseJobFinalizer)

	store = f.openStore()
	_, poller, tickets, stop := f.start(store)
	poller.Poll(f.ctx)
	f.waitForRun(store, id, taskrun.StateRunning)
	completeReleaseTestJob(t, f.kube, job, "release-pod", releaseAttemptFinish)
	f.waitForRun(store, id, taskrun.StateSucceeded)
	f.waitForComment(store, id, 1, false)
	stop()

	f.assertTicketComment(tickets, "released")
	assert.Equal(t, 1, f.releaseCreateCount())
	assert.NotContains(t, f.releaseJob().Finalizers, mergeReleaseJobFinalizer)
}

func TestMergeReleaseCommentDelivery(t *testing.T) {
	for _, tt := range []struct {
		name     string
		rejected bool
	}{
		{"accepted with interrupted acknowledgement", false},
		{"permanently rejected", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			var logs bytes.Buffer
			f.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
			store := f.openStore()
			run := taskrun.New("comment-origin", releaseTestKey, "T-1", command.Name)
			run.State, run.MaxRetries = taskrun.StateSucceeded, 0
			queueMergeReleaseComment(run, releaseTestKey, "released")
			require.NoError(t, store.Save(f.ctx, run))
			wrapped := &interruptedMergeReleaseStore{TaskRunStore: store}
			if tt.rejected {
				f.commentError = errors.New("ticketing rejected the comment")
			} else {
				wrapped.interruptAck.Store(true)
			}
			r, _, tb, stop := f.start(wrapped)
			first := f.waitForComment(store, run.ID, 1, true)
			require.NotNil(t, first.CommentNextAttemptAt)
			if !tt.rejected {
				require.True(t, wrapped.ackFailed.Load())
				stop()
				f.assertTicketComment(tb, "released")
				store = f.openStore()
				r, _, tb, stop = f.start(store)
				assert.EqualValues(t, 1, f.posts.Load())
			}

			limit := 2
			if tt.rejected {
				limit = 5
			}
			delay := 4 * time.Second
			for n := 2; n <= limit; n++ {
				before, err := store.Get(f.ctx, run.ID)
				require.NoError(t, err)
				assert.Equal(t, delay, before.CommentNextAttemptAt.Sub(f.clock.Now()))
				f.clock.Step(delay - time.Nanosecond)
				r.pollMergeReleaseWork(f.ctx)
				assert.EqualValues(t, n-1, f.posts.Load())
				f.clock.Step(time.Nanosecond)
				f.waitForComment(store, run.ID, n, n < limit)
				delay *= 2
			}
			f.clock.Step(time.Hour)
			r.pollMergeReleaseWork(f.ctx)
			stop()
			assert.EqualValues(t, limit, f.posts.Load())
			if tt.rejected {
				assert.Empty(t, tb.comments)
				assert.Contains(t, logs.String(), "release_key="+releaseTestKey)
			} else {
				f.assertTicketComment(tb, "released")
			}
		})
	}
}

func TestMergeReleaseKeysSeparateConfiguredInstances(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	for _, baseURL := range []string{"https://SCM.EXAMPLE:443/api/v4/", "https://scm.example/other/api/v4"} {
		// Let the first release clear the story before the next SCM instance opens it.
		runs, err := store.ListByTicketID(f.ctx, "T-1")
		require.NoError(t, err)
		for _, run := range runs {
			if run.MergeRelease != nil {
				require.NoError(t, run.Transition(taskrun.StateSucceeded))
				require.NoError(t, store.Save(f.ctx, run))
			}
		}
		f.scm.baseURL = baseURL
		f.scm.set(openReleaseRequest())
		r, poller, _, stop := f.start(store)
		f.watchOrigin(r, poller)
		f.scm.merge()
		poller.Poll(f.ctx)
		stop()
	}
	assert.Equal(t, 2, f.releaseCreateCount())
	runs, err := store.ListByTicketID(f.ctx, "T-1")
	require.NoError(t, err)
	var keys []string
	for _, run := range runs {
		if run.MergeRelease != nil {
			keys = append(keys, run.IdempotencyKey)
		}
	}
	assert.ElementsMatch(t, []string{releaseTestKey, "gitlab/https://scm.example/other/api/v4/12/!42@" + releaseSHA}, keys)
}

func TestMergeReleaseCreatesJobWhenWatchCloseFails(t *testing.T) {
	f := newReleaseFixture(t)
	store := &interruptedMergeReleaseStore{TaskRunStore: f.openStore()}
	store.blockWatchClose.Store(true)
	r, poller, _, stop := f.start(store)
	id := f.watchOrigin(r, poller)
	f.scm.merge()
	poller.Poll(f.ctx)
	assert.Equal(t, 1, f.releaseCreateCount())
	run, err := store.Get(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, taskrun.MergeReleasePending, run.MergeReleaseWatch)

	store.blockWatchClose.Store(false)
	poller.Poll(f.ctx)
	stop()
	run, err = store.Get(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, taskrun.MergeReleaseClosed, run.MergeReleaseWatch)
	assert.Equal(t, 1, f.releaseCreateCount())
}

func TestMergeReleaseCreatesJobWhenLaunchUpdateFails(t *testing.T) {
	f := newReleaseFixture(t)
	store := &interruptedMergeReleaseStore{TaskRunStore: f.openStore()}
	store.blockLaunchWrite.Store(true)
	r, poller, _, stop := f.start(store)
	f.watchOrigin(r, poller)
	f.scm.merge()
	poller.Poll(f.ctx)
	job := f.releaseJob()
	id := job.Labels[jobbuilder.LabelTaskRunID]
	f.waitForRun(store, id, taskrun.StateLaunching)

	store.blockLaunchWrite.Store(false)
	f.waitForRun(store, id, taskrun.StateRunning)
	stop()
	assert.Equal(t, 1, f.releaseCreateCount())
	assert.Equal(t, job.UID, f.releaseJob().UID)
}

func TestMergeReleaseSubmissionExpiresWhileClaimantPaused(t *testing.T) {
	for _, tt := range []struct {
		name         string
		pause        time.Duration
		state        taskrun.State
		claimChanged bool
	}{
		{"submission deadline reached while still launching", 9 * time.Minute, taskrun.StateLaunching, false},
		{"recovery renewed the claim", 10 * time.Minute, taskrun.StateRunning, false},
		{"stored claim changed before the deadline", time.Minute, taskrun.StateLaunching, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := &pausedMergeReleaseClaimStore{
				TaskRunStore: f.openStore(), inserted: make(chan string, 1), resume: make(chan struct{}),
			}
			r, poller, _, stop := f.start(store)
			f.watchOrigin(r, poller)
			stop()
			f.scm.merge()

			pollDone := make(chan struct{})
			go func() {
				defer close(pollDone)
				poller.Poll(f.ctx)
			}()
			var once sync.Once
			resume := func() {
				once.Do(func() { close(store.resume) })
				<-pollDone
			}
			defer resume()
			var id string
			select {
			case id = <-store.inserted:
			case <-time.After(5 * time.Second):
				t.Fatal("release claim was not inserted")
			}
			f.waitForRun(store, id, taskrun.StateLaunching)
			f.clock.Step(tt.pause)
			if tt.claimChanged {
				_, err := store.UpdateIfState(f.ctx, id, taskrun.StateLaunching, func(run *taskrun.TaskRun) (bool, error) {
					run.MergeRelease.ClaimedAt = f.clock.Now()
					return true, nil
				})
				require.NoError(t, err)
			}
			var wantCreates int
			if tt.state == taskrun.StateRunning {
				secondStore := f.openStore()
				_, _, _, stopSecond := f.start(secondStore)
				f.waitForRun(secondStore, id, taskrun.StateRunning)
				stopSecond()
				wantCreates = 1
			}
			f.waitForRun(store, id, tt.state)

			resume()
			assert.Equal(t, wantCreates, f.releaseCreateCount())
			f.waitForRun(store, id, tt.state)
		})
	}
}

func TestMergeReleaseCreateHasShortRequestTimeout(t *testing.T) {
	for _, tt := range []struct {
		name     string
		claimAge time.Duration
	}{
		{"fresh claim uses the request timeout", 0},
		{"older claim uses the earlier submission deadline", 9*time.Minute - 3500*time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			r, poller, _, stop := f.start(store)
			f.watchOrigin(r, poller)
			stop()

			claimTime := time.Now().Add(-tt.claimAge)
			f.clock.SetTime(claimTime)
			var deadline time.Time
			var remaining time.Duration
			client := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, http.MethodPost, req.Method)
				var ok bool
				deadline, ok = req.Context().Deadline()
				assert.True(t, ok)
				remaining = time.Until(deadline)
				return commandAPIResponse(http.StatusForbidden, "application/json",
					`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`), nil
			})
			r.k8sClient = kubernetes.NewForConfigOrDie(&rest.Config{
				Host: "https://kubernetes.example", Transport: client.Transport,
			})
			f.scm.merge()
			poller.Poll(f.ctx)

			assert.Positive(t, remaining)
			assert.LessOrEqual(t, remaining, 4*time.Second)
			if tt.claimAge > 0 {
				assert.True(t, deadline.Equal(claimTime.Add(9*time.Minute)))
			}
		})
	}
}

func TestMergeReleaseRetriesTransientClaimRead(t *testing.T) {
	f := newReleaseFixture(t)
	store := &transientMergeReleaseReadStore{TaskRunStore: f.openStore()}
	r, poller, _, stop := f.start(store)
	f.watchOrigin(r, poller)
	stop()
	f.scm.merge()

	poller.Poll(f.ctx)
	assert.Equal(t, 2, store.releaseReads)
	assert.Equal(t, 1, f.releaseCreateCount())
}

type transientMergeReleaseReadStore struct {
	taskrun.TaskRunStore
	releaseReads int
}

func (s *transientMergeReleaseReadStore) Get(ctx context.Context, id string) (*taskrun.TaskRun, error) {
	if strings.HasPrefix(id, "release-") {
		s.releaseReads++
		if s.releaseReads == 1 {
			return nil, errors.New("temporarily unavailable")
		}
	}
	return s.TaskRunStore.Get(ctx, id)
}

type pausedMergeReleaseClaimStore struct {
	taskrun.TaskRunStore
	inserted chan string
	resume   chan struct{}
}

func (s *pausedMergeReleaseClaimStore) UpdateMergeReleaseTrain(ctx context.Context, destination taskrun.MergeReleaseDestination, maxActive int, update taskrun.MergeReleaseTrainUpdate) error {
	var claim *taskrun.TaskRun
	err := s.TaskRunStore.UpdateMergeReleaseTrain(ctx, destination, maxActive, func(runs []*taskrun.TaskRun) ([]*taskrun.TaskRun, *taskrun.TaskRun, error) {
		origins, release, err := update(runs)
		claim = release
		return origins, release, err
	})
	if err == nil && claim != nil {
		s.inserted <- claim.ID
		<-s.resume
	}
	return err
}
