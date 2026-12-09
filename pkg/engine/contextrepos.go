package engine

import (
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
)

// ContextReposMountPath is where the agent finds its context repositories,
// each in the directory ContextRepoDir names below it. It is outside
// /workspace so it never shows up in the reviewed repository's tree.
const ContextReposMountPath = "/context"

// ContextRepo is a repository, or part of one, given to the agent to read
// next to the repository its task is about.
type ContextRepo struct {
	// RepoURL is the https URL of the repository.
	RepoURL string `json:"repo_url"`
	// Ref is the branch, tag or commit to read. Empty means the
	// repository's default branch.
	Ref string `json:"ref,omitempty"`
	// Paths are the files and directories to check out, relative to the
	// repository's root.
	Paths []string `json:"paths"`
}

// ContextRepoMounts asks the job builder to fetch context repositories
// before the agent starts and mount them read-only in the agent's
// container. Engines do not set it; the controller adds it to the spec an
// engine builds.
type ContextRepoMounts struct {
	// Repos are the repositories to fetch.
	Repos []ContextRepo `json:"repos"`
	// Image is the image that fetches them. Empty means the agent's image.
	Image string `json:"image,omitempty"`
	// Token, when set, is the token used to fetch them. It is given only
	// to the containers that fetch repositories on TokenHost, never to the
	// agent.
	Token *SecretKeyRef `json:"token,omitempty"`
	// TokenHost is the only host, with its port if any, git may send Token
	// to. Required with Token.
	TokenHost string `json:"token_host,omitempty"`
	// Username is the user name sent with Token.
	Username string `json:"username,omitempty"`
}

// ContextRepoDir returns the directory, relative to ContextReposMountPath, a
// context repository is mounted at: its URL's host, lower-cased, and path,
// without a trailing ".git". It refuses a URL that is not a plain https URL
// naming a repository, or that has a ".git" segment before its end, since
// the directory is built from it.
func ContextRepoDir(repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("repository URL must be a plain https URL")
	}
	repoPath := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if repoPath == "" || slices.Contains(strings.Split(repoPath, "/"), "..") {
		return "", fmt.Errorf("repository URL must name a repository")
	}
	// Each clone writes, then deletes, a .git directory in its own
	// directory, so a repository placed inside another's .git would be
	// deleted with it.
	if slices.ContainsFunc(strings.Split(repoPath, "/"), func(s string) bool { return strings.EqualFold(s, ".git") }) {
		return "", fmt.Errorf("repository URL must not have a .git segment other than a trailing one")
	}
	return path.Join(strings.ToLower(u.Host), repoPath), nil
}

// ContextRepoConflict is the error CheckContextRepoLayout returns for two
// context repositories that cannot both be fetched.
type ContextRepoConflict struct {
	// Index is the later of the two repositories, Other the earlier.
	Index, Other int
	// SameDir is true when both are mounted at the same directory, and
	// false when one is mounted inside the other and their paths overlap.
	SameDir bool
}

func (e *ContextRepoConflict) Error() string {
	if e.SameDir {
		return fmt.Sprintf("context repository %d: same directory as context repository %d", e.Index, e.Other)
	}
	return fmt.Sprintf("context repository %d: its paths overlap those of context repository %d", e.Index, e.Other)
}

// CheckContextRepoLayout refuses repos that cannot all be fetched into
// their directories: one ContextRepoDir cannot place, two at the same
// directory, or two where one is mounted inside the other and the paths
// they check out overlap. Git does not overwrite a file another clone has
// written, so such a pair would fail the pod's init containers. A nested
// pair whose paths do not overlap is allowed.
func CheckContextRepoLayout(repos []ContextRepo) error {
	dirs := make([]string, 0, len(repos))
	for i, repo := range repos {
		dir, err := ContextRepoDir(repo.RepoURL)
		if err != nil {
			return fmt.Errorf("context repository %d: %w", i, err)
		}
		for j, other := range dirs {
			if other == dir {
				return &ContextRepoConflict{Index: i, Other: j, SameDir: true}
			}
			if checkedOutPathsOverlap(other, repos[j].Paths, dir, repo.Paths) {
				return &ContextRepoConflict{Index: i, Other: j}
			}
		}
		dirs = append(dirs, dir)
	}
	return nil
}

// checkedOutPathsOverlap reports whether a path checked out below dirA and
// one checked out below dirB are the same, or one contains the other.
// Paths of repositories whose directories are not nested never overlap.
func checkedOutPathsOverlap(dirA string, pathsA []string, dirB string, pathsB []string) bool {
	for _, a := range pathsA {
		for _, b := range pathsB {
			fullA, fullB := path.Join(dirA, a), path.Join(dirB, b)
			if pathContains(fullA, fullB) || pathContains(fullB, fullA) {
				return true
			}
		}
	}
	return false
}

// pathContains reports whether the clean path inner is outer or below it.
func pathContains(outer, inner string) bool {
	return inner == outer || strings.HasPrefix(inner, outer+"/")
}

// writeContextRepos tells the agent where its context repositories are.
// It writes nothing when there are none.
func writeContextRepos(b *strings.Builder, repos []ContextRepo) {
	if len(repos) == 0 {
		return
	}
	b.WriteString("Other repositories are mounted read-only, for reference only; read them where\n")
	b.WriteString("they are and do not clone them:\n")
	for _, repo := range repos {
		dir, err := ContextRepoDir(repo.RepoURL)
		if err != nil {
			// The job builder refuses such a repository, so the run never
			// starts; there is nothing to point the agent at.
			continue
		}
		ref := "the default branch"
		if repo.Ref != "" {
			ref = "`" + repo.Ref + "`"
		}
		fmt.Fprintf(b, "- `%s`: %s at %s, only `%s`\n",
			path.Join(ContextReposMountPath, dir), repo.RepoURL, ref, strings.Join(repo.Paths, "`, `"))
	}
	b.WriteString("\n")
}
