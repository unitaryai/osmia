package engine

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
	// to the containers that fetch, never to the agent.
	Token *SecretKeyRef `json:"token,omitempty"`
	// Username is the user name sent with Token.
	Username string `json:"username,omitempty"`
}
