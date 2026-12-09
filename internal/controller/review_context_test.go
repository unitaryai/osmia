package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/jobbuilder"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/pkg/engine"
)

// recordingJobBuilder builds jobs as mockJobBuilder does and records the
// spec of each.
type recordingJobBuilder struct {
	mockJobBuilder
	specs []*engine.ExecutionSpec
}

func (b *recordingJobBuilder) Build(taskRunID, engineName string, spec *engine.ExecutionSpec) (*batchv1.Job, error) {
	b.specs = append(b.specs, spec)
	return b.mockJobBuilder.Build(taskRunID, engineName, spec)
}

func contextReviewConfig() *config.Config {
	cfg := reviewTestConfig()
	cfg.ReviewTasks.AllowedContextRepos = []string{"https://git.example.com/shared/*"}
	cfg.ReviewTasks.ContextRepoClone = config.ContextRepoCloneConfig{
		Image:       "git.example.com/tools/git:1",
		TokenSecret: "context-clone",
		TokenHost:   "git.example.com",
	}
	return cfg
}

func libContextRepo() map[string]any {
	return map[string]any{
		"repo_url": "https://git.example.com/shared/lib.git",
		"ref":      "main",
		"paths":    []string{"docs", "api/schema.proto"},
	}
}

func TestReviewTaskMountsAllowedContextRepos(t *testing.T) {
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["context_repos"] = []any{libContextRepo()}

	tr := h.accepted(h.submit(fields))

	want := []engine.ContextRepo{{
		RepoURL: "https://git.example.com/shared/lib.git",
		Ref:     "main",
		Paths:   []string{"docs", "api/schema.proto"},
	}}
	require.Len(t, jobs.specs, 1)
	assert.Equal(t, &engine.ContextRepoMounts{
		Repos:     want,
		Image:     "git.example.com/tools/git:1",
		Token:     &engine.SecretKeyRef{SecretName: "context-clone", Key: config.DefaultContextRepoCloneTokenSecretKey},
		TokenHost: "git.example.com",
		Username:  config.DefaultContextRepoCloneUsername,
	}, jobs.specs[0].ContextRepos)
	assert.Equal(t, want, h.engine.tasks[0].ContextRepos)
	assert.Equal(t, want, tr.ContextRepos, "recorded on the run, so a retry or a restart keeps them")
}

func TestReviewTaskWithoutATokenFetchesContextReposAnonymously(t *testing.T) {
	cfg := contextReviewConfig()
	cfg.ReviewTasks.ContextRepoClone = config.ContextRepoCloneConfig{}
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, cfg, WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["context_repos"] = []any{libContextRepo()}

	h.accepted(h.submit(fields))

	require.Len(t, jobs.specs, 1)
	require.NotNil(t, jobs.specs[0].ContextRepos)
	assert.Nil(t, jobs.specs[0].ContextRepos.Token)
	assert.Empty(t, jobs.specs[0].ContextRepos.Image, "the job builder defaults to the agent's image")
}

func TestReviewTaskWithoutContextReposMountsNone(t *testing.T) {
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))

	h.accepted(h.submit(h.validReviewFields()))

	require.Len(t, jobs.specs, 1)
	assert.Nil(t, jobs.specs[0].ContextRepos)
}

func TestReviewTaskRejectsContextReposOutsideTheAllowList(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		repoURL string
	}{
		{name: "not matching", allowed: []string{"https://git.example.com/shared/*"}, repoURL: "https://git.example.com/private/keys.git"},
		{name: "none allowed", allowed: nil, repoURL: "https://git.example.com/shared/lib.git"},
		{name: "only the reviewed repository's own pattern", allowed: []string{"https://git.example.com/shared/lib"}, repoURL: "https://git.example.com/shared/lib.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := contextReviewConfig()
			cfg.ReviewTasks.AllowedContextRepos = tt.allowed
			h := newReviewHarness(t, cfg)
			repo := libContextRepo()
			repo["repo_url"] = tt.repoURL
			fields := h.validReviewFields()
			fields["context_repos"] = []any{repo}

			rec := h.submit(fields)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Contains(t, resp["error"], "review_tasks.allowed_context_repos")
			assert.Empty(t, h.engine.tasks, "no run may start")
			list, err := h.k8s.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, list.Items)
		})
	}
}

func TestReviewTaskRetryKeepsContextRepos(t *testing.T) {
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["context_repos"] = []any{libContextRepo()}
	tr := h.accepted(h.submit(fields))

	h.endJob(tr, batchv1.JobFailed)
	tickAndWait(h.r)

	require.Len(t, jobs.specs, 2, "the failed attempt must be retried")
	assert.Equal(t, jobs.specs[0].ContextRepos, jobs.specs[1].ContextRepos)
	assert.Equal(t, h.engine.tasks[0].ContextRepos, h.engine.tasks[1].ContextRepos)
}

// TestReviewTaskRetryRechecksContextReposAgainstTheAllowList narrows the
// allow-list after the first attempt, as a restart with new configuration
// would, and checks the retry is not started and the run fails.
func TestReviewTaskRetryRechecksContextReposAgainstTheAllowList(t *testing.T) {
	jobs := &recordingJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["context_repos"] = []any{libContextRepo()}
	tr := h.accepted(h.submit(fields))
	h.r.mu.Lock()
	h.r.config.ReviewTasks.AllowedContextRepos = []string{"https://git.example.com/other/*"}
	h.r.mu.Unlock()

	h.endJob(tr, batchv1.JobFailed)
	tickAndWait(h.r)

	assert.Len(t, jobs.specs, 1, "the retry must not start with a repository the allow-list no longer names")
	assert.Equal(t, taskrun.StateFailed, tr.State)
	assert.Equal(t, "retry could not be started", tr.FailureReason)
}

// The local Docker builder must keep telling admission it cannot mount
// context repositories.
var _ ContextReposSupporter = (*jobbuilder.DockerBuilder)(nil)

// noContextReposJobBuilder is a job builder, like the local Docker one,
// whose jobs cannot mount context repositories.
type noContextReposJobBuilder struct {
	recordingJobBuilder
}

func (b *noContextReposJobBuilder) SupportsContextRepos() bool { return false }

func TestReviewTaskRejectsContextReposTheJobBuilderCannotMount(t *testing.T) {
	jobs := &noContextReposJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))
	fields := h.validReviewFields()
	fields["context_repos"] = []any{libContextRepo()}

	rec := h.submit(fields)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "not supported by this deployment's execution backend")
	assert.Empty(t, h.engine.tasks, "no run may start")
	assert.Empty(t, jobs.specs)
}

// The checkout and scan of every review's workspace run in init containers,
// so a backend that cannot run them refuses review tasks even without
// context repositories, rather than start one unscanned.
func TestReviewTaskWithoutContextReposIsRefusedOnAJobBuilderThatCannotRunInitContainers(t *testing.T) {
	jobs := &noContextReposJobBuilder{}
	h := newReviewHarness(t, contextReviewConfig(), WithJobBuilder(jobs))

	rec := h.submit(h.validReviewFields())

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "review tasks are not supported by this deployment's execution backend")
	assert.Empty(t, jobs.specs)
}
