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
	"sync/atomic"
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

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func TestMergeReleaseOriginRetriesSCMFailures(t *testing.T) {
	for _, tt := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"not found", &scm.HTTPStatusError{StatusCode: http.StatusNotFound}, false},
		{"wrong backend", scm.ErrInvalidPullRequestURL, false},
		{"timeout", context.DeadlineExceeded, true},
		{"unavailable", &scm.HTTPStatusError{StatusCode: http.StatusServiceUnavailable}, true},
		{"rate limited", &scm.HTTPStatusError{StatusCode: http.StatusTooManyRequests}, true},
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
			f.scm.set(openReleaseRequest())
			store = f.openStore()
			_, poller, tb, stop = f.start(store)
			run := f.waitForRun(store, id, taskrun.StateSucceeded)
			stop()
			assert.Empty(t, run.MergeVerificationURL)
			assert.True(t, poller.IsTracked(releaseRequest))
			assert.Equal(t, []string{"T-1"}, tb.markedComplete)
		})
	}
}

func TestMergeReleaseLaunchWithoutJob(t *testing.T) {
	for _, tt := range []struct {
		name        string
		createError error
		restart     bool
	}{
		{"definitive create rejection", apierrors.NewForbidden(batchv1.Resource("jobs"), "release", errors.New("rejected")), false},
		{"transient create error expires in live polling", apierrors.NewServiceUnavailable("unavailable"), false},
		{"transient create error expires on startup", apierrors.NewServiceUnavailable("unavailable"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			store := f.openStore()
			f.kube.Interface.(*fake.Clientset).PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
				job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
				if strings.HasPrefix(job.Name, "osmia-release-") {
					return true, nil, tt.createError
				}
				return false, nil, nil
			})
			r, poller, tb, stop := f.start(store)
			f.finishOriginJob(r, false)
			require.Eventually(t, func() bool { return poller.IsTracked(releaseRequest) }, 5*time.Second, 5*time.Millisecond)
			status := openReleaseRequest()
			status.State, status.MergeSHA = "merged", releaseSHA
			f.scm.set(status)
			poller.Poll(f.ctx)
			digest := sha256.Sum256([]byte(releaseTestKey))
			id := fmt.Sprintf("release-%x", digest[:24])
			summary := "release job rejected by kubernetes (HTTP 403)"
			if !apierrors.IsForbidden(tt.createError) {
				summary = "release state unknown: check by hand"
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
					_, _, tb, stop = f.start(store)
				}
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
			run := taskrun.New("release-comment", releaseTestKey, "T-1", command.Name)
			run.State, run.MaxRetries = taskrun.StateSucceeded, 0
			run.MergeRelease = &taskrun.MergeRelease{RequestURL: releaseRequest, SHA: releaseSHA}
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
				assert.Contains(t, logs.String(), "level=ERROR")
				assert.Contains(t, logs.String(), "merge release comment delivery exhausted")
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
	for _, baseURL := range []string{"https://SCM.EXAMPLE:443/api/v4", "https://scm.example:8443/api/v4"} {
		f.scm.baseURL = baseURL
		f.scm.set(openReleaseRequest())
		r, poller, _, stop := f.start(store)
		f.finishOriginJob(r, false)
		require.Eventually(t, func() bool { return poller.IsTracked(releaseRequest) }, 5*time.Second, 5*time.Millisecond)
		status := openReleaseRequest()
		status.State, status.MergeSHA = "merged", releaseSHA
		f.scm.set(status)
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
	assert.ElementsMatch(t, []string{releaseTestKey, "gitlab/https://scm.example:8443/12/!42@" + releaseSHA}, keys)
}

func TestMergeReleaseStartupSkipsDeliveredTerminalRuns(t *testing.T) {
	f := newReleaseFixture(t)
	store := f.openStore()
	origin := taskrun.New("origin", "ticket-attempt", "T-1", command.Name)
	origin.State, origin.MergeReleaseWatch = taskrun.StateSucceeded, taskrun.MergeReleaseClosed
	require.NoError(t, store.Save(f.ctx, origin))
	run := taskrun.New("release-delivered", releaseTestKey, "T-1", command.Name)
	run.State, run.MaxRetries = taskrun.StateSucceeded, 0
	run.MergeRelease = &taskrun.MergeRelease{OriginID: origin.ID}
	require.NoError(t, store.Save(f.ctx, run))
	spy := &releaseRecoveryStoreSpy{TaskRunStore: store}
	_, _, _, stop := f.start(spy)
	stop()
	assert.Zero(t, spy.reads.Load())
	assert.Zero(t, spy.updates.Load())
}

type releaseRecoveryStoreSpy struct {
	taskrun.TaskRunStore
	reads, updates atomic.Int32
}

func (s *releaseRecoveryStoreSpy) Get(ctx context.Context, id string) (*taskrun.TaskRun, error) {
	s.reads.Add(1)
	return s.TaskRunStore.Get(ctx, id)
}

func (s *releaseRecoveryStoreSpy) UpdateIfState(ctx context.Context, id string, state taskrun.State, update func(*taskrun.TaskRun) (bool, error)) (*taskrun.TaskRun, error) {
	s.updates.Add(1)
	return s.TaskRunStore.UpdateIfState(ctx, id, state, update)
}
