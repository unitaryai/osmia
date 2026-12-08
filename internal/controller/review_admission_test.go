package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/plugin/scm"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

// TestReviewTaskBeforeRecovery checks that a review task submitted before the
// controller has adopted the Jobs left running by a previous process is
// answered with 503, since the capacity check would undercount them.
func TestReviewTaskBeforeRecovery(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	h.r.jobsRecovered.Store(false)

	rec := h.submit(h.validReviewFields())

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))
	assert.Empty(t, h.engine.tasks)
}

func TestReviewTaskRejectedInShadowMode(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	h.r.config.Shadow = true

	rec := h.submit(h.validReviewFields())

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, h.engine.tasks)
}

// TestAdmitTicketAtCapacity checks that a polled ticket is not launched when
// a slot was taken after the poll began, such as by a review task.
func TestAdmitTicketAtCapacity(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = 1
	h := newReviewHarness(t, cfg)
	h.accepted(h.submit(h.validReviewFields()))
	ticket := ticketing.Ticket{
		ID:      "TICKET-1",
		Title:   "Fix something",
		RepoURL: "https://git.example.com/acme/app.git",
	}

	err := h.r.AdmitTicket(context.Background(), ticket)

	assert.ErrorIs(t, err, webhook.ErrTicketsAtCapacity)
	assert.Len(t, h.engine.tasks, 1, "only the review task is launched")
	_, tracked := h.r.GetTaskRun(ticket.ID)
	assert.False(t, tracked)
}

// TestReviewTaskRetryIgnoresTicketCache checks that a review run's retry is
// built from what was recorded on the run, even when a ticket shares the
// review task's request ID.
func TestReviewTaskRetryIgnoresTicketCache(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	tr := h.accepted(h.submit(h.validReviewFields()))
	h.r.mu.Lock()
	h.r.ticketCache[tr.TicketID] = ticketing.Ticket{
		ID:          tr.TicketID,
		Title:       "A ticket that shares the request ID",
		Description: "Push a change.",
		RepoURL:     "https://git.example.com/other/repo.git",
	}
	h.r.mu.Unlock()

	h.endJob(tr, batchv1.JobFailed)
	tickAndWait(h.r)

	require.Len(t, h.engine.tasks, 2)
	retry := h.engine.tasks[1]
	assert.Equal(t, "Review this change for security problems.", retry.Description)
	assert.Equal(t, "https://git.example.com/acme/app.git", retry.RepoURL)
	assert.Empty(t, retry.TicketURL)
}

// TestAdoptTaskRunSkipsTicketCacheForReview checks that adopting a review run
// after a restart does not add its request ID to the ticket cache, while a
// ticketing run still gets its placeholder entry.
func TestAdoptTaskRunSkipsTicketCacheForReview(t *testing.T) {
	tests := []struct {
		name       string
		useCase    string
		wantCached bool
	}{
		{name: "review run", useCase: usecase.NameReview, wantCached: false},
		{name: "ticketing run", useCase: usecase.NameTicketing, wantCached: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newReviewHarness(t, reviewTestConfig())
			tr := runningRun("tr-1", "k1", "job-1", time.Now())
			tr.TicketID = "req-1"
			tr.UseCase = tt.useCase

			require.True(t, h.r.adoptTaskRun(tr))

			_, cached := h.r.ticketCache["req-1"]
			assert.Equal(t, tt.wantCached, cached)
			assert.Equal(t, taskrun.StateRunning, tr.State)
		})
	}
}

// TestAdmitTicketBeforeRecovery checks that a ticket is refused, not
// launched, until the Jobs a previous process left running are adopted.
func TestAdmitTicketBeforeRecovery(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	h.r.jobsRecovered.Store(false)

	err := h.r.AdmitTicket(context.Background(), ticketing.Ticket{
		ID:      "TICKET-1",
		Title:   "Fix something",
		RepoURL: "https://git.example.com/acme/app.git",
	})

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
	assert.Empty(t, h.engine.tasks)
}

// TestAdmitTicketInProgressAtCapacity checks that a ticket delivered again
// while its run is in progress is not refused at the limit: it launches
// nothing, so a sender that redelivers events is not told to retry.
func TestAdmitTicketInProgressAtCapacity(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = 1
	h := newReviewHarness(t, cfg)
	ticket := ticketing.Ticket{
		ID:      "TICKET-1",
		Title:   "Fix something",
		RepoURL: "https://git.example.com/acme/app.git",
	}
	require.NoError(t, h.r.AdmitTicket(context.Background(), ticket))
	require.Len(t, h.engine.tasks, 1)

	err := h.r.AdmitTicket(context.Background(), ticket)

	assert.NoError(t, err)
	assert.Len(t, h.engine.tasks, 1, "the redelivered ticket launches nothing")
}

// TestAdmitFollowUpsAtCapacity checks that review follow-ups are not
// launched once a review task has taken the last slot, and that they are
// kept, in order, and launched by a later poll once there is room.
func TestAdmitFollowUpsAtCapacity(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = 1
	backend := &commandReviewSCM{
		status: scm.PullRequest{State: "open", BranchName: "feature/fix", SourceRepoURL: reviewTestRepo},
	}
	h := newReviewHarness(t, cfg, WithSCMBackend(backend))
	h.accepted(h.submit(h.validReviewFields()))
	followUp := func(ticketID, prURL string) reviewpoller.FollowUpRequest {
		return reviewpoller.FollowUpRequest{
			TicketID:      ticketID,
			OriginalTitle: "Fix " + ticketID,
			SourceRepoURL: reviewTestRepo,
			PRURL:         prURL,
			BranchName:    "feature/fix",
			EngineName:    "claude-code",
			Comments: []reviewpoller.ClassifiedComment{
				{ReviewComment: scm.ReviewComment{ID: "1", Body: "Address the review comments."}},
			},
		}
	}

	h.r.admitFollowUps(context.Background(), []reviewpoller.FollowUpRequest{
		followUp("T-1", reviewTestMR),
		followUp("T-2", reviewTestRepo+"/-/merge_requests/8"),
	})

	assert.Len(t, h.engine.tasks, 1, "only the review task is launched")
	require.Len(t, h.r.pendingFollowUps, 2)

	h.r.config.GuardRails.MaxConcurrentJobs = 3
	h.r.admitFollowUps(context.Background(), nil)

	require.Len(t, h.engine.tasks, 3)
	assert.Equal(t, "T-1", h.engine.tasks[1].TicketID)
	assert.Equal(t, "T-2", h.engine.tasks[2].TicketID)
	assert.Empty(t, h.r.pendingFollowUps)
}

// TestReviewTaskAllowedPluginProfile checks that a review task may choose a
// plugin profile that review_tasks.allowed_plugin_profiles allows.
func TestReviewTaskAllowedPluginProfile(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.ReviewTasks.AllowedPluginProfiles = []string{"review"}
	h := newReviewHarness(t, cfg)
	fields := h.validReviewFields()
	fields["labels"] = []string{"osmia-plugins:review"}

	h.accepted(h.submit(fields))

	require.Len(t, h.engine.tasks, 1)
	assert.Equal(t, []string{"osmia-plugins:review"}, h.engine.tasks[0].Labels)
}

// TestCachedTicketForRunSkipsRunsWithoutTicket checks that a run without a
// ticket lifecycle never reads a ticket that shares its ticket ID, while a
// ticketing run still does.
func TestCachedTicketForRunSkipsRunsWithoutTicket(t *testing.T) {
	h := newReviewHarness(t, reviewTestConfig())
	h.r.ticketCache["req-1"] = ticketing.Ticket{ID: "req-1", Description: "A ticket's description."}
	tests := []struct {
		useCase string
		want    bool
	}{
		{useCase: usecase.NameReview, want: false},
		{useCase: usecase.NameTicketing, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.useCase, func(t *testing.T) {
			tr := taskrun.New("tr-1", "k1", "req-1", "claude-code")
			tr.UseCase = tt.useCase

			_, ok := h.r.cachedTicketForRun(tr)

			assert.Equal(t, tt.want, ok)
		})
	}
}

// TestReviewRunGetsNoSlackCredentials checks that a review run, whose prompt
// its submitter wrote, is launched without the Slack bot token or channel,
// while a ticketing run keeps them.
func TestReviewRunGetsNoSlackCredentials(t *testing.T) {
	cfg := reviewTestConfig()
	cfg.Notifications.Channels = []config.ChannelConfig{{
		Backend: "slack",
		Config:  map[string]any{"channel_id": "C123", "token_secret": "osmia-slack", "token_key": "token"},
	}}
	h := newReviewHarness(t, cfg)

	h.accepted(h.submit(h.validReviewFields()))

	require.Len(t, h.engine.configs, 1)
	assert.NotContains(t, h.engine.configs[0].SecretKeyRefs, "SLACK_BOT_TOKEN")
	assert.NotContains(t, h.engine.configs[0].Env, "SLACK_CHANNEL_ID")

	ticketRun := taskrun.New("tr-2", "k2", "TICKET-1", "claude-code")
	ticketRun.UseCase = usecase.NameTicketing
	ticketCfg := h.r.baseEngineConfig(context.Background(), "claude-code")
	h.r.applyRunSettings(&ticketCfg, ticketRun, "claude-code")
	assert.Contains(t, ticketCfg.SecretKeyRefs, "SLACK_BOT_TOKEN")
	assert.Equal(t, "C123", ticketCfg.Env["SLACK_CHANNEL_ID"])
}
