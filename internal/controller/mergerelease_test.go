package controller

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine/command"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func TestShadowCommandDoesNotRelease(t *testing.T) {
	f := newReleaseFixture(t)
	f.cfg.Shadow = true
	f.cfg.Engines.Command.ShadowCommand = []string{"tool", "check"}
	f.cfg.Engines.Command.SecretKeyRefs = nil
	f.scm.merge()
	store := f.openStore()
	poller := reviewpoller.New(f.cfg.ReviewResponse, nil, f.logger).WithSCMBackend(f.scm)
	r := NewReconciler(f.cfg, f.logger,
		WithTaskRunStore(store), WithK8sClient(f.kube), WithNamespace(releaseNamespace),
		WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)), WithReviewPoller(poller), WithSCMBackend(f.scm),
		WithTicketing(newMockTicketing(nil)), WithEngine(command.New(*f.cfg.Engines.Command)),
	)
	require.True(t, r.recoverJobs(f.ctx))
	require.NoError(t, r.ProcessTicket(f.ctx, ticketing.Ticket{ID: "T-1", RepoURL: releaseRepo}))
	runs, err := store.List(f.ctx)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.True(t, runs[0].Shadow)
	job, err := f.jobs().Get(f.ctx, runs[0].JobName, metav1.GetOptions{})
	require.NoError(t, err)
	completeReleaseTestJob(t, f.kube, *job, "shadow-pod", releaseAttemptFinish)

	r.checkRunningJobs(f.ctx)
	require.True(t, r.restoreReviewTracking(f.ctx))
	poller.PollOnce(f.ctx)
	r.pollMergeReleaseWork(f.ctx)

	run, err := store.Get(f.ctx, runs[0].ID)
	require.NoError(t, err)
	require.Equal(t, taskrun.StateSucceeded, run.State)
	require.NotNil(t, run.Result)
	assert.Equal(t, releaseRequest, run.Result.MergeRequestURL)
	assert.Nil(t, run.VerifiedMergeRequest)
	assert.Empty(t, run.MergeReleaseWatch)
	assert.False(t, poller.IsTracked(releaseRequest))
	assert.Zero(t, f.releaseCreateCount())
}

func TestMergeReleaseOrigin(t *testing.T) {
	const creationReason = "the scm request was not created during this attempt"
	olderRequest := func(pr *scm.PullRequest) { pr.CreatedAt = releaseAttemptStart.Add(-time.Second) }
	for _, tt := range []struct {
		name, branch, requestURL, reason, reportedHead string
		status                                         func(*scm.PullRequest)
		prior, wantWatch                               bool
	}{
		{name: "verified", wantWatch: true},
		{name: "wrong reported repository", requestURL: "https://gitlab.com/other/repo/-/merge_requests/42"},
		{name: "wrong SCM repository", status: func(pr *scm.PullRequest) { pr.URL = "https://gitlab.com/other/repo/-/merge_requests/42" }},
		{name: "wrong reported branch", branch: "someone/else"},
		{name: "ticket T-1-2's branch", branch: "osmia/T-1-2", status: func(pr *scm.PullRequest) { pr.BranchName = "osmia/T-1-2" }},
		{name: "another ticket's branch", branch: "osmia/T-11", status: func(pr *scm.PullRequest) { pr.BranchName = "osmia/T-11" }},
		{name: "wrong SCM branch", status: func(pr *scm.PullRequest) { pr.BranchName = "osmia/T-2" }},
		{name: "source repository is a fork", status: func(pr *scm.PullRequest) { pr.SourceProjectID = 13 }},
		{name: "closed unmerged", status: func(pr *scm.PullRequest) { pr.State = "closed" }},
		{name: "wrong author", reason: "the scm request author is not allowed", status: func(pr *scm.PullRequest) { pr.Author = "osmia-scm" }},
		{name: "old request with matching head", reportedHead: strings.ToUpper(releaseSHA), status: olderRequest, wantWatch: true},
		{name: "old request with no reported head", reason: creationReason, status: olderRequest},
		{name: "old request with different head", reportedHead: strings.Repeat("b", 40), reason: creationReason, status: olderRequest},
		{name: "old request with matching abbreviated head", reportedHead: releaseSHA[:7], reason: creationReason, status: func(pr *scm.PullRequest) {
			olderRequest(pr)
			pr.HeadSHA = releaseSHA[:7]
		}},
		{name: "creation at the upper bound", status: func(pr *scm.PullRequest) { pr.CreatedAt = releaseAttemptFinish.Add(2 * time.Minute) }, wantWatch: true},
		{name: "creation later than the upper bound", reportedHead: releaseSHA, reason: creationReason, status: func(pr *scm.PullRequest) {
			pr.CreatedAt = releaseAttemptFinish.Add(2*time.Minute + time.Nanosecond)
		}},
		{name: "retargeted before verification", reason: "the scm request targets a different branch", status: func(pr *scm.PullRequest) { pr.BaseBranch = "other" }},
		{name: "only an earlier attempt reported the request", prior: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			status := openReleaseRequest()
			status.HeadSHA = releaseSHA
			if tt.status != nil {
				tt.status(&status)
			}
			f.scm.set(status)
			branch, request := "osmia/T-1", releaseRequest
			if tt.branch != "" {
				branch = tt.branch
			}
			if tt.requestURL != "" {
				request = tt.requestURL
			}
			if tt.prior {
				branch, request = "", ""
			}
			f.originLog = releaseOriginLog(branch, request)
			if tt.reportedHead != "" {
				f.originLog = strings.TrimSuffix(f.originLog, "}") + fmt.Sprintf(`,"head_sha":%q}`, tt.reportedHead)
			}
			store := f.openStore()
			r, poller, tb, stop := f.start(store)
			runID := f.finishOriginJob(r, tt.prior)
			run := f.waitForRun(store, runID, taskrun.StateSucceeded)
			if tt.reason != "" {
				f.waitForComment(store, runID, 1, false)
			}
			stop()
			if tt.reason != "" {
				assert.Equal(t, []string{"release not armed: " + tt.reason}, tb.comments["T-1"])
			}
			assert.Equal(t, tt.wantWatch, poller.IsTracked(releaseRequest))
			require.NotNil(t, run.Result)
			assert.Equal(t, tt.reportedHead, run.Result.HeadSHA)
			if tt.wantWatch {
				assert.Equal(t, &taskrun.VerifiedMergeRequest{
					URL: releaseRequest, Backend: "gitlab", Instance: "https://scm.example/api/v4", ProjectID: 12, Number: 42, TargetBranch: "main",
				}, run.VerifiedMergeRequest)
			} else {
				assert.Nil(t, run.VerifiedMergeRequest)
			}
			assert.Equal(t, []string{"T-1"}, tb.markedComplete)
			require.Len(t, f.listJobs(), 1)
		})
	}
}

func TestMergeReleaseOriginPersistenceIsRetried(t *testing.T) {
	f := newReleaseFixture(t)
	store := &interruptedMergeReleaseStore{TaskRunStore: f.openStore(), originFailed: make(chan struct{}, 1)}
	store.blockOrigin.Store(true)
	r, poller, tb, stop := f.start(store)
	id := f.finishOriginJob(r, false)
	select {
	case <-store.originFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("verified origin write was not attempted")
	}
	run, err := store.Get(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, taskrun.StateRunning, run.State)
	assert.Equal(t, releaseRequest, run.MergeVerificationURL)
	assert.Nil(t, run.VerifiedMergeRequest)
	assert.False(t, poller.IsTracked(releaseRequest))
	stop()
	assert.Empty(t, tb.markedComplete)
	require.NoError(t, f.jobs().Delete(f.ctx, run.JobName, metav1.DeleteOptions{}))

	restartedStore := f.openStore()
	_, poller, tb, stop = f.start(restartedStore)
	f.waitForRun(restartedStore, id, taskrun.StateSucceeded)
	require.Eventually(t, func() bool { return poller.IsTracked(releaseRequest) }, 5*time.Second, 5*time.Millisecond)
	stop()
	assert.Equal(t, []string{"T-1"}, tb.markedComplete)
}

func TestMergeReleaseJobDeadline(t *testing.T) {
	for _, tt := range []struct {
		name                         string
		releaseSeconds, guardMinutes int
		wantSeconds                  int64
	}{
		{name: "inherits command deadline", wantSeconds: 7200},
		{name: "uses release deadline", releaseSeconds: 18000, wantSeconds: 18000},
		{name: "caps release deadline", releaseSeconds: 18000, guardMinutes: 240, wantSeconds: 14400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.cfg.Engines.Command.ActiveDeadlineSeconds = 7200
			f.cfg.GuardRails.MaxJobDurationMinutes = tt.guardMinutes
			if tt.releaseSeconds > 0 {
				require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("active_deadline_seconds: %d", tt.releaseSeconds)), &f.cfg.MergeRelease))
			}
			r := NewReconciler(f.cfg, f.logger, WithK8sClient(f.kube), WithJobBuilder(jobbuilder.NewJobBuilder(releaseNamespace)))
			run := taskrun.New("release-1", releaseTestKey, "T-1", command.Name)
			run.RepoURL = releaseRepo
			run.MergeRelease = &taskrun.MergeRelease{
				Request: taskrun.VerifiedMergeRequest{URL: releaseRequest},
				SHA:     releaseSHA,
			}

			job, err := r.buildMergeReleaseJob(f.ctx, run)
			require.NoError(t, err)
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, tt.wantSeconds, *job.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, 7200, f.cfg.Engines.Command.ActiveDeadlineSeconds)
		})
	}
}

func TestMergeRelease(t *testing.T) {
	for _, tt := range []struct {
		name, scmState, result, summary       string
		wantState                             taskrun.State
		interrupt, deleted, retarget, comment bool
	}{
		{name: "merged", scmState: "merged", result: `{"type":"result","success":true,"summary":"released"}`, summary: "released", wantState: taskrun.StateSucceeded},
		{name: "clean exit reporting failure", scmState: "merged", result: `{"type":"result","success":false,"summary":"registry unavailable"}`, summary: "registry unavailable", wantState: taskrun.StateFailed},
		{name: "interrupted launch adopts the same Job", scmState: "merged", result: `{"type":"result","success":false,"summary":"release failed"}`, summary: "release failed", wantState: taskrun.StateFailed, interrupt: true},
		{name: "interrupted launch with missing Job", scmState: "merged", summary: "release state unknown: check by hand", wantState: taskrun.StateFailed, interrupt: true, deleted: true},
		{name: "retargeted", scmState: "merged", summary: "Release was not started because the MR target changed.", retarget: true},
		{name: "closed", scmState: "closed"},
		{name: "open", scmState: "open"},
		{name: "restart delivers a pending terminal comment", scmState: "merged", result: `{"type":"result","success":true,"summary":"released"}`, summary: "released", wantState: taskrun.StateSucceeded, comment: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.resultLog = tt.result
			store := f.openStore()
			initial := &interruptedMergeReleaseStore{TaskRunStore: store, interruptLaunch: tt.interrupt, interruptComment: tt.comment}
			r, poller, tb, stop := f.start(initial)
			originID := f.watchOrigin(r, poller)
			origin := f.waitForRun(store, originID, taskrun.StateSucceeded)
			require.NotNil(t, origin.VerifiedMergeRequest)
			status := openReleaseRequest()
			status.State, status.MergeSHA, status.MergedAt = tt.scmState, releaseSHA, releaseAttemptFinish
			if tt.retarget {
				status.BaseBranch = "other"
			}
			f.scm.set(status)

			var secondPoller *reviewpoller.Poller
			var secondTicketing *mockTicketing
			var stopSecond func()
			if tt.name == "merged" {
				_, secondPoller, secondTicketing, stopSecond = f.start(f.openStore())
			}
			var polls sync.WaitGroup
			for _, p := range []*reviewpoller.Poller{poller, secondPoller} {
				if p != nil {
					polls.Add(1)
					go func() {
						defer polls.Done()
						p.Poll(f.ctx)
						p.Poll(f.ctx)
					}()
				}
			}
			polls.Wait()
			assert.Equal(t, tt.scmState == "open", poller.IsTracked(releaseRequest) && !tt.interrupt)
			if tt.wantState == "" {
				stop()
				require.Len(t, f.listJobs(), 1)
				f.assertTicketComment(tb, tt.summary)
				f.assertRestoredWatch(tt.scmState == "open")
				return
			}

			job := f.releaseJob()
			f.assertReleasePod(job)
			releaseID := job.Labels[jobbuilder.LabelTaskRunID]
			if tt.interrupt {
				f.waitForRun(store, releaseID, taskrun.StateLaunching)
				stop()
				store = f.openStore()
				_, poller, tb, stop = f.start(store)
				assert.False(t, poller.IsTracked(releaseRequest))
				if tt.deleted {
					f.waitForRun(store, releaseID, taskrun.StateRunning)
					require.NoError(t, f.jobs().Delete(f.ctx, job.Name, metav1.DeleteOptions{}))
					f.waitForRun(store, releaseID, taskrun.StateFailed)
					f.waitForComment(store, releaseID, 1, false)
					stop()
					require.Len(t, f.listJobs(), 1)
					f.assertTicketComment(tb, tt.summary)
					f.assertRestoredWatch(false)
					assert.Equal(t, 1, f.releaseCreateCount())
					return
				}
				recovered := f.releaseJob()
				assert.Equal(t, job.UID, recovered.UID)
				f.waitForRun(store, releaseID, taskrun.StateRunning)
			}

			record, err := store.Get(f.ctx, releaseID)
			require.NoError(t, err)
			assert.Equal(t, releaseTestKey, record.IdempotencyKey)
			assert.Equal(t, "T-1", record.TicketID)
			completeReleaseTestJob(t, f.kube, job, "release-pod", releaseAttemptFinish)
			f.waitForRun(store, releaseID, tt.wantState)
			if !tt.comment {
				require.Eventually(t, func() bool {
					run, err := store.Get(f.ctx, releaseID)
					return err == nil && run.CommentPending == ""
				}, 5*time.Second, 5*time.Millisecond)
			}
			stop()
			if stopSecond != nil {
				stopSecond()
				tb.comments["T-1"] = append(tb.comments["T-1"], secondTicketing.comments["T-1"]...)
				assert.Empty(t, secondTicketing.markedComplete)
				assert.Empty(t, secondTicketing.markedFailed)
			}
			if tt.comment {
				f.assertTicketComment(tb, "")
				pending, err := store.Get(f.ctx, releaseID)
				require.NoError(t, err)
				require.NotEmpty(t, pending.CommentPending)
				store = f.openStore()
				_, _, tb, stop = f.start(store)
				stop()
				delivered, err := store.Get(f.ctx, releaseID)
				require.NoError(t, err)
				assert.Empty(t, delivered.CommentPending)
			}
			f.assertTicketComment(tb, tt.summary)
			assert.Contains(t, tb.comments["T-1"][0], "Release "+releaseTestKey+" "+strings.ToLower(string(tt.wantState))+"\n")
			assert.Empty(t, tb.markedFailed)
			if tt.interrupt || tt.comment {
				assert.Empty(t, tb.markedComplete)
			} else {
				assert.Equal(t, []string{"T-1"}, tb.markedComplete)
			}
			require.NoError(t, f.jobs().Delete(f.ctx, job.Name, metav1.DeleteOptions{}))
			f.assertRestoredWatch(false)
			require.Len(t, f.listJobs(), 1)
			assert.Equal(t, 1, f.releaseCreateCount())
		})
	}
}

func TestMergeReleaseDeduplicatesRequestURLSpellings(t *testing.T) {
	f := newReleaseFixture(t)
	f.scm.echoURL = true
	store := f.openStore()
	r, poller, _, stop := f.start(store)
	first := f.watchOrigin(r, poller)
	stop()

	otherURL := strings.Replace(releaseRequest, "gitlab.com", "gitlab.com:443", 1)
	f.originLog = releaseOriginLog("osmia/T-1", otherURL)
	r, poller, _, stop = f.start(store)
	second := f.finishOriginJob(r, false)
	require.NotEqual(t, first, second)
	require.Eventually(t, func() bool { return poller.IsTracked(otherURL) }, 5*time.Second, 5*time.Millisecond)
	f.scm.merge()
	poller.Poll(f.ctx)
	poller.Poll(f.ctx)
	stop()

	require.Len(t, f.listJobs(), 3)
	for _, id := range []string{first, second} {
		origin, err := store.Get(f.ctx, id)
		require.NoError(t, err)
		assert.Equal(t, taskrun.MergeReleaseClosed, origin.MergeReleaseWatch)
	}
	f.assertRestoredWatch(false)
}

func TestIsTicketBranch(t *testing.T) {
	r := NewReconciler(&config.Config{SCM: config.SCMConfig{BranchPrefix: "bob/fix-"}}, slog.Default())
	for _, tt := range []struct {
		branch, ticketID string
		want             bool
	}{
		{branch: "bob/fix-50942", ticketID: "50942", want: true},
		{branch: "bob/fix-50942-2", ticketID: "50942", want: true},
		{branch: "bob/fix-509422", ticketID: "50942"},
		{branch: "bob/fix-50942-x", ticketID: "50942"},
		{branch: "bob/fix-50942-+2", ticketID: "50942"},
		{branch: "bob/fix-50942-", ticketID: "50942"},
		{branch: "bob/fix-T-1", ticketID: "T-1", want: true},
		{branch: "bob/fix-T-1-2", ticketID: "T-1"},
	} {
		t.Run(tt.branch+" for "+tt.ticketID, func(t *testing.T) {
			assert.Equal(t, tt.want, r.isTicketBranch(tt.branch, tt.ticketID))
		})
	}
}
