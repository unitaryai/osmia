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
// naming a repository, since the directory is built from it.
func ContextRepoDir(repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("repository URL must be a plain https URL")
	}
	repoPath := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if repoPath == "" || slices.Contains(strings.Split(repoPath, "/"), "..") {
		return "", fmt.Errorf("repository URL must name a repository")
	}
	return path.Join(strings.ToLower(u.Host), repoPath), nil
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
