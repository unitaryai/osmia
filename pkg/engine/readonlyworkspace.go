package engine

import (
	"regexp"
	"strings"
)

// ReadOnlyRepoPath is where a read_only task's repository is checked out
// before the agent starts.
const ReadOnlyRepoPath = "/workspace/repo"

// ReviewDiffPath is where a read_only task with a Task.BaseRef finds the
// diff of the change under review.
const ReviewDiffPath = "/workspace/review.diff"

// SecretFileNames are the names, as shell globs matched against a file's
// base name, of files that hold secrets by convention: environment files
// and key material. A read_only task's agent is denied reading them, and
// the workspace scan withholds them from it whatever they contain. Only '*'
// is special.
var SecretFileNames = []string{
	"*.jks",
	"*.key",
	"*.keystore",
	"*.p12",
	"*.pem",
	"*.pfx",
	".env",
	".env.*.local",
	".env.local",
	".env.prod",
	".env.production",
	".git-credentials",
	".netrc",
	"id_dsa",
	"id_ecdsa",
	"id_ed25519",
	"id_rsa",
}

// SecretFilePathPattern returns a regular expression, in RE2 syntax, that
// matches a slash-separated path whose base name matches one of
// SecretFileNames.
func SecretFilePathPattern() string {
	alternatives := make([]string, 0, len(SecretFileNames))
	for _, name := range SecretFileNames {
		alternatives = append(alternatives, strings.ReplaceAll(regexp.QuoteMeta(name), `\*`, `[^/]*`))
	}
	return `(^|/)(` + strings.Join(alternatives, "|") + `)$`
}

// ReadOnlyWorkspace asks the job builder to prepare a read_only task's
// workspace before the agent starts: an init container checks the
// repository out at ReadOnlyRepoPath, and another scans it and the context
// repositories, withholds every file that holds a secret and flags text
// aimed at the reviewer. The agent never gets the checkout token. Engines
// do not set it; the controller adds it to the spec an engine builds.
type ReadOnlyWorkspace struct {
	// RepoURL is the https URL of the repository to check out.
	RepoURL string `json:"repo_url"`
	// Ref is the branch, tag or commit to check out. Empty means the
	// repository's default branch.
	Ref string `json:"ref,omitempty"`
	// BaseRef, when set, is the full commit ID the change under review is
	// based on. The checkout then writes the diff from it to Ref at
	// ReviewDiffPath, where the scan covers it too.
	BaseRef string `json:"base_ref,omitempty"`
	// Image is the image the checkout and scan init containers run. It
	// needs a shell, git and gitleaks.
	Image string `json:"image"`
	// Token, when set, is the token the repository is fetched with. It is
	// given only to the checkout init container, never to the agent.
	Token *SecretKeyRef `json:"token,omitempty"`
	// TokenHost is the only host, with its port if any, git may send Token
	// to. Required with Token.
	TokenHost string `json:"token_host,omitempty"`
	// Username is the user name sent with Token.
	Username string `json:"username,omitempty"`
}
