package controller

// Context repositories are other repositories, or parts of them, that a
// review task asks to have mounted read-only for its agent. The task names
// them; review_tasks.allowed_context_repos decides which it may name; the
// job builder fetches them in init containers that alone hold the clone
// token (see jobbuilder.AddContextRepos).

import (
	"fmt"
	"slices"

	"github.com/unitaryai/osmia/internal/webhook"
	"github.com/unitaryai/osmia/pkg/engine"
)

// buildExecutionSpec asks eng for the spec of task and adds the context
// repositories task asks for and, for a read_only task, the checkout and
// scan of its workspace, which take the SCM token from the agent. Every
// launch of a task that can carry context repositories, first or later
// attempt, builds its spec here, so it checks them against the current
// allow-list: a retry or fallback of a run recovered after a restart must
// not fetch a repository the allow-list no longer names. The caller's
// relaunch handling fails such a run.
func (r *Reconciler) buildExecutionSpec(eng engine.ExecutionEngine, task engine.Task, cfg engine.EngineConfig) (*engine.ExecutionSpec, error) {
	if err := r.checkReviewContextRepos(task.ContextRepos); err != nil {
		return nil, err
	}
	cfg, workspace, err := r.withReadOnlyWorkspace(task, cfg)
	if err != nil {
		return nil, err
	}
	spec, err := eng.BuildExecutionSpec(task, cfg)
	if err != nil {
		return nil, err
	}
	spec.ContextRepos = r.contextRepoMounts(task.ContextRepos)
	spec.Workspace = workspace
	return spec, nil
}

// contextRepoMounts returns how the job builder fetches repos, or nil when
// there are none.
func (r *Reconciler) contextRepoMounts(repos []engine.ContextRepo) *engine.ContextRepoMounts {
	if len(repos) == 0 {
		return nil
	}
	clone := r.config.ReviewTasks.ContextRepoClone
	mounts := &engine.ContextRepoMounts{
		Repos: slices.Clone(repos),
		Image: clone.Image,
	}
	if clone.TokenSecret != "" {
		mounts.Token = &engine.SecretKeyRef{SecretName: clone.TokenSecret, Key: clone.EffectiveTokenSecretKey()}
		mounts.TokenHost = clone.TokenHost
		mounts.Username = clone.EffectiveUsername()
	}
	return mounts
}

// ContextReposSupporter is implemented by a JobBuilder that can tell
// whether the jobs it builds can mount context repositories. A builder
// that does not implement it is taken to support them.
type ContextReposSupporter interface {
	SupportsContextRepos() bool
}

// checkReviewContextRepos refuses context repositories the job builder
// cannot mount, and a context repository that
// review_tasks.allowed_context_repos does not allow. The list is separate
// from guardrails.allowed_repos: a repository an agent may read for
// context is not one it may be pointed at to change.
func (r *Reconciler) checkReviewContextRepos(repos []engine.ContextRepo) error {
	if len(repos) == 0 {
		return nil
	}
	if s, ok := r.jobBuilder.(ContextReposSupporter); ok && !s.SupportsContextRepos() {
		return fmt.Errorf("%w: context_repos are not supported by this deployment's execution backend",
			webhook.ErrReviewTaskInvalid)
	}
	allowed := r.config.ReviewTasks.AllowedContextRepos
	for i, repo := range repos {
		if !slices.ContainsFunc(allowed, func(pattern string) bool { return matchGlob(pattern, repo.RepoURL) }) {
			return fmt.Errorf("%w: context_repos[%d] repository %q is not in review_tasks.allowed_context_repos",
				webhook.ErrReviewTaskInvalid, i, repo.RepoURL)
		}
	}
	return nil
}

// reviewContextRepos converts a review task's context repositories.
func reviewContextRepos(repos []webhook.ReviewContextRepo) []engine.ContextRepo {
	if len(repos) == 0 {
		return nil
	}
	out := make([]engine.ContextRepo, 0, len(repos))
	for _, repo := range repos {
		out = append(out, engine.ContextRepo{RepoURL: repo.RepoURL, Ref: repo.Ref, Paths: slices.Clone(repo.Paths)})
	}
	return out
}
