package webhook

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/unitaryai/osmia/pkg/engine"
)

// Limits on the context repositories of a review task. They bound the work
// the clone init containers do and the size of the Job spec.
const (
	maxReviewContextRepos      = 10
	maxReviewContextPaths      = 50
	maxReviewContextPathLength = 256
)

// reviewContextRefPattern is the character set of a context repository's
// ref. It is passed to git as an argument, so it must not start with '-'.
var reviewContextRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// reviewContextPathPattern is the character set of a context path. It
// leaves out the characters git's sparse-checkout patterns treat specially
// ('*', '?', '[', '!', '#', '\') so that a path only ever names itself.
var reviewContextPathPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/?$`)

// ReviewContextRepo is a repository a review task asks to have mounted,
// read-only, next to the one under review.
type ReviewContextRepo struct {
	// RepoURL is the https URL of the repository.
	RepoURL string
	// Ref is the branch, tag or commit to read. Empty means the
	// repository's default branch.
	Ref string
	// Paths are the files and directories to check out, relative to the
	// repository's root. Nothing else is fetched.
	Paths []string
}

// reviewContextRepoBody is one entry of a review task's context_repos.
type reviewContextRepoBody struct {
	RepoURL string   `json:"repo_url"`
	Ref     string   `json:"ref"`
	Paths   []string `json:"paths"`
}

// contextRepos returns the validated context repositories of b.
func (b *reviewTaskBody) contextRepos() []ReviewContextRepo {
	if len(b.ContextRepos) == 0 {
		return nil
	}
	repos := make([]ReviewContextRepo, 0, len(b.ContextRepos))
	for _, r := range b.ContextRepos {
		repos = append(repos, ReviewContextRepo{RepoURL: r.RepoURL, Ref: r.Ref, Paths: slices.Clone(r.Paths)})
	}
	return repos
}

// validateContextRepos checks each context repository, and that they can
// all be fetched side by side: no two at the same directory, and none
// inside another with paths that overlap (see
// engine.CheckContextRepoLayout). Whether a repository may be used is the
// controller's decision, against its allow-list.
func (b *reviewTaskBody) validateContextRepos() error {
	if len(b.ContextRepos) > maxReviewContextRepos {
		return fmt.Errorf("context_repos must hold at most %d entries", maxReviewContextRepos)
	}
	for i, repo := range b.ContextRepos {
		if err := validateContextRepo(fmt.Sprintf("context_repos[%d]", i), repo); err != nil {
			return err
		}
	}
	err := engine.CheckContextRepoLayout(b.contextRepoSpecs())
	var conflict *engine.ContextRepoConflict
	switch {
	case err == nil:
		return nil
	case errors.As(err, &conflict) && conflict.SameDir:
		return fmt.Errorf("context_repos[%d].repo_url repeats context_repos[%d]", conflict.Index, conflict.Other)
	case errors.As(err, &conflict):
		return fmt.Errorf("context_repos[%d].paths overlap those of context_repos[%d], which is mounted around it", conflict.Index, conflict.Other)
	default:
		return fmt.Errorf("context_repos: %w", err)
	}
}

// contextRepoSpecs returns the context repositories of b as the engine
// describes them.
func (b *reviewTaskBody) contextRepoSpecs() []engine.ContextRepo {
	repos := make([]engine.ContextRepo, 0, len(b.ContextRepos))
	for _, r := range b.ContextRepos {
		repos = append(repos, engine.ContextRepo{RepoURL: r.RepoURL, Ref: r.Ref, Paths: r.Paths})
	}
	return repos
}

// validateContextRepo checks one context repository.
func validateContextRepo(field string, repo reviewContextRepoBody) error {
	u, err := parseRepoURL(field+".repo_url", repo.RepoURL)
	if err != nil {
		return err
	}
	repoPath := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if repoPath == "" || slices.Contains(strings.Split(repoPath, "/"), "..") {
		return fmt.Errorf("%s.repo_url must name a repository", field)
	}
	if repo.Ref != "" && !validContextRef(repo.Ref) {
		return fmt.Errorf("%s.ref must be a git ref name of at most %d characters of letters, digits, '.', '_', '/' and '-', starting with a letter or digit, with no empty component, no component starting with '.' or ending in '.lock', no '..' and no trailing '.'", field, maxReviewRefLength)
	}
	if len(repo.Paths) == 0 || len(repo.Paths) > maxReviewContextPaths {
		return fmt.Errorf("%s.paths must hold between 1 and %d entries", field, maxReviewContextPaths)
	}
	for j, p := range repo.Paths {
		if !validContextPath(p) {
			return fmt.Errorf("%s.paths[%d] must be a relative path of at most %d characters of letters, digits, '.', '_', '-' and '/', without '.' or '..' segments", field, j, maxReviewContextPathLength)
		}
	}
	return nil
}

// validContextRef reports whether ref is safe to pass to git as an argument
// and a ref name git fetch accepts, so a task is never started with a ref
// that cannot be fetched.
func validContextRef(ref string) bool {
	return len(ref) <= maxReviewRefLength && reviewContextRefPattern.MatchString(ref) && engine.IsValidGitRefName(ref)
}

// validContextPath reports whether p names a file or directory inside a
// repository, and nothing else.
func validContextPath(p string) bool {
	if len(p) > maxReviewContextPathLength || !reviewContextPathPattern.MatchString(p) {
		return false
	}
	for _, segment := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
